package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// At 320 kbit/s this holds over 16 seconds plus a 128 KiB ID3 tag.
// The HTTP client has a 15 second deadline for the entire recording.
const mp3Lead = 768 << 10

// For a known length and a fast start, validate a shorter window first.
// The decoder cannot read the next section until the 16 s check passes.
const mp3First = 352 << 10

func canBuffer(t musicTrack, g *musicGroup, returning *groupReturn, plan *recoveryPlan) bool {
	return plan != nil && plan.source.state == "active" && plan.source.id != "" && plan.source.id != t.id &&
		plan.source.offsetMS == 0 && t.offsetMS == 0 && !plan.resume.solo && returning == nil &&
		t.group == "" && plan.source.group == "" && g != nil && len(g.Members) == 0
}

func durationOK(d time.Duration, r recording) bool {
	if d < time.Second || d > 20*time.Minute {
		return false
	}
	if r.durationMS <= 0 {
		return true
	}
	if r.durationMS > (20*time.Minute + 5*time.Second).Milliseconds() {
		return false
	}
	return (d - time.Duration(r.durationMS)*time.Millisecond).Abs() <= 5*time.Second
}

func bufferedDuration(f *os.File, total int64, r recording, size int64) time.Duration {
	buf := make([]byte, size)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return 0
	}
	minimum := int64(16)
	if size == mp3First {
		minimum = 6
	}
	d, err := scanMP3Window(buf, total, minimum)
	if err != nil || !durationOK(d, r) {
		return 0
	}
	return d
}

type mp3Buffer struct {
	duration time.Duration
	first    int64
	decoder  *pcmDecoder
	stop     context.CancelFunc
	done     chan struct{}
	// Published by closing done. Only a complete, validated recording can
	// supply the tail to the decoder or be retained for a resume.
	actual time.Duration
	err    error
}

func (b *mp3Buffer) failed() bool {
	select {
	case <-b.done:
		return b.err != nil
	default:
		return false
	}
}

func (b *mp3Buffer) close() {
	b.stop()
	b.decoder.close()
}

// An immutable section becomes readable only after validation. If a
// transfer fails, cancel the decoder instead of publishing a short EOF.
type mp3Section struct {
	ctx    context.Context
	ready  <-chan struct{}
	reader *io.SectionReader
}

func (r *mp3Section) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-r.ready:
		return r.reader.Read(p)
	}
}

// A single optional firmware decoder reads a pipe, never a growing regular
// file. Let HTTP run independently of player backpressure. On decoder startup
// failure, finish the same transfer and let Luna handle the complete file.
func startBuffered(ctx context.Context, path string, f *os.File, resp *http.Response, cancelTransfer context.CancelFunc, limit, first int64, duration time.Duration, rec recording) (*mp3Buffer, error) {
	decode, stop := context.WithCancel(ctx)
	b := &mp3Buffer{duration: duration, first: first, done: make(chan struct{}), stop: stop}
	leadReady, tailReady := make(chan struct{}), make(chan struct{})
	input := []io.Reader{io.NewSectionReader(f, 0, first)}
	if first < mp3Lead {
		input = append(input, &mp3Section{decode, leadReady, io.NewSectionReader(f, first, mp3Lead-first)})
	}
	input = append(input, &mp3Section{decode, tailReady, io.NewSectionReader(f, mp3Lead, limit-mp3Lead)})
	go func() {
		defer close(b.done)
		defer cancelTransfer()
		defer resp.Body.Close()
		if first < mp3Lead {
			// Stop a stalled transfer before the six-second reserve drains.
			// The caller can resume the same native selection on failure.
			deadline := time.AfterFunc(5*time.Second, cancelTransfer)
			_, b.err = io.CopyN(f, resp.Body, mp3Lead-first)
			if !deadline.Stop() {
				b.err = context.DeadlineExceeded
			}
			if b.err == nil && bufferedDuration(f, resp.ContentLength, rec, mp3Lead) != duration {
				b.err = errors.New("MP3 second window mismatch")
			}
			if b.err != nil {
				stop()
				return
			}
			close(leadReady)
		}
		b.err = finishRecording(f, resp, limit, mp3Lead)
		if b.err == nil {
			b.actual, b.err = recordingDuration(f)
			if b.err == nil && (!durationOK(b.actual, rec) || (b.actual-duration).Abs() > 75*time.Millisecond) {
				b.err = errors.New("MP3 buffer duration mismatch")
			}
		}
		if b.err != nil {
			stop()
		} else {
			close(tailReady)
		}
	}()
	cmd := exec.CommandContext(decode, path, "-q", "--stereo", "-r", "48000", "-e", "s16", "-s", "-")
	cmd.Env = []string{"LANG=C", "HOME=/nonexistent"}
	cmd.Stdin = io.MultiReader(input...)
	// A stalled optional decoder must not hold up the normal Luna fallback.
	startup := time.AfterFunc(5*time.Second, stop)
	d, err := pipeDecoder(cmd)
	if err == nil {
		b.decoder, err = primeDecoder(d)
	}
	if !startup.Stop() && err == nil {
		b.close()
		err = context.DeadlineExceeded
	}
	if err != nil {
		stop()
		<-b.done
		return nil, b.err
	}
	return b, nil
}
