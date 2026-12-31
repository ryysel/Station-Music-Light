package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestMangoMixerHandoff(t *testing.T) {
	for _, event := range []string{"airplay", "speech", "off", "stop", "pcm", "timeout"} {
		t.Run(event, func(t *testing.T) {
			var paints, offs atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/led/logo":
					paints.Add(1)
				case "/led/off/logo":
					offs.Add(1)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			d, m := testLightShow(t)
			d.out = output{model: "mango", count: 3, path: "/led/logo", l: luna{srv.URL, "fixture", srv.Client()}}
			ctx := context.Background()
			eq := lightMode("eq")
			if d.tick(ctx, eq) != "eq" || !d.owned {
				t.Fatal("no starting frame")
			}
			m.pcm = false
			for i := 0; i < 2; i++ {
				if got := d.tick(ctx, eq); got != "no_pcm" || !d.owned || offs.Load() != 0 || paints.Load() != 1 {
					t.Fatal("blanked before receiver lock", got)
				}
			}
			want := "no_pcm"
			switch event {
			case "airplay":
				stop := holdReceiver(t, d.lock, false)
				defer stop()
				want = "airplay"
			case "speech":
				d.art.speechIdleUntil.Store(0)
				want = "speech"
			case "off":
				eq = lightMode("off")
				want = "off"
			case "stop":
				d.art.replacement.Store(nil)
				d.nextTrackCheck = time.Now().Add(time.Minute)
				want = "idle"
			case "pcm":
				m.pcm = true
				want = "eq"
			case "timeout":
				time.Sleep(550 * time.Millisecond)
			}
			if got := d.tick(ctx, eq); got != want {
				t.Fatal("phase", got, want)
			}
			if event == "pcm" {
				if !d.owned || offs.Load() != 0 || paints.Load() != 2 {
					t.Fatal("resume")
				}
				return
			}
			d.tick(ctx, eq)
			if d.owned || paints.Load() != 1 || (event == "airplay" && offs.Load() != 0) || (event != "airplay" && offs.Load() != 1) {
				t.Fatal("handoff", d.owned, paints.Load(), offs.Load())
			}
		})
	}
}
