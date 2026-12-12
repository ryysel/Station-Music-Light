package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMediaDiscoveryRetriesUntilReady(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	t.Setenv("LUNA_MEDIA_IO", helper)
	t.Setenv("HELPER_DIR", dir)
	if err := os.WriteFile(helper, []byte(`#!/bin/sh
printf '%s\n' "$1" >> "$HELPER_DIR/calls"
if [ ! -f "$HELPER_DIR/up" ]; then touch "$HELPER_DIR/up"; exit 1;fi
echo '{"api":1,"decode":true,"pcm_now":true,"clocked_pcm":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device" {
			w.Write([]byte(`{"model":"yandexmini_2","features":["led.ring.rgb","led.ring.12"]}`))
			return
		}
		w.Write([]byte(`{"phase":"idle"}`))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2600*time.Millisecond)
	defer cancel()
	run(ctx, luna{srv.URL, "test", srv.Client()})
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "capabilities") != 2 {
		t.Fatalf("want one failure and one successful probe, got %s", b)
	}
}
func TestPaletteTimeoutAndRecovery(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	t.Setenv("LUNA_MEDIA_IO", helper)
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nread -r req || exit 1\nwhile read -r line;do :;done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3200*time.Millisecond)
	defer cancel()
	p := new(stationPalette)
	defer p.close()
	start := time.Now()
	err := p.update(ctx, &[3]float64{1, 0, 0})
	d := time.Since(start)
	if ctx.Err() != nil || d > time.Second || err == nil || p.active || p.cmd != nil {
		t.Fatalf("palette timeout %s, err=%v", d, err)
	}
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nwhile read -r line;do echo true;done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p.nextCheck = time.Time{}
	if e := p.update(ctx, &[3]float64{1, 0, 0}); e != nil || !p.active {
		t.Fatal("same color did not recover", e)
	}
	if e := p.update(ctx, nil); e != nil || p.active || p.cmd != nil {
		t.Fatal("lease not released", e)
	}
}

func TestShutdownCancelsCatalogFetch(t *testing.T) {
	// Hold the first refresh open until the service context is cancelled. A
	// shutdown must stop both the player poller and its network worker.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	var requests atomic.Int32
	started := make(chan struct{})
	returned := make(chan struct{})
	http.DefaultTransport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != catalogURL || requests.Add(1) != 1 {
			t.Errorf("unexpected parallel refresh")
			return response(503, ""), nil
		}
		close(started)
		<-r.Context().Done()
		close(returned)
		return nil, r.Context().Err()
	})
	done := make(chan struct{})
	go func() { defer close(done); runFullMusic(ctx, new(nativeArtwork), new(atomic.Uint64), false) }()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("catalog refresh missing")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("service failed to stop")
	}
	select {
	case <-returned:
	default:
		t.Fatal("network worker outlived service")
	}
}
