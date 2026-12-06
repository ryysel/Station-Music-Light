package main

import (
	"bytes"
	"context"
	"time"
)

// Some firmware reports STOPPED for natural EOS too. Only an End notification
// for our unique stream, near the end of this playback, may advance Alice.
func musicEnded(ctx context.Context, path, id string, since time.Time) bool {
	needle := []byte("[audio stream=" + id + " mark=")
	var active, rotated logCursor
	seen := false
	visit := func(line []byte) {
		if !bytes.HasSuffix(line, []byte("] Notification: End")) || !bytes.Contains(line, needle) {
			return
		}
		i := bytes.Index(line, []byte("] ["))
		if i < 0 || len(line) < i+3+23 {
			return
		}
		ts, e := time.ParseInLocation("2006-01-02 15:04:05.000", string(line[i+3:i+26]), since.Location())
		if e == nil && !ts.Before(since.Truncate(time.Millisecond)) && !ts.After(time.Now().Add(200*time.Millisecond)) {
			seen = true
		}
	}
	end := time.Now().Add(650 * time.Millisecond)
	for ctx.Err() == nil {
		rotated.read(path+".1", visit)
		active.read(path, visit)
		if seen {
			return true
		}
		if time.Now().After(end) || !waitFor(ctx, 40*time.Millisecond) {
			return false
		}
	}
	return false
}
