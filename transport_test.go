package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAirPlayTransportVocabulary(t *testing.T) {
	actions := map[string]string{"Pause": "stop", "Play": "play", "Previous": "previous", "Restart": "restart", "Next": "next"}
	if len(transportCommands) != 3732 {
		t.Fatalf("unexpected dictionary size: %d", len(transportCommands))
	}
	for phrase, action := range transportCommands {
		want, ok := actions[action]
		if !ok {
			t.Fatalf("unknown action %q", action)
		}
		if got := playbackIntent("Алиса, " + phrase + "!"); got != want {
			t.Fatalf("%q: got %q want %q", phrase, got, want)
		}
		for _, other := range []string{"не " + phrase, phrase + " и включи свет"} {
			if got := playbackIntent(other); got != "" {
				t.Fatalf("matched %q as %q", other, got)
			}
		}
	}
	for phrase, want := range map[string]string{"АЛИСА,   хватит!": "stop", "Хватит музыки, пожалуйста.": "stop", "не хватит ли нам времени": "", "расскажи про стоп-кран": "", "Алиса, тише!": "volume"} {
		if got := playbackIntent(phrase); got != want {
			t.Fatalf("%q: got %q, want %q", phrase, got, want)
		}
	}
}

// Exercise the runtime speech reader and replacement cancellation together:
// the native player is already paused and never posts another directive.
func TestEnoughStopsReplacementWithoutResumingQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	phrases := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/speech/next" || r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		select {
		case e := <-phrases:
			json.NewEncoder(w).Encode(e)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	var idle, interrupts = new(atomic.Int64), new(atomic.Uint64)
	art := new(nativeArtwork)
	l := luna{server.URL, "fixture", server.Client()}
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); observeSpeech(worker, l, idle, interrupts, art) }()
	defer func() { stop(); <-done }()
	track := musicTrack{state: "active", id: "42"}
	var paused atomic.Bool
	var commands []string
	p := fullPlayer{func() musicTrack {
		if paused.Load() {
			return musicTrack{state: "empty"}
		}
		return track
	}, func(_ context.Context, s string, allowed func() bool) error {
		if !allowed() {
			t.Error("unexpected invalid command")
		}
		commands = append(commands, s)
		paused.Store(true)
		return nil
	}, art, interrupts}
	err := p.takeOver(ctx, track, func() bool { return true }, func(play context.Context) error {
		phrases <- map[string]any{"transcript": "хватит", "final": false}
		phrases <- map[string]any{"transcript": "хватит", "final": true, "initial_snapshot": true}
		phrases <- map[string]any{"transcript": "не останавливай музыку", "final": true}
		phrases <- map[string]any{"transcript": "Алиса, хватит!", "final": true, "source": "voice"}
		<-play.Done()
		return play.Err()
	})
	if err != nil || ctx.Err() != nil || interrupts.Load() != 1 || art.replacement.Load() != nil || strings.Join(commands, ",") != "пауза" {
		t.Fatalf("err=%v parent=%v interrupts=%d commands=%v", err, ctx.Err(), interrupts.Load(), commands)
	}
}
