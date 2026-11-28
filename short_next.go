package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"regexp"
	"syscall"
	"time"
)

// While a replacement plays, Quasar can log a short "next" without issuing
// a player request or publishing a command to Luna. Only match the SDK's own
// spotter event, never arbitrary transcripts or song metadata.
var shortNextLine = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[sdk\] \[info\] \[command_spotter_capability\.cpp:\d+\] Command phrase spotted: дальше$`)
var nativeRequestLine = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[sdk\] \[info\] \[directive_sequencer\.cpp:\d+\] routeDirective \([^)]*\)(alice_request\.TEXT_INPUT|listen\.VOICE_INPUT|audio_play(\.[^ ]+)?) via `)

type logCursor struct {
	info   os.FileInfo
	offset int64
}

// Read only newly completed lines; when the file rolls over or shrinks, scan
// a bounded tail. Event timestamps exclude history from previous songs.
func (c *logCursor) read(path string, visit func([]byte)) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if c.info == nil || !os.SameFile(c.info, info) || info.Size() < c.offset {
		c.offset = 0
	}
	c.info = info
	if c.offset == info.Size() {
		return true
	}
	const maxRead = 64 << 10
	start := max(c.offset, info.Size()-maxRead)
	b, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return false
	}
	end := bytes.LastIndexByte(b, '\n') + 1
	clipped := start > c.offset
	c.offset = start + int64(end)
	b = b[:end]
	if clipped {
		_, b, _ = bytes.Cut(b, []byte{'\n'})
	}
	for len(b) > 0 {
		var line []byte
		line, b, _ = bytes.Cut(b, []byte{'\n'})
		visit(line)
	}
	return true
}

const shortNextSettle = 5 * time.Second

type shortNextLog struct {
	active, rotated logCursor
	hit, handled    time.Time
}

func (s *shortNextLog) ready(path string, now time.Time) bool {
	visit := func(line []byte) {
		var match [][]byte
		var latest *time.Time
		switch {
		case bytes.HasSuffix(line, []byte("Command phrase spotted: дальше")):
			match = shortNextLine.FindSubmatch(line)
			latest = &s.hit
		case bytes.Contains(line, []byte("] routeDirective ")):
			match = nativeRequestLine.FindSubmatch(line)
			latest = &s.handled
		}
		if match == nil {
			return
		}
		ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(match[1]), now.Location())
		if err == nil && !ts.After(now.Add(200*time.Millisecond)) && ts.After(*latest) {
			*latest = ts
		}
	}
	s.rotated.read(path+".1", visit)
	readable := s.active.read(path, visit)
	age := now.Sub(s.hit)
	return readable && s.hit.After(s.handled) && age >= 600*time.Millisecond && age < 4*time.Second
}

func (p fullPlayer) forwardShortNext(watch, service context.Context, since time.Time, quiet func() bool) time.Time {
	const path = "/data/quasar/daemons_logs/maind.log"
	events := shortNextLog{handled: since}
	var lastSubmission time.Time
	for waitFor(watch, 200*time.Millisecond) {
		if !events.ready(path, time.Now()) || !quiet() {
			continue
		}
		hit := events.hit
		submitted := false
		// The interactive client takes time to start. Recheck the native
		// request log and selection immediately before it writes the command.
		// Once submitted, let q finish normally even if the new track starts.
		allowed := func() bool {
			submitted = watch.Err() == nil && events.ready(path, time.Now()) && quiet()
			return submitted
		}
		err := p.command(service, "дальше", allowed)
		if submitted {
			if err != nil {
				log.Printf("Full Music: short next submission: %v", err)
			} else {
				log.Print("Full Music: forwarded short next")
			}
			// Allow another explicit attempt if the queue never moves. Old or
			// repeated detections must not issue another advance in the meantime.
			lastSubmission = time.Now()
			events.handled = lastSubmission.Add(shortNextSettle)
			continue
		}
		if hit.After(events.handled) {
			events.handled = hit
		}
	}
	return lastSubmission
}
