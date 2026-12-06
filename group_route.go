package main

import (
	"bytes"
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
