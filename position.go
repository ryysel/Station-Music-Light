package main

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strconv"
	"time"
)

// Read only the tail and only consume the timestamp, numeric track ID and
// playhead of a pause issued during this handoff. Never log the vendor log.
var pauseLine = regexp.MustCompile(`\[(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3})\][^\n]*?\[audio stream=([0-9]+) [^\]\n]*\] pause \(position ([0-9]+) updated ([0-9.]+)s ago\)`)

func pausePosition(b []byte, id string, since, until time.Time) (time.Duration, bool) {
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if !bytes.Contains(line, []byte("] pause (position ")) {
			continue
		}
		m := pauseLine.FindSubmatch(line)
		if m == nil || string(m[2]) != id {
			continue
		}
		stamp, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), until.Location())
		if err != nil || stamp.Before(since.Truncate(time.Millisecond)) || stamp.After(until) {
			continue
		}
		ms, e := strconv.ParseInt(string(m[3]), 10, 64)
		age, a := strconv.ParseFloat(string(m[4]), 64)
		if e == nil && a == nil && ms >= 0 && ms <= 20*60*1000 && age <= 3 {
			return time.Duration(ms)*time.Millisecond + time.Duration(age*float64(time.Second)), true
		}
	}
	return 0, false
}
func handoffPosition(id string, observed, requested time.Time) (time.Duration, string) {
	now := time.Now()
	for _, path := range []string{"/data/quasar/daemons_logs/mediad.log", "/data/quasar/daemons_logs/mediad.log.1"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		stat, err := f.Stat()
		if err == nil && stat.Mode().IsRegular() {
			tail, _ := io.ReadAll(io.NewSectionReader(f, max(0, stat.Size()-64*1024), 64*1024))
			pos, ok := pausePosition(tail, id, requested, now)
			f.Close()
			if ok {
				return pos, "player"
			}
		} else {
			f.Close()
		}
	}
	return max(0, requested.Sub(observed)), "estimated"
}
