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
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	art := new(nativeArtwork)
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeSpeech(ctx, luna{api.URL, "test", api.Client()}, new(atomic.Int64), new(atomic.Uint64), art)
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
	frames <- map[string]any{"transcript": "включи другую песню", "final": true}
	wait(false, false)
}
