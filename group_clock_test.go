package main

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestGroupPCMRequiresConfiguredOutput(t *testing.T) {
	dir := t.TempDir()
	sink := filepath.Join(dir, "output")
	if err := os.WriteFile(sink, []byte("#!/bin/sh\nprintf failed\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if pcm, err := prepareGroupPCM(context.Background(), sink); err == nil {
		pcm.close()
		t.Fatal("an unconfigured PCM must not arm a group member")
	}
}

// A follower must translate the remote wall timestamp into its own monotonic
// deadline, even without NTP. One slow sample must not move the launch time.
func TestFollowerLaunchWithOffsetClocks(t *testing.T) {
	for _, delta := range []time.Duration{470 * time.Millisecond, -350 * time.Millisecond} {
		t.Run(delta.String(), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GROUP_TEST_DEADLINE", filepath.Join(dir, "when"))
			sink := filepath.Join(dir, "capture")
			if err := os.WriteFile(sink, []byte("#!/bin/sh\necho ready\nread -r deadline || exit 1\necho \"$deadline\" > \"$GROUP_TEST_DEADLINE\"\ncat >/dev/null\n"), 0755); err != nil {
				t.Fatal(err)
			}
			cfg := testGroupTLS(t)
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			leader, client := tls.Server(a, cfg), tls.Client(b, cfg)
			leader.SetDeadline(time.Now().Add(3 * time.Second))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			g := musicGroup{output: sink}
			track := musicTrack{state: "active", followerID: "42", group: "fixture", leader: "127.0.0.1"}
			p := fullPlayer{func() musicTrack { return musicTrack{state: "empty"} }, nil, new(nativeArtwork), new(atomic.Uint64)}
			done := make(chan error, 1)
			go func() { done <- g.receive(ctx, p, track, client, 0, func() bool { return true }, musicTrack{}) }()
			expect := func(op string) {
				t.Helper()
				if _, err := recvGroup(leader, op); err != nil {
					t.Fatal(err)
				}
			}
			send := func(m groupMessage) {
				t.Helper()
				if err := sendGroup(leader, m); err != nil {
					t.Fatal(err)
				}
			}
			expect("join")
			send(groupMessage{Op: "prepare"})
			if _, err := leader.Write(make([]byte, groupPrefix)); err != nil {
				t.Fatal(err)
			}
			expect("ready")
			send(groupMessage{Op: "ping"})
			for i := range clockSamples {
				expect("clock")
				if i == 0 {
					time.Sleep(45 * time.Millisecond)
				}
				send(groupMessage{Op: "time", Time: time.Now().Add(delta).UnixNano()})
			}
			expect("armed")
			start := time.Now().Add(350 * time.Millisecond)
			var mono unix.Timespec
			if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono); err != nil {
				t.Fatal(err)
			}
			want := mono.Nano() + time.Until(start).Nanoseconds()
			send(groupMessage{Op: "start", Time: start.Add(delta).UnixNano()})
			if _, err := leader.Write(make([]byte, bytesPerSecond)); err != nil {
				t.Fatal(err)
			}
			if err := leader.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			expect("end")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(os.Getenv("GROUP_TEST_DEADLINE"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if distance := time.Duration(got - want).Abs(); distance > 15*time.Millisecond {
				t.Fatalf("clock offset %s: launch off by %s", delta, distance)
			}
		})
	}
}
