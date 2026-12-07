package main

import (
	"bytes"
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

// Track the most recent user request and its classifier result across rotation.
// A new title or an unclassified request supersedes the last play command.
type playerInputLog struct {
	rotated, active logCursor
	request, frame  time.Time
	intents         []string
}

func (l *playerInputLog) has(intent string) bool { return slices.Contains(l.intents, intent) }
func (l *playerInputLog) read(path string, now time.Time) bool {
	visit := func(line []byte) {
		isFrame := bytes.Contains(line, []byte("] Parsed frames=["))
		var m [][]byte
		if isFrame {
			m = classifiedFrame.FindSubmatch(line)
		} else if bytes.Contains(line, []byte("] routeDirective (")) {
			m = nativeRouteLine.FindSubmatch(line)
		}
		if m == nil {
			return
		}
		ts, e := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), now.Location())
		if e != nil || ts.Before(l.request) || ts.After(now) {
			return
		}
		if isFrame {
			if !l.request.IsZero() && !ts.Before(l.frame) && ts.Sub(l.request) <= 5*time.Second {
				l.frame = ts
				l.intents = strings.Split(string(m[2]), ", ")
			}
			return
		}
		route, handler := string(m[2]), string(m[3])
		switch {
		case route == "alice_request.TEXT_INPUT" && handler == "AliceCapability", route == "listen.VOICE_INPUT":
			if ts.After(l.request) {
				l.request = ts
				l.frame = time.Time{}
				l.intents = nil
			}

		}
	}
	l.rotated.read(path+".1", visit)
	return l.active.read(path, visit)
}
func classifiedContinue(path string, stopped, selected time.Time) int64 {
	return classifiedPlayerIntent(path, stopped, selected, continueFrame)
}
func classifiedPlayerIntent(path string, stopped, selected time.Time, intent string) int64 {
	var l playerInputLog
	if l.read(path, selected) && l.request.After(stopped) && selected.Sub(l.request) <= 12*time.Second && l.has(intent) {
		return l.frame.UnixNano()
	}
	return 0
}

func (b groupBookmark) resumeIntent(t musicTrack, art *nativeArtwork, selected time.Time) int64 {
	speech := art.resumeAt.Load()
	if b.id != t.id || b.promotion || t.offsetMS != 0 || (!b.transferred && !b.solo) || speech > b.at.UnixNano() {
		return speech
	}
	return classifiedContinue(groupLog, b.at, selected)
}
