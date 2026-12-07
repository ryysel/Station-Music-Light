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

func classifiedContinue(path string, stopped, selected time.Time) int64 {
	return classifiedPlayerIntent(path, stopped, selected, "personal_assistant.scenarios.player.continue")
}

func classifiedPlayerIntent(path string, stopped, selected time.Time, intent string) int64 {
	var request, frame time.Time
	var matches bool
	visit := func(line []byte) {
		var m [][]byte
		classification := bytes.Contains(line, []byte("] Parsed frames=["))
		if classification {
			m = classifiedFrame.FindSubmatch(line)
		} else if bytes.Contains(line, []byte("] routeDirective (")) {
			m = nativeRouteLine.FindSubmatch(line)
		}
		if m == nil {
			return
		}
		ts, e := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), selected.Location())
		if e != nil || !ts.After(stopped) || ts.After(selected) || selected.Sub(ts) > 12*time.Second {
			return
		}
		if classification {
			if !ts.Before(frame) {
				frame = ts
				matches = slices.Contains(strings.Split(string(m[2]), ", "), intent)
			}
			return
		}
		if ((string(m[2]) == "alice_request.TEXT_INPUT" && string(m[3]) == "AliceCapability") || string(m[2]) == "listen.VOICE_INPUT") && ts.After(request) {
			request = ts
		}
	}
	var rotated, active logCursor
	rotated.read(path+".1", visit)
	if !active.read(path, visit) || !matches || request.IsZero() || frame.Before(request) || frame.Sub(request) > 5*time.Second {
		return 0
	}
	return frame.UnixNano()
}

func (b groupBookmark) resumeIntent(t musicTrack, art *nativeArtwork, selected time.Time) int64 {
	speech := art.resumeAt.Load()
	if b.id != t.id || b.promotion || t.offsetMS != 0 || (!b.transferred && !b.solo) || speech > b.at.UnixNano() {
		return speech
	}
	return classifiedContinue(groupLog, b.at, selected)
}
