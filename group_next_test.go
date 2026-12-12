package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNextFromReplacementGroupRestoresOnlyNewSoloSelection(t *testing.T) {
	for _, tc := range []struct {
		name, frame, id, group string
		first                  musicTrack
		stopped, changed, want bool
	}{
		{name: "local next", frame: "personal_assistant.scenarios.player.next_track, personal_assistant.scenarios.quasar.go_forward", id: "42", want: true},
		{name: "old group snapshot then solo", frame: "personal_assistant.scenarios.player.next_track", first: musicTrack{state: "active", id: "21", group: "old"}, id: "42", want: true},
		{name: "same song in another group", frame: "personal_assistant.scenarios.player.next_track", first: musicTrack{state: "active", id: "21", group: "other"}, id: "42"},
		{name: "new song already routed", frame: "personal_assistant.scenarios.player.next_track", first: musicTrack{state: "active", id: "42", group: "old"}, id: "42"},
		{name: "follower snapshot", frame: "personal_assistant.scenarios.player.next_track", first: musicTrack{state: "active", followerID: "42", group: "old"}, id: "42"},
		{name: "already grouped", frame: "personal_assistant.scenarios.player.next_track", id: "42", group: "group"},
		{name: "new title", id: "42"}, {name: "stopped", frame: "personal_assistant.scenarios.player.next_track", id: "42", stopped: true},
		{name: "changed while client connects", frame: "personal_assistant.scenarios.player.next_track", id: "42", changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			path := filepath.Join(t.TempDir(), "maind.log")
			stamp := func(v time.Time) string { return "[1:2] [" + v.Format("2006-01-02 15:04:05.000") + "] " }
			if err := os.WriteFile(path, []byte(stamp(now.Add(-time.Second))+"[sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx1)alice_request.TEXT_INPUT via AliceCapability\n"+stamp(now.Add(-900*time.Millisecond))+"[info] [fast_command_classifier.cpp:26] Parsed frames=["+tc.frame+"]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			state := musicTrack{state: "active", id: tc.id, group: tc.group}
			sent := false
			first := tc.first
			p := fullPlayer{art: &nativeArtwork{}, state: func() musicTrack {
				if first.state != "" {
					initial := first
					first = musicTrack{}
					return initial
				}
				return state
			}}
			if tc.stopped {
				p.art.stopAt.Store(now.UnixNano())
			}
			p.command = func(ctx context.Context, text string, allowed func() bool) error {
				if text != "играй везде" {
					t.Fatal(text)
				}
				if tc.changed {
					state.id = "other"
				}
				if allowed() {
					sent = true
					state.group = "new"
				}
				return nil
			}
			p.restoreNextRoute(context.Background(), path, musicTrack{id: "21", group: "old"}, now.Add(-3*time.Second))
			if sent != tc.want {
				t.Fatal(sent)
			}
		})
	}
}

func TestContinuingNativeUsesConfirmedPlayingTime(t *testing.T) {
	now := time.Now()
	playing := &soloPlayback{song: new(nativeSong), done: make(chan struct{})}
	if playing.active() != nil {
		t.Fatal("unconfirmed stream has a timeline")
	}
	playing.song.origin.Store(&nativeOrigin{at: now, offset: 11123 * time.Millisecond})
	if pos := playing.active().position(now.Add(4*time.Second + 719*time.Microsecond)); pos != 15123*time.Millisecond {
		t.Fatal(pos)
	}
	close(playing.done)
	if playing.active() != nil {
		t.Fatal("ended stream retained for group")
	}
}
