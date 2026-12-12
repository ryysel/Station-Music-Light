package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// TEXT_INPUT need not publish a final speech transcript. Use only a positive
// local classification for the request that produced this audio selection.
// A title request, even for the same recording, supersedes earlier intent.
var classifiedFrame = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[info\] \[fast_command_classifier\.cpp:\d+\] Parsed frames=\[([^\]]*)\]$`)

const continueFrame = "personal_assistant.scenarios.player.continue"

// The SDK puts the same request ID on TEXT_INPUT and its returned semantic
// directive. A delayed answer to an older request must not claim a new song.
var inputDirective = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[sdk\] \[info\] \[directive_sequencer\.cpp:\d+\] routeDirective \([^)]*\)(alice_request\.TEXT_INPUT|listen\.VOICE_INPUT|multiroom_semantic_frame) via ([A-Za-z0-9_]+)(?:[, ]|$)`)
var inputRequestID = regexp.MustCompile(`, vins=([0-9a-fA-F-]{36})(?:[, ]|$)`)

const redirectMessage = "Multiroom semantic frame: "

type playerInputLog struct {
	rotated, active          logCursor
	request, frame, redirect time.Time
	intents                  []string
	textID, scopedTrack      string
	voice                    bool
	previous                 resumeRequest // one prior request for confirmed voice volume changes
}

func (l *playerInputLog) has(intent string) bool { return slices.Contains(l.intents, intent) }
func (l *playerInputLog) read(path string, now time.Time) bool {
	visit := func(line []byte) bool {
		var m [][]byte
		switch {
		case bytes.Contains(line, []byte("] Parsed frames=[")):
			m = classifiedFrame.FindSubmatch(line)
		case bytes.Contains(line, []byte("] routeDirective (")):
			m = inputDirective.FindSubmatch(line)
		case !l.redirect.IsZero() && bytes.Contains(line, []byte("] "+redirectMessage)):
			m = roomRouteLine.FindSubmatch(line)
		}
		if m == nil {
			return true
		}
		ts, e := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), now.Location())
		// f.Stat can include a command written after this poll began. Retry
		// that line next poll, without letting a bad future timestamp block input.
		if e == nil && ts.After(now) && ts.Sub(now) <= 200*time.Millisecond {
			return false
		}
		if e != nil || ts.Before(l.request) || ts.After(now) {
			return true
		}
		if len(m) == 3 {
			if !l.request.IsZero() && !ts.Before(l.frame) && ts.Sub(l.request) <= 5*time.Second {
				l.frame = ts
				l.intents = nil
				if len(m[2]) != 0 {
					l.intents = strings.Split(string(m[2]), ", ")
				}
			}
			return true
		}
		switch string(m[2]) {
		case "multiroom_capability":
			if data, ok := bytes.CutPrefix(m[3], []byte(redirectMessage)); ok && !ts.Before(l.redirect) && ts.Sub(l.redirect) <= time.Second {
				l.scopedTrack = redirectedTrack(data)
				l.redirect = time.Time{}
			}
		case "multiroom_semantic_frame":
			l.redirect = time.Time{}
			id := inputRequestID.FindSubmatch(line)
			if id != nil && l.textID == string(id[1]) && string(m[3]) == "MultiroomCapability" && ts.Sub(l.request) <= 8*time.Second {
				l.scopedTrack = ""
				l.redirect = ts
			}
		default:
			text := string(m[2]) == "alice_request.TEXT_INPUT"
			if (text && string(m[3]) != "AliceCapability") || !ts.After(l.request) {
				return true
			}
			l.previous = resumeRequest{at: l.request, play: l.has(continueFrame)}
			l.voice = !text
			l.request = ts
			l.frame = time.Time{}
			l.intents = nil
			l.textID = ""
			l.scopedTrack = ""
			l.redirect = time.Time{}
			if text {
				if id := inputRequestID.FindSubmatch(line); id != nil {
					l.textID = string(id[1])
				}
			}
		}
		return true
	}
	l.rotated.readWhile(path+".1", visit)
	return l.active.readWhile(path, visit)
}

// On a native text request the firmware may publish the meaning rather than
// the words: resume this Track at its playhead, explicitly in all rooms. Do
// not retain the rest of the payload (it can contain account/device data).
func redirectedTrack(data []byte) string {
	var msg struct {
		Name    string
		Type    string
		Payload struct {
			Analytics struct{ Purpose string }
			Frame     struct {
				Play struct {
					Location struct {
						Room string `json:"user_iot_room_value"`
					}
					Object struct {
						Kind string `json:"enum_value"`
					} `json:"object_type"`
					ID struct {
						Value string `json:"string_value"`
					} `json:"object_id"`
					Offset struct {
						Seconds *float64 `json:"double_value"`
					} `json:"offset_sec"`
				} `json:"music_play_semantic_frame"`
			} `json:"typed_semantic_frame"`
		}
	}
	if json.Unmarshal(data, &msg) != nil || msg.Name != "@@mm_semantic_frame" || msg.Type != "server_action" || msg.Payload.Analytics.Purpose != "multiroom_redirect" {
		return ""
	}
	f := msg.Payload.Frame.Play
	if f.Location.Room != "everywhere" || f.Object.Kind != "Track" || !numericID.MatchString(f.ID.Value) || f.Offset.Seconds == nil || *f.Offset.Seconds < 0 {
		return ""
	}
	return f.ID.Value
}

func classifiedPlayerIntent(path string, stopped, selected time.Time, intent string) int64 {
	var l playerInputLog
	if l.read(path, selected) && l.request.After(stopped) && selected.Sub(l.request) <= 12*time.Second && l.has(intent) {
		return l.frame.UnixNano()
	}
	return 0
}

// Distinguish an explicit new selection from missing evidence: only the
// latter may fall back to a matching non-zero firmware pause position.
const freshSelection int64 = -1

// Resolve at handoff, not before download/pause. A later selection or
// non-play transcript vetoes even a previously classified continue.
func (b groupBookmark) resumeIntent(t musicTrack, art *nativeArtwork, selected time.Time) int64 {
	if b.id == "" || b.id != t.id || b.promotion {
		return 0
	}
	var input playerInputLog
	req := input.latest(groupLog, art, time.Now())
	if !req.at.After(b.at) || selected.Sub(req.at) > 12*time.Second {
		return 0
	}
	at := req.at.UnixNano()
	if !req.play || req.at.After(selected) || art.stopAt.Load() >= at {
		return freshSelection
	}
	used := art.claimedResume.Load()
	if at <= used || !art.claimedResume.CompareAndSwap(used, at) {
		return freshSelection
	}
	return at
}
