package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Native q cli's explicit pause (o) does not issue another Alice request.
// A readiness marker can be split between writes. Do not retain CLI output.
type quasarReady struct {
	mu    sync.Mutex
	ready chan struct{}
	tail  []byte
	seen  bool
}

func (q *quasarReady) Write(b []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	const marker = "Connected to DirectiveSequencer"
	if !q.seen {
		v := append(q.tail, b...)
		if bytes.Contains(v, []byte(marker)) {
			close(q.ready)
			q.seen = true
		}
		q.tail = append(q.tail[:0], v[max(0, len(v)-len(marker)+1):]...)
	}
	return len(b), nil
}

// A single request owns this CLI. Starting q only connects; there is no
// input until the caller has validated the recording and the current queue.
type pauseClient struct {
	ctx         context.Context
	cancel      context.CancelFunc
	in          io.WriteCloser
	ready, done chan struct{}
	exit        error // published by closing done
}

func openPause(parent context.Context, dir string, limit time.Duration) (*pauseClient, error) {
	ctx, cancel := context.WithTimeout(parent, limit)
	cmd := exec.CommandContext(ctx, dir+"/q", "cli")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C"}
	q := &quasarReady{ready: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = q, q
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		cancel()
		stdin.Close()
		return nil, err
	}
	c := &pauseClient{ctx: ctx, cancel: cancel, in: stdin, ready: q.ready, done: make(chan struct{})}
	go func() { c.exit = cmd.Wait(); close(c.done) }()
	return c, nil
}

func (c *pauseClient) close() {
	c.cancel()
	<-c.done
	c.in.Close()
}

func (c *pauseClient) available() bool {
	select {
	case <-c.done:
		return false
	default:
		return c.ctx.Err() == nil
	}
}

func (c *pauseClient) submit(ctx context.Context, allowed func() bool, timed bool) error {
	defer c.close()
	stop := context.AfterFunc(ctx, c.cancel)
	defer stop()
	started := time.Now()
	select {
	case <-c.ready:
	case <-c.ctx.Done():
		return c.ctx.Err()
	case <-c.done:
		return errors.New("native pause client exited before ready")
	}
	ready := time.Now()
	if ctx.Err() != nil || !c.available() {
		return errMusicSuperseded
	}
	// A newer input may arrive while the queue guard checks its log cursor.
	if !allowed() || ctx.Err() != nil || !c.available() {
		return errMusicSuperseded
	}
	sent := time.Now()
	// Never retry after this write: even an error can mean partial delivery.
	if _, err := io.WriteString(c.in, "o\n"); err != nil {
		return err
	}
	until := sent.Add(900 * time.Millisecond)
	for !nativeTrack().quiet() && time.Now().Before(until) && waitFor(c.ctx, 30*time.Millisecond) {
	}
	quiet := time.Now()
	_, _ = io.WriteString(c.in, "x\n")
	c.in.Close()
	<-c.done
	if timed {
		log.Printf("Full Music: pause ms: wait=%d check=%d observe=%d exit=%d",
			ready.Sub(started).Milliseconds(), sent.Sub(ready).Milliseconds(), quiet.Sub(sent).Milliseconds(), time.Since(quiet).Milliseconds())
	}
	return c.exit
}

func quasarPause(ctx context.Context, allowed func() bool) error {
	c, err := openPause(ctx, quasarDir, 4*time.Second)
	if err != nil {
		return err
	}
	return c.submit(ctx, allowed, false)
}

// Keep the stock path if a slow download outlasts this speculative client.
// The wrapper belongs to a copy of fullPlayer for one edition call only.
func (p *fullPlayer) warmPause(ctx context.Context, dir string) func() {
	c, err := openPause(ctx, dir, 6*time.Second)
	if err != nil {
		return func() {}
	}
	next := p.command
	p.command = func(ctx context.Context, word string, allowed func() bool) error {
		if word != "пауза" {
			return next(ctx, word, allowed)
		}
		deadline, _ := c.ctx.Deadline()
		if ctx.Err() != nil || c.ctx.Err() == context.Canceled {
			return errMusicSuperseded
		}
		if !c.available() || time.Until(deadline) < 1500*time.Millisecond {
			c.close()
			return next(ctx, word, allowed)
		}
		submit, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		return c.submit(submit, allowed, true)
	}
	return c.close
}
