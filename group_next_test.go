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

func TestNextWithSuppressedNativeBroadcast(t *testing.T) {
	const reuse = "Use last multiroom token for directive audio_play: old"
	const suppressed = "MultiroomBroadcast processing temporarily suppressed"
	for _, tc := range []struct {
		name, change string
		want         bool
	}{
		{"suppressed", "", true}, {"rotated", "rotate", true}, {"token only", "no suppression", false}, {"other token", "unrelated", false}, {"native master", "master", false}, {"late unrelated suppression", "late", false}, {"no audio directive", "missing", false}, {"new route before send", "rerouted", false}, {"new input before send", "superseded", false}, {"not an SDK event", "wrong origin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "maind.log")
			now := time.Now().Truncate(time.Millisecond)
			line := func(ms int, msg string) string {
				return "[20232:20265] [" + now.Add(time.Duration(ms)*time.Millisecond).Format("2006-01-02 15:04:05.000") + "] " + msg + "\n"
			}
			const sdk = "[sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)"
			const pre = "[multiroom] [info] [multiroom_preprocessor.cpp:274] "
			const cap = "[multiroom] [info] [multiroom_capability.cpp:769] "
			const input = sdk + "alice_request.TEXT_INPUT via AliceCapability"
			first := line(-3000, input) + line(-2979, "[info] [fast_command_classifier.cpp:26] Parsed frames=[personal_assistant.scenarios.player.next_track, personal_assistant.scenarios.quasar.go_forward]")
			token := reuse
			if tc.change == "unrelated" {
				token += "2"
			}
			first += line(-2071, pre+token)
			last := ""
			if tc.change != "missing" {
				last += line(-2023, sdk+"audio_play via AudioPlayerCapability")
			}
			switch tc.change {
			case "late":
				last += line(-600, cap+suppressed)
			case "wrong origin":
				last += line(-2000, pre+suppressed)
			case "no suppression":
			default:
				last += line(-2000, cap+suppressed)
			}
			master := line(-400, cap+"Mode change to MASTER, multiroomSessionId=fixture")
			if tc.change == "master" {
				last += master
			}
			write := func(name, content string) {
				if err := os.WriteFile(name, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.change == "rotate" {
				write(path+".1", first)
				first = ""
			}
			write(path, first+last)
			prev := musicTrack{state: "active", id: "50400505", group: sessionFingerprint("old")}
			cur := musicTrack{state: "active", id: "104102778", group: prev.group}
			sent := 0
			p := fullPlayer{art: &nativeArtwork{}, state: func() musicTrack { return cur }}
			p.command = func(ctx context.Context, text string, allowed func() bool) error {
				if text != "играй везде" {
					t.Fatal(text)
				}
				if tc.change == "rerouted" {
					write(path, first+last+master)
				}
				if tc.change == "superseded" {
					write(path, first+last+line(-200, input))
				}
				if !allowed() {
					return context.Canceled
				}
				sent++
				cur.group = sessionFingerprint("new")
				return nil
			}
			p.restoreNextRoute(context.Background(), path, prev, now.Add(-15*time.Second))
			if (sent == 1) != tc.want || sent > 1 {
				t.Fatalf("route commands: %d; want restoration: %t", sent, tc.want)
			}
		})
	}
}
