package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Start aplay on every station before releasing the first PCM frames. The
// same prefix and buffer geometry keep startup independent of network jitter.
func playGroupPCM(ctx context.Context, start time.Time, prefix []byte, stream io.Reader) (int64, error) {
	cmd := exec.CommandContext(ctx, "aplay", "-q", "-D", "default", "-t", "raw", "-f", "S16_LE", "-c", "2", "-r", "48000", "-B", "120000", "-F", "20000")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	input, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	defer input.Close()
	if err = cmd.Start(); err != nil {
		return 0, err
	}
	if wait := time.Until(start); wait < -30*time.Millisecond || !waitFor(ctx, max(0, wait)) {
		input.Close()
		_ = cmd.Process.Kill()
		cmd.Wait()
		return 0, errors.New("group start missed")
	}
	reader := io.MultiReader(bytes.NewReader(prefix), stream)
	h := sha256.New()
	n, err := io.CopyN(io.MultiWriter(input, h), reader, bytesPerSecond)
	if err == nil {
		log.Printf("Full Music: group PCM first second sent to aplay: %x", h.Sum(nil))
		var rest int64
		rest, err = io.Copy(input, reader)
		n += rest
	}
	input.Close()
	exit := cmd.Wait()
	if err != nil {
		return n, err
	}
	return n, exit
}

func groupQuiet() bool {
	b, e := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	return e == nil && (bytes.HasPrefix(b, []byte("state: PREPARED\n")) || bytes.HasPrefix(b, []byte("closed\n")) || bytes.HasPrefix(b, []byte("state: SETUP\n")))
}

func (g *musicGroup) follow(ctx context.Context, p fullPlayer, t musicTrack) {
	dial := tls.Dialer{NetDialer: &net.Dialer{Timeout: 500 * time.Millisecond, LocalAddr: &net.TCPAddr{IP: net.ParseIP(g.Self)}}, Config: g.tls}
	raw, err := dial.DialContext(ctx, "tcp4", net.JoinHostPort(t.leader, groupPort))
	if err != nil {
		return
	}
	c := raw.(*tls.Conn)
	defer c.Close()
	undo := context.AfterFunc(ctx, func() { c.Close() })
	defer undo()
	gen := p.interrupts.Load()
	if err = g.receive(ctx, p, t, c, gen, groupQuiet); err != nil && ctx.Err() == nil {
		log.Printf("Full Music: group follower %s: %v", t.followerID, err)
	}
}
func (g *musicGroup) receive(ctx context.Context, p fullPlayer, t musicTrack, c *tls.Conn, gen uint64, quiet func() bool) error {
	c.SetDeadline(time.Now().Add(48 * time.Second))
	if err := sendGroup(c, groupMessage{Op: "join", Track: t.followerID, Session: t.group}); err != nil {
		return err
	}
	if _, err := recvGroup(c, "prepare"); err != nil {
		return err
	}
	prefix := make([]byte, groupPrefix)
	if _, err := io.ReadFull(c, prefix); err != nil {
		return err
	}
	same := func() bool {
		cur := p.state()
		return cur.quiet() || (cur.followerID == t.followerID && cur.group == t.group && cur.leader == t.leader)
	}
	end := time.Now().Add(4 * time.Second)
	for !quiet() {
		if time.Now().After(end) || !same() || !waitFor(ctx, 40*time.Millisecond) {
			return errors.New("native follower did not pause")
		}
	}
	if !same() || p.interrupts.Load() != gen {
		return errors.New("follower selection changed")
	}
	if err := sendGroup(c, groupMessage{Op: "ready"}); err != nil {
		return err
	}
	if _, err := recvGroup(c, "ping"); err != nil {
		return err
	}
	var rtt time.Duration
	var delta time.Duration
	for range clockSamples {
		first := time.Now()
		if err := sendGroup(c, groupMessage{Op: "clock"}); err != nil {
			return err
		}
		sample, err := recvGroup(c, "time")
		if err != nil {
			return err
		}
		elapsed := time.Since(first)
		if rtt == 0 || elapsed < rtt {
			rtt = elapsed
			delta = time.Unix(0, sample.Time).Sub(first.Add(elapsed / 2))
		}
	}
	if rtt > 100*time.Millisecond {
		return errors.New("group clock round trip too slow")
	}
	var err error
	if err = sendGroup(c, groupMessage{Op: "armed"}); err != nil {
		return err
	}
	m, err := recvGroup(c, "start")
	if err != nil {
		return err
	}
	start := time.Unix(0, m.Time).Add(-delta)
	if wait := time.Until(start); wait < 50*time.Millisecond || wait > 2*time.Second {
		return errors.New("invalid group launch time")
	}
	c.SetDeadline(time.Time{})
	play, cancel := context.WithTimeout(ctx, 21*time.Minute)
	defer cancel()
	userStop := false
	done := make(chan struct{})
	art := musicTrack{state: "active", id: t.followerID, cover: t.cover}
	p.art.replacement.Store(&art)
	defer p.art.replacement.Store(nil)
	go func() {
		defer close(done)
		var activity followerPlayback
		stopEvents := replacementLog{since: start, group: true}
		for waitFor(play, 200*time.Millisecond) {
			if p.interrupts.Load() != gen || stopEvents.poll(groupLog, time.Now()) == "stop" || !same() || (activity.playing(groupLog, t.followerID, time.Now()) && activity.updated.After(start)) {
				userStop = true
				cancel()
				c.SetReadDeadline(time.Now())
				return
			}
		}
	}()
	log.Printf("Full Music: group follower track %s, scheduled, clock RTT %d ms", t.followerID, rtt.Milliseconds())
	n, err := playGroupPCM(play, start, prefix, groupReader{c})
	cancel()
	<-done
	c.SetWriteDeadline(time.Now().Add(time.Second))
	if userStop {
		_ = sendGroup(c, groupMessage{Op: "user-stop"})
		return nil
	}
	if err != nil {
		return err
	}
	if n <= groupPrefix {
		return fmt.Errorf("short group audio: %d bytes", n)
	}
	if err = sendGroup(c, groupMessage{Op: "end", Bytes: n}); err != nil {
		return err
	}
	log.Printf("Full Music: group follower %s finished (%d bytes)", t.followerID, n)
	return nil
}

type groupReader struct{ c *tls.Conn }

func (r groupReader) Read(b []byte) (int, error) {
	r.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	return r.c.Read(b)
}
