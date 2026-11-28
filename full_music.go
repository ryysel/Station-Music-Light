package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

func stopPhrase(text string) bool {
	text = strings.Trim(strings.ToLower(strings.TrimSpace(text)), ".,!?")
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "алиса,"), "алиса "))
	switch text {
	case "стоп", "пауза", "на паузу", "останови музыку", "выключи музыку", "поставь на паузу":
		return true
	}
	return false
}

type fullPlayer struct {
	state   func() musicTrack
	command func(context.Context, string, func() bool) error
	art     *nativeArtwork
	stops   *atomic.Uint64
}

func runFullMusic(ctx context.Context, art *nativeArtwork, stops *atomic.Uint64) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var store indexStore
	done := make(chan struct{})
	go func() { defer close(done); store.refresh(ctx, client) }()
	defer func() { <-done }()
	p := fullPlayer{nativeTrack, quasarText, art, stops}
	last := p.state().id
	for waitFor(ctx, 250*time.Millisecond) {
		t := p.state()
		if t.state == "unknown" {
			continue
		}
		if t.id == "" {
			last = ""
			continue
		}
		if t.id == last {
			continue
		}
		last = t.id
		index := store.current.Load()
		if index == nil {
			continue
		}
		if _, ok := (*index)[t.id]; !ok {
			continue
		}
		if err := p.replace(ctx, client, &store, t); err != nil && ctx.Err() == nil {
			log.Printf("Full Music: track %s: %v", t.id, err)
		}
	}
}
func (p fullPlayer) replace(ctx context.Context, c *http.Client, store *indexStore, t musicTrack) error {
	// Preparation never interrupts the original. If the owner skipped or paused
	// during a download or decode, leave the new playback alone.
	stops := p.stops.Load()
	// HTTP requests already have their own client timeout. Start the local
	// decode budget only after the complete file is on the station.
	index, err := store.update(ctx, c)
	if err != nil {
		return nil
	}
	rec, ok := (*index)[t.id]
	if !ok || p.state().id != t.id {
		return nil
	}
	prep, cancelPrep := context.WithCancel(ctx)
	defer cancelPrep()
	// A slow verification must not hold up the next selection or pause a
	// different track. Stop observing before the plugin issues its own pause.
	go func() {
		for waitFor(prep, 250*time.Millisecond) {
			current := p.state()
			if p.stops.Load() != stops || (current.state != "unknown" && current.id != t.id) {
				cancelPrep()
				return
			}
		}
	}()
	f, err := downloadRecording(prep, c, rec)
	if err != nil {
		if prep.Err() != nil {
			return nil
		}
		return fmt.Errorf("audio unavailable")
	}
	defer f.Close()
	verify, cancelVerify := context.WithTimeout(prep, 3*time.Minute)
	defer cancelVerify()
	useMPG := false
	expected, err := decodeRecording(verify, f, false, false)
	if err != nil && verify.Err() == nil {
		if _, available := exec.LookPath("mpg123"); available == nil {
			useMPG = true
			expected, err = decodeRecording(verify, f, false, true)
		}
	}
	verifyErr := verify.Err()
	if prep.Err() != nil {
		return nil
	}
	cancelPrep()
	if err != nil {
		if verifyErr != nil {
			return fmt.Errorf("replacement verification: %w", verifyErr)
		}
		return fmt.Errorf("cannot decode replacement: %w", err)
	}
	duration := time.Duration(expected) * time.Second / time.Duration(bytesPerSecond)
	if rec.durationMS > 0 {
		delta := duration - time.Duration(rec.durationMS)*time.Millisecond
		if delta < -5*time.Second || delta > 5*time.Second {
			return fmt.Errorf("catalog duration mismatch")
		}
	}
	if p.stops.Load() != stops || p.state().id != t.id {
		return nil
	}
	valid := func() bool {
		latest := store.current.Load()
		return latest != nil && (*latest)[t.id] == rec && p.stops.Load() == stops
	}
	if !valid() {
		return nil
	}
	return p.takeOver(ctx, t, valid, func(session context.Context) error {
		log.Printf("Full Music: track %s: native paused; starting verified audio (%d PCM bytes)", t.id, expected)
		limited, cancel := context.WithTimeout(session, duration+12*time.Second)
		defer cancel()
		start := time.Now()
		n, err := decodeRecording(limited, f, true, useMPG)
		if err != nil {
			return err
		}
		if n != expected || time.Since(start)+2*time.Second < duration {
			return fmt.Errorf("incomplete playback")
		}
		log.Printf("Full Music: track %s: replacement finished (%d PCM bytes)", t.id, n)
		return nil
	})
}

func (p fullPlayer) takeOver(ctx context.Context, t musicTrack, valid func() bool, play func(context.Context) error) error {
	selected := func() bool { return valid() && p.state().id == t.id }
	if err := p.command(ctx, "пауза", selected); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	stable := 0
	for stable < 2 {
		s := p.state()
		switch {
		case s.quiet():
			stable++
		case s.id == t.id || s.state == "unknown":
			stable = 0
		default:
			return nil
		}
		if stable >= 2 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("native pause not confirmed")
		}
		if !waitFor(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
	epoch := p.stops.Load()
	quiet := func() bool { return ctx.Err() == nil && p.stops.Load() == epoch && p.state().quiet() }
	if !quiet() {
		return nil
	}
	session, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	p.art.replacement.Store(&t)
	go func() { result <- play(session) }()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	defer cancel()
	defer p.art.replacement.Store(nil)
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-result
			return ctx.Err()
		case <-tick.C:
			if !quiet() {
				cancel()
				<-result
				return nil
			}
		case err := <-result:
			p.art.replacement.Store(nil)
			if !quiet() {
				return nil
			}
			if err != nil {
				if resumeErr := p.command(ctx, "продолжи", quiet); resumeErr != nil {
					return fmt.Errorf("output failed; native resume: %w", resumeErr)
				}
				return fmt.Errorf("output failed; requested native resume")
			}
			return p.command(ctx, "дальше", quiet)
		}
	}
}
