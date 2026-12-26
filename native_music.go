package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"
)

var errMusicSuperseded = errors.New("native replacement superseded")

func mediaTool() string {
	path := os.Getenv("LUNA_MEDIA_IO")
	if !filepath.IsAbs(path) {
		return ""
	}
	return path
}

type mediaCapabilities struct {
	Decode  bool `json:"decode"`
	Output  bool `json:"pcm_now"`
	API     int  `json:"api"`
	Native  bool `json:"native_configured"`
	Palette bool `json:"music_palette_configured"`
	PCM     bool `json:"clocked_pcm"`
}

func getMediaCapabilities(ctx context.Context) mediaCapabilities {
	path := mediaTool()
	if path == "" {
		return mediaCapabilities{}
	}
	// Each discovery attempt starts a cold executable. On a busy station a
	// scheduling delay must not disable replacement for the entire invocation.
	limited, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	b, err := exec.CommandContext(limited, path, "capabilities").Output()
	if err != nil {
		log.Printf("Full Music: Luna media capabilities unavailable: %v", err)
		return mediaCapabilities{}
	}
	var result mediaCapabilities
	if err = json.Unmarshal(b, &result); err != nil || result.API != 1 {
		log.Print("Full Music: unsupported Luna media capability response")
		return mediaCapabilities{}
	}
	return result
}

type outputEvent struct {
	State    string `json:"state"`
	Position int64  `json:"position_ms"`
	Final    bool   `json:"final"`
}
type nativeSong struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	events chan outputEvent
	origin atomic.Pointer[nativeOrigin]
	start  time.Time
	last   time.Duration
	final  bool
}

func nativeMP3(file *os.File) bool {
	if file == nil {
		return false
	}
	_, e := mp3RecordingDuration(file)
	return e == nil
}
func prepareNative(ctx context.Context, t musicTrack, file *os.File, offset, duration time.Duration) (*nativeSong, error) {
	cmd := exec.CommandContext(ctx, mediaTool(), "track", t.id, strconv.FormatInt(offset.Milliseconds(), 10), strconv.FormatInt(duration.Milliseconds(), 10))
	cmd.ExtraFiles = []*os.File{file}
	cmd.Stderr = log.Writer()
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	cmd.Cancel = input.Close
	cmd.WaitDelay = 4 * time.Second
	s := &nativeSong{cmd: cmd, input: input, events: make(chan outputEvent, 4), last: offset}
	if err = cmd.Start(); err != nil {
		input.Close()
		return nil, err
	}
	go func() {
		defer close(s.events)
		dec := json.NewDecoder(out)
		for {
			var v outputEvent
			if dec.Decode(&v) != nil {
				break
			}
			s.events <- v
		}
		_ = cmd.Wait()
	}()
	select {
	case v := <-s.events:
		if v.State == "ready" {
			return s, nil
		}
	case <-time.After(7 * time.Second):
	case <-ctx.Done():
	}
	s.close()
	return nil, errors.New("Luna did not prepare recording")
}
func (s *nativeSong) observe(v outputEvent) {
	if v.Position >= 0 {
		s.last = max(s.last, time.Duration(v.Position)*time.Millisecond)
	}
	s.final = s.final || v.Final
}
func (s *nativeSong) close() {
	s.input.Close()
	kill := time.AfterFunc(5*time.Second, func() { _ = s.cmd.Process.Kill() })
	defer kill.Stop()
	for v := range s.events {
		s.observe(v)
	}
}
func (s *nativeSong) startPlayback(ctx context.Context, when time.Time, clocked bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, e := fmt.Fprintf(s.input, "{\"at_unix_ns\":%d,\"clocked\":%t}\n", when.UnixNano(), clocked)
	if e != nil {
		return e
	}
	done := context.AfterFunc(ctx, func() { s.input.Close() })
	defer done()
	for v := range s.events {
		s.observe(v)
		switch v.State {
		case "playing":
			s.start = time.Now()
			s.origin.Store(&nativeOrigin{at: s.start, offset: time.Duration(v.Position) * time.Millisecond})
			log.Printf("Full Music: native music track PLAYING offset %d ms", v.Position)
		case "ended":
			return nil
		case "stopped":
			return errMusicSuperseded
		case "failed":
			return errors.New("Luna playback failed")
		}
	}
	return errors.New("Luna media session closed")
}

// A confirmed promotion can keep the same firmware stream (and spectrum
// instance). Followers join its running timeline at a future sample instead
// of pausing and replaying the leader's song.
type nativeOrigin struct {
	at     time.Time
	offset time.Duration
}

func (o nativeOrigin) position(at time.Time) time.Duration {
	return (o.offset + at.Sub(o.at)).Truncate(time.Millisecond)
}

type soloPlayback struct {
	song   *nativeSong
	cancel context.CancelFunc
	done   chan struct{}
	err    error // published by closing done
}

func playSolo(ctx context.Context, cancel context.CancelFunc, s *nativeSong) *soloPlayback {
	playing := &soloPlayback{song: s, cancel: cancel, done: make(chan struct{})}
	go func() { playing.err = s.startPlayback(ctx, time.Now(), false); s.close(); close(playing.done) }()
	return playing
}
func (p *soloPlayback) stop() { p.cancel(); <-p.done }
func (p *soloPlayback) active() *nativeOrigin {
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	default:
		return p.song.origin.Load()
	}
}
func (p *soloPlayback) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		p.stop()
		return ctx.Err()
	case <-p.done:
		return p.err
	}
}

// The TLS stream remains the group's owner. Verify the PCM byte count, and stop the native renderer immediately on disconnect.
func (s *nativeSong) groupPlay(parent context.Context, start time.Time, prefix []byte, stream io.Reader, interruptRead func(), pos, duration time.Duration) (int64, error) {
	return consumeGroup(parent, prefix, stream, interruptRead, pos, duration, func(ctx context.Context) error { return s.startPlayback(ctx, start, true) })
}
func consumeGroup(parent context.Context, prefix []byte, stream io.Reader, interruptRead func(), pos, duration time.Duration, play func(context.Context) error) (int64, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	type result struct {
		n int64
		e error
	}
	readDone := make(chan result, 1)
	go func() {
		n, e := io.Copy(io.Discard, io.MultiReader(bytes.NewReader(prefix), stream))
		if e == nil && (pcmDuration(n)-(duration-pos)).Abs() > 250*time.Millisecond {
			e = errors.New("incomplete group source")
		}
		if e != nil {
			cancel()
		}
		readDone <- result{n, e}
	}()
	e := play(ctx)
	if e != nil {
		interruptRead()
	}
	r := <-readDone
	if r.e != nil && !errors.Is(e, errMusicSuperseded) {
		return r.n, r.e
	}
	return r.n, e
}
