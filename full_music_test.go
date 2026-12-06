package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleURL = "https://raw.githubusercontent.com/fcensor-data/FkCensorData_01/refs/heads/main/tracks/42"
const sampleIndex = `{"sources":[{"tracksStorages":[{"urlTemplate":"raw.githubusercontent.com/fcensor-data/FkCensorData_01/refs/heads/main/tracks/%%","trackIds":[42,{"id":"43","v":3,"durationMs":90000}]}]}]}`

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(code int, b string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(b)), ContentLength: int64(len(b))}
}
func TestIndexAndStaleRevalidation(t *testing.T) {
	index, err := parseIndex([]byte(sampleIndex))
	if err != nil {
		t.Fatal(err)
	}
	if index["42"].url != sampleURL || index["43"].durationMS != 90000 || !strings.HasSuffix(index["43"].url, "/43?v=3") {
		t.Fatal(index)
	}
	for _, s := range []string{`{}`, strings.ReplaceAll(sampleIndex, "raw.githubusercontent.com", "untrusted.example")} {
		if _, err := parseIndex([]byte(s)); err == nil {
			t.Fatal("accepted unusable index")
		}
	}
	var store indexStore
	attempt := 0
	c := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		attempt++
		switch attempt {
		case 1:
			r := response(200, sampleIndex)
			r.Header.Set("ETag", "abc")
			return r, nil
		case 2:
			if req.Header.Get("If-None-Match") != "abc" {
				t.Fatal("missing validator")
			}
			return response(304, ""), nil
		default:
			return response(503, ""), nil
		}
	})}
	for i := 0; i < 2; i++ {
		idx, err := store.update(context.Background(), c)
		if err != nil || (*idx)["42"].url != sampleURL {
			t.Fatal("index unavailable", err)
		}
	}
	if _, err := store.update(context.Background(), c); err == nil || store.current.Load() != nil {
		t.Fatal("stale replacement survived outage")
	}
	c.Transport = transportFunc(func(*http.Request) (*http.Response, error) { return response(200, sampleIndex), nil })
	if _, err := store.update(context.Background(), c); err != nil {
		t.Fatal("failed to recover", err)
	}
}
func TestNativePlaybackUntouchedOnFailure(t *testing.T) {
	for _, mode := range []string{"index offline", "503", "invalid JSON", "missing id", "missing audio", "truncated audio", "not decodable"} {
		t.Run(mode, func(t *testing.T) {
			var store indexStore
			old := trackIndex{"42": {url: sampleURL}}
			store.current.Store(&old)
			c := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == catalogURL {
					switch mode {
					case "index offline":
						return nil, errors.New("offline")
					case "503":
						return response(503, ""), nil
					case "invalid JSON":
						return response(200, "{"), nil
					case "missing id":
						return response(200, strings.Replace(sampleIndex, "[42,", "[41,", 1)), nil
					}
					return response(200, sampleIndex), nil
				}
				if req.URL.String() != sampleURL {
					t.Fatal("unexpected URL")
				}
				switch mode {
				case "missing audio":
					return response(404, ""), nil
				case "truncated audio":
					r := response(200, strings.Repeat("x", 1024))
					r.ContentLength = 9999
					return r, nil
				case "not decodable":
					return response(200, strings.Repeat("x", 4096)), nil
				}
				t.Fatal("unexpected request for audio")
				return nil, nil
			})}
			track := musicTrack{state: "active", id: "42"}
			p := fullPlayer{func() musicTrack { return track }, func(context.Context, string, func() bool) error { t.Fatal("touched native playback"); return nil }, &nativeArtwork{}, &atomic.Uint64{}}
			_ = p.replace(context.Background(), c, &store, track, nil)
			if p.art.replacement.Load() != nil {
				t.Fatal("claimed lights on failure")
			}
		})
	}
}
func TestReplacementHandoff(t *testing.T) {
	for _, mode := range []string{"eof", "output error", "skip", "stop"} {
		t.Run(mode, func(t *testing.T) {
			var st atomic.Pointer[musicTrack]
			track := musicTrack{id: "42", state: "active", cover: "cover42"}
			paused := musicTrack{state: "empty"}
			next := musicTrack{state: "active", id: "43"}
			st.Store(&track)
			var commands []string
			var stop atomic.Uint64
			art := new(nativeArtwork)
			p := fullPlayer{func() musicTrack { return *st.Load() }, func(_ context.Context, word string, allowed func() bool) error {
				if !allowed() {
					t.Fatal("unexpected command on stale track")
				}
				commands = append(commands, word)
				if word == "пауза" {
					st.Store(&paused)
				}
				return nil
			}, art, &stop}
			err := p.takeOver(context.Background(), track, func() bool { return true }, func(ctx context.Context) error {
				if art.coverURL() != track.cover {
					return errors.New("lost cover during replacement")
				}
				switch mode {
				case "output error":
					return errors.New("output failed")
				case "skip":
					st.Store(&next)
				case "stop":
					stop.Add(1)
				default:
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			})
			want := []string{"пауза"}
			switch mode {
			case "eof":
				want = append(want, "дальше")
			case "output error":
				want = append(want, "продолжи")
			}
			if !slices.Equal(commands, want) || (err != nil) != (mode == "output error") || art.replacement.Load() != nil {
				t.Fatalf("commands=%v err=%v", commands, err)
			}
		})
	}
}
func TestDecoderEOS(t *testing.T) {
	var e decoderEvents
	e.Write([]byte("...EOS: end"))
	e.Write([]byte(" of stream, role=Single"))
	if !e.eos {
		t.Fatal("missed split EOS")
	}
}

func TestSkipCancelsPreparation(t *testing.T) {
	track := musicTrack{id: "42", state: "active"}
	next := musicTrack{id: "43", state: "active"}
	var current atomic.Pointer[musicTrack]
	current.Store(&track)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var store indexStore
	client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == catalogURL {
			return response(200, sampleIndex), nil
		}
		current.Store(&next)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	p := fullPlayer{func() musicTrack { return *current.Load() }, func(context.Context, string, func() bool) error { t.Fatal("paused after a skip"); return nil }, &nativeArtwork{}, &atomic.Uint64{}}
	if err := p.replace(ctx, client, &store, track, nil); err != nil || ctx.Err() != nil || store.current.Load() == nil {
		t.Fatalf("skip failed to cancel just the old recording: %v, parent: %v", err, ctx.Err())
	}
}

// A user may skip after the plugin submitted its pause but before the native
// directive has acknowledged it. Its later empty state is not ours to claim.
func TestInterruptDuringNativePause(t *testing.T) {
	track := musicTrack{state: "active", id: "42"}
	current := track
	var interrupts atomic.Uint64
	p := fullPlayer{
		func() musicTrack { return current },
		func(_ context.Context, word string, allowed func() bool) error {
			if word != "пауза" || !allowed() {
				t.Fatalf("unexpected command: %s", word)
			}
			interrupts.Add(1)
			current = musicTrack{state: "empty"}
			return nil
		}, new(nativeArtwork), &interrupts,
	}
	var played atomic.Bool
	err := p.takeOver(context.Background(), track, func() bool { return true }, func(context.Context) error {
		played.Store(true)
		return nil
	})
	if err != nil || played.Load() {
		t.Fatalf("claimed audio after user interruption: played=%v err=%v", played.Load(), err)
	}
}
