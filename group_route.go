package main

import (
	"bytes"
	"context"
	"log"
	"regexp"
	"time"
)

// A separately rendered solo song has already paused Alice's audio queue.
// On 'play everywhere' firmware can select MASTER and the rooms without
// sending a second audio_play. Admit that route only for an active handoff
// and only after every configured peer is explicitly listed by the firmware.
var roomRouteLine = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[multiroom\] \[info\] \[(multiroom_(?:preprocessor|capability))\.cpp:\d+\]\s+(.+)$`)
var roomMember = regexp.MustCompile(`^add multiroom device \S+, host=([0-9.]+),`)

func (g *musicGroup) confirmedRoute(path string, at time.Time, now time.Time) string {
	if now.Before(at) || now.Sub(at) > 5*time.Second {
		return ""
	}
	token := ""
	master, self := false, false
	found := make(map[string]bool)
	extra := false
	visit := func(line []byte) {
		if !bytes.Contains(line, []byte("] [multiroom] [info]")) {
			return
		}
		m := roomRouteLine.FindSubmatch(line)
		if m == nil {
			return
		}
		ts, e := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), now.Location())
		if e != nil || ts.Before(at.Add(-time.Second)) || ts.After(now) {
			return
		}
		msg := m[3]
		const announce = "Generate new multiroom token for directive start_multiroom: "
		switch {
		case string(m[2]) == "multiroom_preprocessor" && bytes.HasPrefix(msg, []byte(announce)):
			data := bytes.TrimSpace(msg[len(announce):])
			token = ""
			master, self, extra = false, false, false
			clear(found)
			if len(data) > 0 && len(data) <= 512 {
				token = sessionFingerprint(string(data))
			}
		case string(m[2]) != "multiroom_capability" || ts.Before(at):
			return
		case bytes.HasPrefix(msg, []byte("Mode change to ")):
			master = bytes.HasPrefix(msg, []byte("Mode change to MASTER,"))
			if !master {
				token = ""
			}
		case master && bytes.HasPrefix(msg, []byte("Net clock ip address changed ")):
			self = bytes.HasSuffix(msg, []byte(" to "+g.Self))
		case master:
			if m := roomMember.FindSubmatch(msg); m != nil {
				ip := string(m[1])
				if g.peer(ip) {
					found[ip] = true
				} else {
					extra = true
				}
			}
		}
	}
	var old, current logCursor
	old.read(path+".1", visit)
	if !current.read(path, visit) || !master || !self || extra || len(found) != len(g.Members)-1 {
		return ""
	}
	return token
}

// Quasar may put the last session token on a local audio_play even though
// its master has stopped. Retry only when the SDK explicitly suppressed
// that broadcast. A fresh route or another audio selection invalidates it.
func suppressedNext(path, group string, intent int64, now time.Time) bool {
	const reuse = "Use last multiroom token for directive audio_play: "
	const suppressed = "MultiroomBroadcast processing temporarily suppressed"
	var tokenAt, playAt time.Time
	matched, rerouted := false, false
	visit := func(line []byte) {
		var m [][]byte
		switch {
		case bytes.Contains(line, []byte("] [multiroom] [info]")):
			m = roomRouteLine.FindSubmatch(line)
		case bytes.Contains(line, []byte("] routeDirective (")):
			m = nativeRouteLine.FindSubmatch(line)
		}
		if m == nil {
			return
		}
		ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), now.Location())
		if err != nil || ts.UnixNano() < intent || ts.After(now) {
			return
		}
		switch string(m[2]) {
		case "multiroom_preprocessor":
			if bytes.HasPrefix(m[3], []byte("Generate new multiroom token")) {
				rerouted = true
			}
			if raw, ok := bytes.CutPrefix(m[3], []byte(reuse)); ok {
				tokenAt, playAt, matched = time.Time{}, time.Time{}, false
				if raw = bytes.TrimSpace(raw); len(raw) > 0 && len(raw) <= 512 && sessionFingerprint(string(raw)) == group {
					tokenAt = ts
				}
			}
		case "audio_play":
			matched = false
			if string(m[3]) == "AudioPlayerCapability" && !ts.Before(tokenAt) && ts.Sub(tokenAt) <= time.Second {
				playAt = ts
			} else {
				playAt = time.Time{}
			}
			tokenAt = time.Time{}
		case "multiroom_capability":
			if bytes.HasPrefix(m[3], []byte("Mode change to ")) {
				rerouted = true
			}
			if string(m[3]) == suppressed && !ts.Before(playAt) && ts.Sub(playAt) <= 500*time.Millisecond {
				matched = true
			}
		case "start_multiroom", "audio_stop", "playback_pause", "player_pause", "clear_queue":
			rerouted = true
		}
	}
	var old, current logCursor
	old.read(path+".1", visit)
	return current.read(path, visit) && matched && !rerouted
}

// Alice has already advanced the queue. Do not send another next or seek the
// new song. Restore only a new local track or a confirmed suppressed broadcast;
// recheck the request and track again when the native command is ready.
func (p fullPlayer) restoreNextRoute(ctx context.Context, path string, previous musicTrack, started time.Time) {
	const nextFrame = "personal_assistant.scenarios.player.next_track"
	intent := classifiedPlayerIntent(path, started, time.Now(), nextFrame)
	if intent == 0 || p.art.stopAt.Load() >= intent {
		return
	}
	deadline := time.Now().Add(4 * time.Second)
	waitingForSelection := false
	for ctx.Err() == nil && time.Now().Before(deadline) {
		track := p.state()
		if track.state == "airplay" || track.state == "other" || p.art.stopAt.Load() >= intent {
			return
		}
		// The previous grouped directive can still be visible as the old
		// output closes. Never override a different session or a follower.
		if track.group != "" && (track.id == "" || track.group != previous.group) {
			log.Printf("Full Music: next group route: native group selected (new session=%t, has track=%t)", track.group != previous.group, track.id != "")
			return
		}
		if track.group != "" && track.id == previous.id && !waitingForSelection {
			log.Print("Full Music: next group route: waiting for previous selection to clear")
			waitingForSelection = true
		}
		if track.id != "" && track.id != previous.id {
			if track.group != "" {
				// The suppression notice can trail audio_play by a few ticks.
				if !waitFor(ctx, 150*time.Millisecond) {
					return
				}
				if !suppressedNext(path, track.group, intent, time.Now()) {
					log.Print("Full Music: next group route: retained native session")
					return
				}
				log.Print("Full Music: next group route: previous session broadcast suppressed")
			}
			allowed := func() bool {
				current := p.state()
				if ctx.Err() != nil || current.state != "active" || current.id != track.id || current.group != track.group || p.art.stopAt.Load() >= intent {
					return false
				}
				now := time.Now()
				return classifiedPlayerIntent(path, started, now, nextFrame) == intent && (track.group == "" || suppressedNext(path, track.group, intent, now))
			}
			if !allowed() {
				log.Print("Full Music: next group route: request or selection changed")
				return
			}
			if err := p.command(ctx, "играй везде", allowed); err != nil {
				log.Printf("Full Music: next group route: %v", err)
				return
			}
			log.Printf("Full Music: requested group route for next track %s", track.id)
			// Give the stock player time to publish the new route before the catalogue
			// watcher considers a solo handoff of the same recording.
			until := time.Now().Add(4 * time.Second)
			for time.Now().Before(until) && waitFor(ctx, 120*time.Millisecond) {
				s := p.state()
				if s.id != track.id || s.group != track.group || p.art.stopAt.Load() >= intent {
					break
				}
			}
			return
		}
		if !waitFor(ctx, 100*time.Millisecond) {
			return
		}
	}
	if ctx.Err() == nil {
		log.Print("Full Music: next group route: no new selection before timeout")
	}
}
