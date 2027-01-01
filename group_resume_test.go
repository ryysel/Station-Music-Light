package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroupResumePriority(t *testing.T) {
	stop := time.Now().Add(-time.Hour)
	mark := groupBookmark{id: "25319594", offset: 11832 * time.Millisecond, session: sessionFingerprint("last group"), at: stop}
	for _, tc := range []struct {
		name                                            string
		delay                                           time.Duration
		text                                            string
		local, same, grouped, wantGroup, wantLocalRoute bool
	}{
		{name: "firmware resumed wrong ID after eight seconds", delay: 8 * time.Second, text: "продолжи", wantGroup: true},
		{name: "boundary", delay: 5 * time.Minute, text: "продолжи", same: true, wantGroup: true},
		{name: "plain resume after boundary", delay: 5*time.Minute + time.Millisecond, text: "продолжи", same: true},
		{name: "late firmware group", delay: 6 * time.Minute, text: "продолжи", grouped: true, wantLocalRoute: true},
		{name: "local choice overrides recent stop", delay: 8 * time.Second, text: "продолжи", local: true},
		{name: "explicit anywhere after a day and local selection", delay: 24 * time.Hour, text: "Алиса, продолжи везде!", local: true, wantGroup: true},
		{name: "same title selected again", delay: 8 * time.Second, text: "включи песню Мама, я люблю", same: true},
		{name: "ordinary route command", delay: 8 * time.Second, text: "играй везде"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := musicGroup{Self: "127.0.0.2"}
			g.stopped.Store(&stoppedRecording{mark: mark, revision: "fixture"})
			r := &g.resumePolicy
			if tc.local {
				chosen := musicTrack{state: "active", id: "15"}
				r.choose(context.Background(), &g, chosen, resumeRequest{}, stop.Add(time.Second), true)
			}
			at := stop.Add(tc.delay)
			intent := playbackIntent(tc.text)
			req := resumeRequest{at: at, play: intent == "play" || intent == "play-everywhere", everywhere: intent == "play-everywhere"}
			selected := musicTrack{id: "46429156", state: "active"}
			if tc.same {
				selected.id = mark.id
			}
			if tc.grouped {
				selected.group = "native"
			}
			ret := r.choose(context.Background(), &g, selected, req, at.Add(2*time.Second), true)
			if tc.wantGroup {
				if ret == nil || ret.local || ret.saved.mark != mark || ret.track.id != mark.id || ret.track.group == "" || ret.selected != selected {
					t.Fatalf("group: %#v", ret)
				}
			} else if tc.wantLocalRoute {
				if ret == nil || !ret.local {
					t.Fatalf("local: %#v", ret)
				}
			} else if ret != nil {
				t.Fatalf("stole native queue: %#v", ret)
			}
			if g.stopped.Load().mark != mark {
				t.Fatal("lost separate group bookmark")
			}
			if r.choose(context.Background(), &g, selected, req, at.Add(3*time.Second), false) != nil {
				t.Fatal("handled request twice")
			}
		})
	}
}
func TestGroupResumeUsesLatestRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maind.log")
	day := "[1:2] [2026-12-07 14:17:"
	request := func(ts string) string {
		return day + ts + "] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)alice_request.TEXT_INPUT via AliceCapability\n"
	}
	frame := day + "28.530] [info] [fast_command_classifier.cpp:26] Parsed frames=[personal_assistant.scenarios.player.continue]\n"
	now := time.Date(2026, 12, 7, 14, 17, 34, 0, time.Local)
	text := request("28.518") + frame
	art := new(nativeArtwork)
	var l playerInputLog
	put := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(text)
	r := l.latest(path, art, now)
	if !r.play || r.everywhere {
		t.Fatal(r)
	}
	text += day + "29.122] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)start_multiroom via MultiroomCapability\n"
	put(text)
	if l.latest(path, art, now).everywhere {
		t.Fatal("native route mistaken for explicit scope")
	}
	art.lastSpeech.Store(&resumeRequest{at: r.at.Add(450 * time.Millisecond), play: true})
	if got := l.latest(path, art, now); got.everywhere || !got.at.Equal(r.at) {
		t.Fatal("transcript should decide scope", got)
	}
	put(text + request("31.100"))
	if l.latest(path, art, now).play {
		t.Fatal("stale continue survived a newer request")
	}
}

