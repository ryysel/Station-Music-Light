package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
func quasarPause(parent context.Context, allowed func() bool) error {
	// q cli starts a full maind instance and prints the readiness marker only
	// after ~3 s on Mini 2; under playback load it can take longer. The old 4 s
	// limit used on the first ready marker's wait left no time for the pause
	// handshake once the client connected.
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, quasarDir+"/q", "cli")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Dir = quasarDir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C"}
	q := &quasarReady{ready: make(chan struct{})}
	cmd.Stdout = q
	cmd.Stderr = q
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-q.ready:
	case <-ctx.Done():
		<-done
		return fmt.Errorf("native pause client did not connect: %w", ctx.Err())
	case <-done:
		return errors.New("native pause client exited before ready")
	}
	if !allowed() {
		cancel()
		<-done
		return errMusicSuperseded
	}
	if _, err = io.WriteString(stdin, "o\n"); err == nil {
		until := time.Now().Add(900 * time.Millisecond)
		for !nativeTrack().quiet() && time.Now().Before(until) && waitFor(ctx, 30*time.Millisecond) {
		}
		_, _ = io.WriteString(stdin, "x\n")
	}
	stdin.Close()
	exit := <-done
	if err != nil {
		return err
	}
	return exit
}
