package main

import "time"

// A frozen position in the replacement, independent of Quasar's paused queue.
// A fresh request for the same title must not be mistaken for "continue".
type groupBookmark struct {
	id             string
	at             time.Time
	offset, native time.Duration
	promotion      bool
	session        string // native group in which this position was frozen
}

func pcmDuration(n int64) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(bytesPerSecond)
}

func (b groupBookmark) position(t musicTrack, resumeAt int64, now time.Time) (time.Duration, string, bool) {
	age := now.Sub(b.at)
	if b.id == "" || t.id != b.id || (t.group == "" && (b.promotion || b.session == "")) || age < 0 {
		return 0, "", false
	}
	if b.promotion {
		return b.offset, "solo replacement", age < 45*time.Second
	}
	resume := time.Unix(0, resumeAt)
	explicit := resume.After(b.at) && !resume.After(now) && now.Sub(resume) < 45*time.Second
	nearNative := t.offsetMS > 0 && (time.Duration(t.offsetMS)*time.Millisecond-b.native).Abs() < 1500*time.Millisecond
	if explicit || nearNative {
		return b.offset, "stopped replacement", true
	}
	return 0, "", false
}

func (g *musicGroup) forgetRecording() {
	if g.cached != nil {
		g.cached.Close()
		g.cached = nil
	}
}
func (g *musicGroup) expireRecording(t musicTrack, now time.Time) {
	b := g.bookmark
	if b.id == "" || (b.promotion && now.Sub(b.at) > 45*time.Second) || (t.id != "" && t.id != b.id) || (t.followerID != "" && (t.followerID != b.id || t.group != b.session)) {
		g.forgetRecording()
		g.bookmark = groupBookmark{}
		return
	}
	// Release tmpfs space; the small stopped playhead remains until another
	// selection, catalog revision or service restart invalidates it.
	if now.Sub(b.at) > 15*time.Minute {
		g.forgetRecording()
	}
}