func TestGroupResumeFinalSpeech(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := make(chan map[string]any, 4)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/speech/next") {
			http.NotFound(w, r)
			return
		}
		select {
		case e := <-frames:
			json.NewEncoder(w).Encode(e)
		case <-ctx.Done(): // the POST body can keep the server request active during teardown
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	art := new(nativeArtwork)
	idle := new(atomic.Int64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeSpeech(ctx, luna{api.URL, "test", api.Client()}, idle, new(atomic.Uint64), art)
	}()
	defer func() { cancel(); <-done }()
	frames <- map[string]any{"transcript": "продолжи везде", "final": true, "initial_snapshot": true}
	frames <- map[string]any{"transcript": "продолжи везде", "final": false}
	frames <- map[string]any{"transcript": "Алиса, продолжи везде!", "final": true}
	wait := func(play, all bool) {
		t.Helper()
		for ctx.Err() == nil {
			if got := art.lastSpeech.Load(); got != nil && got.play == play && got.everywhere == all {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("missing speech decision")
	}
	wait(true, true)
	mark := groupBookmark{id: "42", solo: true, at: time.Now().Add(-30 * time.Second), offset: 82 * time.Second, native: 23 * time.Second}
	track := musicTrack{state: "active", id: mark.id}
	selected := time.Now()
	frames <- map[string]any{"transcript": "включи другую песню", "final": true}
	wait(false, false)
	for _, when := range []time.Time{selected, time.Now()} {
		got, why := mark.handoff(track, mark.resumeIntent(track, art, when), time.Now(), 2*time.Second, "estimated")
		if got != 0 {
			t.Fatalf("fresh title sought %s (%s)", got, why)
		}
	}
	track.offsetMS = mark.native.Milliseconds()
	if _, _, ok := mark.position(track, mark.resumeIntent(track, art, time.Now()), time.Now()); ok {
		t.Fatal("explicit title lost to stale native position")
	}
	frames <- map[string]any{"transcript": "продолжи", "final": true}
	wait(true, false)
	play := art.lastSpeech.Load()
	// A non-spotter volume command also opens a VOICE_INPUT. It must not
	// erase the transport decision or manufacture a new continue timestamp.
	time.Sleep(2 * time.Millisecond)
	path := filepath.Join(t.TempDir(), "maind.log")
	row := func(at time.Time) string {
		return "[1:2] [" + at.Format("2006-01-02 15:04:05.000") + "] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (x)listen.VOICE_INPUT via AliceCapability\n"
	}
	log := row(play.at) + row(time.Now())
	if err := os.WriteFile(path, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	frames <- map[string]any{"transcript": "тише", "phase": "idle", "final": true}
	for idle.Load() == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	var input playerInputLog
	if req := input.latest(path, art, time.Now()); !req.play || !req.at.Equal(play.at.Truncate(time.Millisecond)) {
		t.Fatal("volume replaced the play request", req)
	}
	if err := os.WriteFile(path, []byte(log+row(time.Unix(0, art.volumeAt.Load()).Add(2*time.Millisecond))), 0600); err != nil {
		t.Fatal(err)
	}
	if input.latest(path, art, time.Now().Add(5*time.Millisecond)).play {
		t.Fatal("a later request inherited continue")
	}
	track.offsetMS = 0
	if ctx.Err() != nil || mark.resumeIntent(track, art, time.Now()) <= 0 {
		t.Fatal("volume discarded the continue")
	}
	if mark.resumeIntent(track, art, time.Now()) > 0 {
		t.Fatal("reused a consumed continue")
	}
}

// The device attaches its request ID to the redirect, but reports its own
// paused track and position (148345 / 7.33 s), not the Full Music bookmark.
const pausedRedirectJSON = `{"name":"@@mm_semantic_frame","type":"server_action","payload":{"analytics":{"purpose":"multiroom_redirect"},"typed_semantic_frame":{"music_play_semantic_frame":{"location":{"user_iot_room_value":"everywhere"},"object_type":{"enum_value":"Track"},"object_id":{"string_value":"148345"},"offset_sec":{"double_value":7.33}}}}}`

func TestPausedEverywhereRedirect(t *testing.T) {
	const requestID = "10000000-0000-0000-0000-000000000001"
	const otherID = "20000000-0000-0000-0000-000000000002"
	at := time.Now().Truncate(time.Millisecond)
	row := func(delay time.Duration, body string) string {
		return "[1:2] [" + at.Add(delay).Format("2006-01-02 15:04:05.000") + "] " + body + "\n"
	}
	route := func(op, via, id string) string {
		return "[sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)" + op + " via " + via + ", vins=" + id
	}
	input := row(0, route("alice_request.TEXT_INPUT", "AliceCapability", requestID))
	scope := row(time.Second, route("multiroom_semantic_frame", "MultiroomCapability", requestID))
	frame := row(time.Second+time.Millisecond, "[multiroom] [info] [multiroom_capability.cpp:379] Multiroom semantic frame: "+pausedRedirectJSON)
	selected := musicTrack{state: "active", group: "new", id: "148345"}
	mark := groupBookmark{id: "25319594", session: sessionFingerprint("previous"), at: at.Add(-time.Hour), offset: 17704 * time.Millisecond}
	for _, tc := range []struct {
		name, log                string
		active, gap, final, want bool
	}{
		{name: "paused text resume after a local choice and an hour", log: input + scope + frame, want: true},
		{name: "playing local music is promoted", log: input + scope + frame, active: true},
		{name: "no observation during solo replacement", log: input + scope + frame, gap: true},
		{name: "explicit different words", log: input + scope + frame, final: true},
		{name: "plain continue wins over a native route", log: input + row(time.Millisecond, "[info] [fast_command_classifier.cpp:26] Parsed frames=["+continueFrame+"]") + scope + frame},
		{name: "named song without a pause point", log: input + scope + strings.Replace(frame, `,"offset_sec":{"double_value":7.33}`, "", 1)},
		{name: "different room", log: input + scope + strings.Replace(frame, "everywhere", "here", 1)},
		{name: "foreign response", log: input + strings.Replace(scope, requestID, otherID, 1) + frame},
		{name: "stale answer after new title", log: input + row(500*time.Millisecond, route("alice_request.TEXT_INPUT", "AliceCapability", otherID)) + scope + frame},
		{name: "unrelated native selection", log: input + scope + strings.Replace(frame, "148345", "99", 1)},
		{name: "unattributed semantic body", log: input + frame},
		{name: "unrelated source", log: input + scope + strings.Replace(frame, "multiroom_capability.cpp", "multiroom_preprocessor.cpp", 1)},
		{name: "route alone", log: input + row(time.Second, route("start_multiroom", "MultiroomCapability", requestID))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "maind.log")
			if err := os.WriteFile(path, []byte(tc.log), 0600); err != nil {
				t.Fatal(err)
			}
			art := new(nativeArtwork)
			if tc.final {
				art.lastSpeech.Store(&resumeRequest{at: at.Add(250 * time.Millisecond)})
			}
			var l playerInputLog
			var pause pausedRequest
			before := at.Add(-100 * time.Millisecond)
			if tc.gap {
				before = at.Add(-time.Minute)
			}
			pause.observe(time.Time{}, before, !tc.active)
			req := l.latest(path, art, at.Add(1500*time.Millisecond))
			pause.observe(l.request, at.Add(100*time.Millisecond), !tc.active)
			req = pause.resolve(req, selected)
			g := new(musicGroup)
			g.stopped.Store(&stoppedRecording{mark: mark, revision: "r"})
			g.resumePolicy.localChoice = at.Add(-time.Minute)
			ret := g.resumePolicy.choose(context.Background(), g, selected, req, at.Add(2*time.Second), true)
			if tc.want {
				if ret == nil || ret.local || ret.track.id != mark.id || ret.saved.mark.offset != mark.offset {
					t.Fatalf("missing saved group: %+v", ret)
				}
				if again := g.resumePolicy.choose(context.Background(), g, selected, req, at.Add(3*time.Second), false); again != nil {
					t.Fatal("request consumed twice")
				}
			} else if ret != nil && !ret.local {
				t.Fatalf("stole native route: %+v", ret)
			}
		})
	}
}

func TestSelectionBeforeClassification(t *testing.T) {
	for _, scenario := range []string{"early frame", "late frame", "title first", "title late", "stop", "AirPlay", "new ID", "new request", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			at := time.Now().Truncate(time.Millisecond).Add(-time.Second)
			row := func(ms int, msg string) string {
				return "[1:2] [" + at.Add(time.Duration(ms)*time.Millisecond).Format("2006-01-02 15:04:05.000") + "] " + msg + "\n"
			}
			const event = "[sdk] [info] [directive_sequencer.cpp:767] routeDirective (x)alice_request.TEXT_INPUT via AliceCapability"
			input := row(0, event)
			intent := continueFrame
			if strings.HasPrefix(scenario, "title") {
				intent = ""
			}
			frame := row(170, "[info] [fast_command_classifier.cpp:26] Parsed frames=["+intent+"]")
			path := filepath.Join(t.TempDir(), "maind.log")
			sel := musicTrack{state: "active", id: "148345"}
			p := fullPlayer{state: func() musicTrack { return sel }, art: new(nativeArtwork), interrupts: new(atomic.Uint64)}
			// Fail the catalog request after (and only after) deciding to return.
			g := musicGroup{client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { return response(503, ""), nil })}, store: new(indexStore)}
			g.stopped.Store(&stoppedRecording{mark: groupBookmark{session: sessionFingerprint("prior"), id: "25319594", at: at.Add(-time.Minute), offset: 16 * time.Second}})
			poll := func(text string, ms int) bool {
				t.Helper()
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
				handled, err := g.handleResume(context.Background(), p, sel, path, at.Add(time.Duration(ms)*time.Millisecond))
				if err != nil {
					t.Fatal(err)
				}
				return handled
			}
			if scenario != "early frame" && scenario != "title first" {
				if poll(input, 120) || g.resumePolicy.pending == nil || !g.resumePolicy.localChoice.IsZero() {
					t.Fatal("premature decision")
				}
			}
			switch scenario {
			case "stop":
				p.art.stopAt.Store(at.Add(150 * time.Millisecond).UnixNano())
			case "AirPlay":
				sel = musicTrack{state: "airplay"}
			case "new ID":
				sel.id = "43"
			case "new request":
				frame += row(200, event)
			case "timeout":
				if poll(input, 720) || g.resumePolicy.pending != nil || g.resumePolicy.localChoice.IsZero() {
					t.Fatal("unbounded wait for classifier")
				}
				frame = row(770, "[info] [fast_command_classifier.cpp:26] Parsed frames=["+intent+"]")
			}
			want := scenario == "early frame" || scenario == "late frame"
			ms := 240
			if scenario == "timeout" {
				ms = 840
			}
			if poll(input+frame, ms) != want || g.resumePolicy.pending != nil || g.stopped.Load() == nil {
				t.Fatal("wrong queue or lost bookmark")
			}
			if strings.HasPrefix(scenario, "title") && g.resumePolicy.localChoice.IsZero() {
				t.Fatal("local title ignored")
			}
			if poll(input+frame, ms+120) {
				t.Fatal("repeated decision")
			}
		})
	}
}
