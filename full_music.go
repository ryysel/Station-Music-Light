package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

type fullPlayer struct {
	state      func() musicTrack
	command    func(context.Context, string, func() bool) error
	art        *nativeArtwork
	interrupts *atomic.Uint64
}

func runFullMusic(ctx context.Context, art *nativeArtwork, interrupts *atomic.Uint64) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var store indexStore
	done := make(chan struct{})
	go func() { defer close(done); store.refresh(ctx, client) }()
	defer func() { <-done }()
	p := fullPlayer{replacementTrack, quasarText, art, interrupts}
	group := loadGroup()
	selected := p.state()
	last, lastGroup := selected.id, selected.group
	var follower followerPlayback
	var nextJoin time.Time
	for waitFor(ctx, 250*time.Millisecond) {
		t := p.state()
		if t.state == "unknown" {
			continue
		}
		if group != nil && t.followerID != "" && t.group != "" && group.peer(t.leader) && !time.Now().Before(nextJoin) {
			// Only the leader selects/decodes the replacement. A follower can join
			// before its catalogue has loaded or before the first log heartbeat.
			live := follower.playing(groupLog, t.followerID, time.Now())
			if !live {
				if info, err := os.Stat("/tmp/directiveSequencerState.proto"); err == nil {
					age := time.Since(info.ModTime())
					live = age >= 0 && age < 35*time.Second && !groupQuiet()
				}
			}
			if live {
				group.follow(ctx, p, t)
			}
			nextJoin = time.Now().Add(time.Second)
		}
		if t.id == "" {
			last = ""
			continue
		}
		if t.id == last && t.group == lastGroup {
			continue
		}
		last, lastGroup = t.id, t.group
		index := store.current.Load()
		if index == nil {
			continue
		}
		if _, ok := (*index)[t.id]; !ok {
			continue
		}
		if err := p.replace(ctx, client, &store, t, group); err != nil && ctx.Err() == nil {
			log.Printf("Full Music: track %s: %v", t.id, err)
		}
	}
}
func (p fullPlayer) replace(ctx context.Context, c *http.Client, store *indexStore, t musicTrack, group *musicGroup) error {
	// Preparation never interrupts the original. If the owner skipped or paused
	// during a download or decode, leave the new playback alone.
	observed := time.Now()
	generation := p.interrupts.Load()
	index, err := store.update(ctx, c)
	if err != nil {
		return nil
	}
	rec, ok := (*index)[t.id]
	if !ok || p.state().id != t.id {
		return nil
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	watch, stopWatch := context.WithCancel(lifetime)
	defer stopWatch()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for waitFor(watch, 250*time.Millisecond) {
			current := p.state()
			if p.interrupts.Load() != generation || (current.state != "unknown" && (current.id != t.id || current.group != t.group)) {
				cancel()
				return
			}
		}
	}()
	f, err := downloadRecording(lifetime, c, rec)
	if err != nil {
		if lifetime.Err() != nil {
			return nil
		}
		return fmt.Errorf("audio unavailable")
	}
	defer f.Close()
	limit := time.AfterFunc(3*time.Minute, cancel)
	defer limit.Stop()
	duration, err := recordingDuration(f)
	slow := errors.Is(err, errUnsupported)
	if err != nil && !slow {
		return err
	}
	d, err := openRecording(lifetime, f)
	if err != nil {
		return fmt.Errorf("cannot decode replacement: %w", err)
	}
	defer d.close()
	if slow {
		duration, err = d.duration()
		if err != nil {
			return err
		}
		d, err = openRecording(lifetime, f)
		if err != nil {
			return err
		}
		defer d.close()
	}
	if duration < time.Second || duration > 20*time.Minute {
		return fmt.Errorf("unsupported recording length")
	}
	if rec.durationMS > 0 {
		delta := duration - time.Duration(rec.durationMS)*time.Millisecond
		if delta < -5*time.Second || delta > 5*time.Second {
			return fmt.Errorf("catalog duration mismatch")
		}
	}
	stopWatch()
	<-watchDone
	limit.Stop()
	if lifetime.Err() != nil {
		return nil
	}
	if latest := p.state(); latest.id == t.id && latest.cover != "" {
		t.cover = latest.cover
	}
	valid := func() bool {
		latest := store.current.Load()
		return latest != nil && (*latest)[t.id] == rec && p.interrupts.Load() == generation
	}
	if !valid() || p.state().id != t.id {
		return nil
	}
	requested := time.Now()
	beforePause := func() bool { requested = time.Now(); return valid() && p.state().group == t.group }
	if t.group != "" {
		if group == nil {
			return nil
		}
		return group.lead(ctx, p, t, d, observed, duration, beforePause)
	}
	return p.takeOver(ctx, t, beforePause, func(session context.Context) error {
		offset, source := handoffPosition(t.id, observed, requested)
		if offset >= duration {
			return fmt.Errorf("native position exceeds recording duration")
		}
		log.Printf("Full Music: track %s: handoff after %d ms, offset %d ms (%s), cover=%t", t.id, time.Since(observed).Milliseconds(), offset.Milliseconds(), source, t.cover != "")
		limited, end := context.WithTimeout(session, duration-offset+20*time.Second)
		defer end()
		stopDecode := context.AfterFunc(limited, cancel)
		defer stopDecode()
		started := time.Now()
		n, err := d.play(limited, offset, duration)
		if group != nil && limited.Err() != nil {
			next := p.state()
			if next.id == t.id && next.group != "" {
				group.carryID = t.id
				group.carryAt = started
				group.carryOffset = offset
			}
		}
		if err == nil {
			log.Printf("Full Music: track %s: replacement finished (%d output bytes)", t.id, n)
		}
		return err
	})
}

func (p fullPlayer) takeOver(ctx context.Context, t musicTrack, valid func() bool, play func(context.Context) error) error {
	generation := p.interrupts.Load()
	selected := func() bool { return valid() && p.state().id == t.id }
	if err := p.command(ctx, "пауза", selected); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	stable := 0
	for stable < 2 {
		if p.interrupts.Load() != generation {
			return nil
		}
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
	quiet := func() bool { return ctx.Err() == nil && p.interrupts.Load() == generation && p.state().quiet() }
	if !quiet() {
		return nil
	}
	session, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	p.art.replacement.Store(&t)
	go func() { result <- play(session) }()
	watch, stopWatch := context.WithCancel(session)
	watchDone := make(chan struct{})
	var lastShortNext time.Time
	started := time.Now()
	go func() {
		defer close(watchDone)
		lastShortNext = p.watchTransport(watch, ctx, started, quiet)
	}()
	defer func() {
		stopWatch()
		<-watchDone
	}()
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
			stopWatch()
			<-watchDone
			if !quiet() || time.Since(lastShortNext) < shortNextSettle {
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
