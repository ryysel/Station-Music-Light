package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func pauseFixture(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "q"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

const fakePause = `echo Connected to DirectiveSequencer
touch waiting
while read -r line;do
  echo "$line" >>received
  if [ "$line" = x ];then exit 0;fi
done`

func TestWarmPause(t *testing.T) {
	for _, mode := range []string{"send", "superseded", "discard", "cancel", "during-check", "exit-error", "missing", "cold"} {
		t.Run(mode, func(t *testing.T) {
			script := fakePause
			if mode == "exit-error" {
				script = "echo Connected to DirectiveSequencer\nread -r line\necho \"$line\" >>received\nexit 3"
			}
			dir := pauseFixture(t, script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			p := fullPlayer{command: func(context.Context, string, func() bool) error { calls++; return nil }}
			if mode == "missing" {
				dir = filepath.Join(dir, "missing")
			}
			closePause := p.warmPause(ctx, dir)
			defer closePause()
			received := func() string { b, _ := os.ReadFile(filepath.Join(dir, "received")); return string(b) }
			if mode != "missing" && mode != "exit-error" {
				until := time.Now().Add(2 * time.Second)
				for {
					if _, e := os.Stat(filepath.Join(dir, "waiting")); e == nil {
						break
					}
					if time.Now().After(until) {
						t.Fatal("not connected")
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			if received() != "" {
				t.Fatal("sent before validation")
			}
			if mode == "discard" {
				closePause()
				if received() != "" {
					t.Fatal("sent on discard")
				}
				return
			}
			if mode == "cancel" {
				cancel()
				closePause()
				if received() != "" {
					t.Fatal("sent on cancellation")
				}
				return
			}
			if mode == "cold" {
				// Explicit cleanup must not resurrect the expired request.
				closePause()
			}
			err := p.command(ctx, "пауза", func() bool {
				if mode == "during-check" {
					cancel()
				}
				return mode != "superseded"
			})
			switch mode {
			case "send":
				if err != nil || received() != "o\nx\n" || calls != 0 {
					t.Fatal(received(), calls, err)
				}
				if p.command(ctx, "дальше", func() bool { return true }) != nil || calls != 1 {
					t.Fatal("lost queue command")
				}
			case "missing":
				if err != nil || calls != 1 || received() != "" {
					t.Fatal("fallback", calls, err)
				}
			case "exit-error":
				if err == nil || calls != 0 || received() != "o\n" {
					t.Fatal("retried a possible pause", calls, err)
				}
			default:
				if !errors.Is(err, errMusicSuperseded) || received() != "" || calls != 0 {
					t.Fatal("stale pause", calls, err)
				}
			}
		})
	}
}

func TestWarmPauseBounded(t *testing.T) {
	dir := pauseFixture(t, `exec sleep 20`)
	c, err := openPause(context.Background(), dir, 80*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err = c.submit(context.Background(), func() bool { t.Fatal("submitted before ready"); return false }, true); err == nil || time.Since(start) > 2*time.Second {
		t.Fatal("unbounded wait", err)
	}
	if c.available() {
		t.Fatal("expired client usable")
	}
}
