package main

import (
	"context"
	"strconv"
	"time"
)

const groupResumeWindow = 5 * time.Minute

type resumeRequest struct {
	at               time.Time
	play, everywhere bool
	spotter          bool // local commands need not open an Alice request
}

func (l *playerInputLog) latest(path string, art *nativeArtwork, now time.Time) resumeRequest {
	// A native group route describes what the firmware decided to play. Only
	// an explicit user phrase may override the five-minute/local-choice rule.
	available := l.read(path, now)
	req := resumeRequest{at: l.request, play: available && l.has(continueFrame)}
	if speech := art.lastSpeech.Load(); speech != nil && !speech.at.Before(l.request) {
		req = *speech
		// Recognizer final and classifier frame can describe one utterance.
		if !speech.spotter && !l.request.IsZero() && speech.at.Sub(l.request) < 8*time.Second {
			req.at = l.request
		}
	}
	return req
}

type groupReturn struct {
	saved           stoppedRecording
	track, selected musicTrack
	local           bool // firmware kept a group on a plain, local resume
	current         func() bool
}
type groupResumePolicy struct {
	input                playerInputLog
	previous             musicTrack
	source               musicTrack // last actual follower stream, for rooms which didn't issue stop
	localChoice, handled time.Time
}

func (r *groupResumePolicy) applies(mark groupBookmark, req resumeRequest) bool {
	if !req.play || mark.session == "" || !req.at.After(mark.at) {
		return false
	}
	return req.everywhere || (!r.localChoice.After(mark.at) && req.at.Sub(mark.at) <= groupResumeWindow)
}

// Decide before expiring the local bookmark or looking up the selected ID:
// the automatic native selection can be an unrelated, uncatalogued song.
func (r *groupResumePolicy) choose(ctx context.Context, g *musicGroup, t musicTrack, req resumeRequest, now time.Time, newSelection bool) *groupReturn {
	age := now.Sub(req.at)
	if !req.play || age < 0 || age > 12*time.Second || !req.at.After(r.handled) {
		if newSelection && t.id != "" {
			r.localChoice = now
		}
		return nil
	}
	if t.state == "airplay" || t.followerID != "" {
		return nil
	}
	if t.id == "" && (!t.quiet() || age < 3*time.Second) {
		return nil
	}
	saved := g.stopped.Load()
	if saved == nil && r.source.followerID != "" && g.store != nil {
		if index := g.store.current.Load(); index != nil {
			if rec, ok := (*index)[r.source.followerID]; ok {
				rev := recordingRevision(rec)
				if mark, ok := g.fetchPosition(ctx, r.source, r.source.followerID, rev); ok {
					saved = &stoppedRecording{mark, rev}
					g.stopped.Store(saved)
				}
			}
		}
	}
	if saved == nil {
		r.handled = req.at
		return nil
	}
	if !r.applies(saved.mark, req) {
		if !req.everywhere && t.id != "" && t.group != "" && req.at.After(saved.mark.at) {
			r.handled = req.at
			return &groupReturn{selected: t, local: true}
		}
		if newSelection {
			r.localChoice = now
		}
		return nil
	}
	r.handled = req.at
	route := t.group
	if route == "" {
		route = sessionFingerprint(saved.mark.session + ":" + g.Self + ":" + strconv.FormatInt(req.at.UnixNano(), 10))
	}
	track := musicTrack{state: "active", group: route, id: saved.mark.id}
	if t.id == track.id {
		track.cover = t.cover
	} else if r.source.followerID == track.id {
		track.cover = r.source.cover
	}
	return &groupReturn{saved: *saved, selected: t, track: track}
}

// Called with g.use held. Keep the saved group independent of local solo
// bookmarks, including when a new title is outside the replacement catalog.
func (g *musicGroup) handleResume(ctx context.Context, p fullPlayer, t musicTrack, path string, now time.Time) (bool, error) {
	r := &g.resumePolicy
	if g.stopped.Load() == nil && r.source.followerID == "" {
		return false, nil
	}
	if t.state == "airplay" && r.previous.state != "airplay" {
		r.localChoice = now
	}
	req := r.input.latest(path, p.art, now)
	fresh := t.id != "" && (t.id != r.previous.id || t.group != r.previous.group)
	r.previous = t
	// Some firmware leaves the former follower snapshot in place after stop.
	// Treat it as idle only for our own last session and a verified idle output.
	if req.play && req.at.After(r.handled) && t.followerID != "" && (t == g.previousStale || t == r.source) && groupQuiet() {
		var activity followerPlayback
		if !activity.playing(path, t.followerID, now) {
			stale, read := t, p.state
			p.state = func() musicTrack {
				cur := read()
				if cur == stale {
					return musicTrack{state: "empty"}
				}
				return cur
			}
			t = p.state()
		}
	}
	plan := r.choose(ctx, g, t, req, now, fresh)
	if plan == nil {
		if fresh {
			g.previousFollower = musicTrack{}
			if g.bookmark.session != "" {
				g.bookmark = groupBookmark{}
				g.forgetRecording()
			}
		}
		return false, nil
	}
	plan.current = func() bool {
		latest := r.input.latest(path, p.art, time.Now())
		return latest.play && latest.at.Equal(req.at) && p.art.stopAt.Load() < req.at.UnixNano()
	}
	if plan.local {
		allowed := func() bool {
			cur := p.state()
			return cur.id == t.id && cur.group == t.group && plan.current()
		}
		return true, p.command(ctx, "играй только здесь", allowed)
	}
	// playPaused can restore stock playback after an output failure with its
	// own "continue". Do not feed that request back into this same bookmark.
	send := p.command
	p.command = func(ctx context.Context, word string, allowed func() bool) error {
		err := send(ctx, word, allowed)
		if word == "продолжи" && err == nil {
			r.handled = time.Now()
		}
		return err
	}
	err := p.replaceSelection(ctx, g.client, g.store, t, g, plan)
	// The stock answer may arrive during a download started on an empty queue.
	// Rebind once to that active selection if this very request is still current.
	if current := g.stopped.Load(); t.quiet() && current != nil && current.mark == plan.saved.mark && p.state().id != "" && plan.current() {
		r.handled = time.Time{}
	}
	return true, err
}
