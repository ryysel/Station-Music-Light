package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClassifiedContinueBelongsToSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maind.log")
	day := "2026-12-06 18:51:"
	line := func(ts, msg string) string { return "[1741:1758] [" + day + ts + "] " + msg + "\n" }
	req := line("26.857", "[sdk] [info] [directive_sequencer.cpp:758] routeDirective (xx1)alice_request.TEXT_INPUT via AliceCapability")
	frame := line("26.872", "[info] [fast_command_classifier.cpp:26] Parsed frames=[personal_assistant.scenarios.player.continue]")
	stop := time.Date(2026, 12, 6, 18, 51, 21, 0, time.UTC)
	sel := stop.Add(7 * time.Second)
	for _, tc := range []struct {
		name, prev, cur string
		ok              bool
	}{
		{"rotated", req, frame, true}, {"same file", "", req + frame, true}, {"later selection", req + frame, line("27.014", "[sdk] [info] [directive_sequencer.cpp:758] routeDirective (xx2)alice_request.TEXT_INPUT via AliceCapability"), false}, {"frame without request", "", frame, false}, {"song title", "", req + line("26.872", "[info] [fast_command_classifier.cpp:26] Parsed frames=[]"), false}, {"not a classification", "", req + line("26.872", "[speechkit] [info] Sending continue event"), false}} {
		t.Run(tc.name, func(t *testing.T) {
			for name, data := range map[string]string{path: tc.cur, path + ".1": tc.prev} {
				if err := os.WriteFile(name, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			v := classifiedPlayerIntent(path, stop, sel, continueFrame)
			if (v != 0) != tc.ok {
				t.Fatal(v)
			}
			if classifiedPlayerIntent(path, sel, sel.Add(time.Second), continueFrame) != 0 || classifiedPlayerIntent(path, stop, sel.Add(time.Minute), continueFrame) != 0 {
				t.Fatal("outdated request")
			}
		})
	}
}

func TestInputAppendedDuringPoll(t *testing.T) {
	// A completed line is appended after the caller captures now and before f.Stat().
	path := filepath.Join(t.TempDir(), "maind.log")
	now := time.Now().Truncate(time.Millisecond)
	line := "[1:2] [" + now.Add(time.Millisecond).Format("2006-01-02 15:04:05.000") + "] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)alice_request.TEXT_INPUT via AliceCapability\n"
	if e := os.WriteFile(path, []byte(line), 0600); e != nil {
		t.Fatal(e)
	}
	l := new(playerInputLog)
	l.read(path, now)
	if !l.request.IsZero() {
		t.Fatal("future command executed early")
	}
	l.read(path, now.Add(120*time.Millisecond))
	if l.request.IsZero() {
		t.Errorf("request appended 1ms into read lost on following poll, consumed %d bytes", l.active.offset)
	}
}
