package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShortNextFromCurrentReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maind.log")
	start := time.Now().Truncate(time.Millisecond)
	hit := "[command_spotter_capability.cpp:309] Command phrase spotted: дальше"
	handled := "[directive_sequencer.cpp:758] routeDirective (xx01234567)alice_request.TEXT_INPUT via AliceCapability"
	put := func(tick time.Duration, msg string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := fmt.Fprintf(f, "[2098:2131] [%s] [sdk] [info] %s\n", start.Add(tick).Format("2006-01-02 15:04:05.000"), msg); err != nil {
			t.Fatal(err)
		}
	}
	events := shortNextLog{handled: start}
	check := func(after time.Duration, want bool) {
		t.Helper()
		if got := events.ready(path, start.Add(after)); got != want {
			t.Fatalf("at %s: ready=%v, want %v", after, got, want)
		}
	}
	put(-time.Second, hit)
	put(0, "[other.cpp:309] Command phrase spotted: дальше")
	put(0, hit+" пожалуйста")
	check(time.Second, false)
	put(2*time.Second, hit)
	check(2200*time.Millisecond, false)
	check(2800*time.Millisecond, true)
	put(2850*time.Millisecond, handled)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	put(2900*time.Millisecond, "unrelated")
	check(3*time.Second, false)
	put(4*time.Second, hit)
	check(5*time.Second, true)
	check(9*time.Second, false)
}
