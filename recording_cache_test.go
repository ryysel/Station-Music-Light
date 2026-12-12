package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnconfiguredGroupSkipsAudioPreparation(t *testing.T) {
	c := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network request"); return nil, nil })}
	p := fullPlayer{interrupts: new(atomic.Uint64)}
	if err := p.replace(context.Background(), c, new(indexStore), musicTrack{state: "active", group: "stock", id: "42"}, new(musicGroup)); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedRecordingCannotPauseOnRetry(t *testing.T) {
	for _, scenario := range []string{"expired file", "transferred bookmark", "decoder failure"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			helper := filepath.Join(dir, "audio")
			t.Setenv("LUNA_MEDIA_IO", helper)
			decoder := func(script string) {
				t.Helper()
				if err := os.WriteFile(helper, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			decoder("head -c 610000 /dev/zero")
			frame := make([]byte, 417)
			copy(frame, []byte{0xff, 0xfb, 0x90, 0})
			valid := string(bytes.Repeat(frame, 3450))
			data := string(bytes.Repeat(frame, 120)) // 3.13 seconds vs the catalog's 90
			if scenario == "decoder failure" {
				data = valid
				decoder("exit 1")
			}
			rec := recording{sampleURL, 90000}
			choice := musicTrack{state: "active", id: "42", group: sessionFingerprint("new")}
			mark := groupBookmark{id: choice.id, offset: time.Second, session: sessionFingerprint("old"), at: time.Now().Add(-16 * time.Minute)}
			if scenario == "transferred bookmark" {
				mark.transferred = true
				mark.at = time.Now().Add(-time.Minute)
			}
			g := musicGroup{Self: "127.0.0.81", Members: []string{"127.0.0.81", "127.0.0.82"}, tls: testGroupTLS(t), bookmark: mark, cachedRecording: rec, store: new(indexStore)}
			defer g.forgetRecording()
			g.expireRecording(musicTrack{state: "empty"}, time.Now())
			idx := trackIndex{choice.id: rec}
			g.store.current.Store(&idx)
			var downloads int
			var changed atomic.Bool
			g.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == catalogURL {
					return response(304, ""), nil
				}
				downloads++
				// Once valid bytes are available, change the selection during download.
				// Validation may cache the file but the worker must not interrupt playback.
				if downloads == 3 {
					changed.Store(true)
				}
				return response(200, data), nil
			})}
			p := fullPlayer{state: func() musicTrack {
				if changed.Load() {
					return musicTrack{state: "empty"}
				}
				return choice
			}, command: func(_ context.Context, s string, _ func() bool) error {
				t.Fatal("unexpected native command", s)
				return nil
			}, art: new(nativeArtwork), interrupts: new(atomic.Uint64)}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for i := 1; i <= 2; i++ {
				var err error
				if mark.transferred && i == 1 {
					g.stopped.Store(&stoppedRecording{mark: mark, revision: recordingRevision(rec)})
					p.art.lastSpeech.Store(&resumeRequest{at: time.Now().Add(-time.Second), play: true, everywhere: true})
					var handled bool
					handled, err = g.handleResume(ctx, p, choice, filepath.Join(dir, "log"), time.Now())
					if !handled {
						t.Fatal("missing group return")
					}
				} else {
					err = p.replace(ctx, g.client, g.store, choice, &g)
				}
				if err == nil || downloads != i || g.cached != nil || g.cachedDuration != 0 || g.bookmark != mark {
					t.Fatalf("attempt %d: error=%v downloads=%d cached=%v mark=%v", i, err, downloads, g.cached != nil, g.bookmark)
				}
				if scenario != "decoder failure" && err.Error() != "catalog duration mismatch" {
					t.Fatal(err)
				}
			}
			decoder("head -c 610000 /dev/zero")
			data = valid
			if err := p.replace(ctx, g.client, g.store, choice, &g); err != nil || downloads != 3 || g.cached == nil || g.cachedDuration < 89*time.Second {
				t.Fatal("failed to reload repaired file", err, downloads, g.cachedDuration)
			}
		})
	}
}
