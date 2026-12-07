package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const offerPort = "18763"

func abortGroup(c *tls.Conn) {
	// A user stop is not EOF. Discard buffered network audio; a clean TLS
	// half-close remains the end-of-recording signal.
	if raw, ok := c.NetConn().(*net.TCPConn); ok {
		raw.SetLinger(0)
		raw.Close()
		return
	}
	c.Close()
}

// A returning recording already exists on the leader. Reserve authenticated
// peers immediately instead of waiting for three stock players to become
// audible and discover the new selection independently.
func (g *musicGroup) offer(ctx context.Context, t musicTrack) []*tls.Conn {
	return g.offerFor(ctx, t, t.id)
}
func (g *musicGroup) offerFor(ctx context.Context, t musicTrack, queueID string) []*tls.Conn {
	ctx, cancel := context.WithTimeout(ctx, 850*time.Millisecond)
	defer cancel()
	results := make(chan *tls.Conn, len(g.Members)-1)
	for _, host := range g.Members {
		if host == g.Self {
			continue
		}
		go func(host string) {
			dial := tls.Dialer{Config: g.tls, NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(g.Self)}}}
			raw, err := dial.DialContext(ctx, "tcp4", net.JoinHostPort(host, offerPort))
			if err != nil {
				results <- nil
				return
			}
			c := raw.(*tls.Conn)
			limit, _ := ctx.Deadline()
			c.SetDeadline(limit)
			if err = sendGroup(c, groupMessage{Op: "offer", Session: t.group, Track: t.id, Cover: t.cover, QueueTrack: queueID}); err == nil {
				var join groupMessage
				join, err = recvGroup(c, "join")
				if err == nil && join.Session == t.group && join.Track == t.id {
					results <- c
					return
				}
			}
			c.Close()
			results <- nil
		}(host)
	}
	var peers []*tls.Conn
	for range len(g.Members) - 1 {
		if c := <-results; c != nil {
			peers = append(peers, c)
		}
	}
	if len(peers) == len(g.Members)-1 {
		return peers
	}
	for _, c := range peers {
		c.Close()
	}
	return nil
}

func (g *musicGroup) listen(ctx context.Context, p fullPlayer) {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(g.Self), Port: 18763})
	if err != nil {
		return
	}
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, len(g.Members))
	for {
		raw, err := l.AcceptTCP()
		if err != nil {
			return
		}
		host := raw.RemoteAddr().(*net.TCPAddr).IP.String()
		if !g.peer(host) {
			raw.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			raw.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer func() { wg.Done(); <-slots }()
			c := tls.Server(raw, g.tls)
			defer c.Close()
			undo := context.AfterFunc(ctx, func() { abortGroup(c) })
			defer undo()
			c.SetDeadline(time.Now().Add(time.Second))
			m, err := recvGroup(c, "")
			if err != nil || !numericID.MatchString(m.Track) || len(m.Session) != 64 {
				return
			}
			if _, err = hex.DecodeString(m.Session); err != nil {
				return
			}
			// The old leader can already be reserving an output as a follower.
			// Its immutable stopped position must still be readable then.
			if m.Op == "position" {
				saved := g.stopped.Load()
				if saved != nil && saved.mark.id == m.Track && saved.mark.session == m.Session && saved.revision == m.Revision {
					b := saved.mark
					_ = sendGroup(c, groupMessage{Op: "position", Track: b.id, Session: b.session, Time: b.at.UnixNano(), OffsetMS: b.offset.Milliseconds(), NativeMS: b.native.Milliseconds()})
				} else {
					_ = sendGroup(c, groupMessage{Op: "no-position"})
				}
				return
			}
			if !g.use.TryLock() {
				return
			}
			defer g.use.Unlock()
			if m.Op != "offer" {
				return
			}
			cur := p.state()
			same := cur.group == m.Session && cur.followerID == m.Track && cur.leader == host
			var stale musicTrack
			if !same && cur.group == m.Session && cur.leader == host && cur.followerID != "" && cur.followerID == m.QueueTrack {
				// Firmware selected another song on this same authenticated group.
				// Wait for that stream to pause before starting the saved recording.
				stale = cur
			} else if !same {
				// Quasar often keeps PLAYING in the snapshot after group stop.
				// Only admit that stale stream when its hardware is idle and
				// the recent follower log no longer reports it playing.
				var activity followerPlayback
				if !groupQuiet() {
					return
				}
				if !cur.quiet() {
					if cur.followerID == "" || activity.playing(groupLog, cur.followerID, time.Now()) {
						return
					}
					stale = cur
				}
			}
			cover := cur.cover
			if m.Cover != "" && coverAddress(strings.TrimSuffix(m.Cover, "100x100")+"%%") == m.Cover {
				cover = m.Cover
			}
			t := musicTrack{followerID: m.Track, group: m.Session, leader: host, cover: cover, state: "active"}
			if err := g.receive(ctx, p, t, c, p.interrupts.Load(), groupQuiet, stale); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
				log.Printf("Full Music: reserved follower %s: %v", m.Track, err)
			}
		}()
	}
}

// A follower that becomes the next leader asks the previous leader for its
// frozen playhead. The old native session and recording revision must match;
// a new request for the same title still has to pass bookmark.position.
func recordingRevision(r recording) string {
	return sessionFingerprint(fmt.Sprintf("%s:%d", r.url, r.durationMS))
}
func (g *musicGroup) previousPosition(ctx context.Context, t musicTrack, rec recording) (groupBookmark, bool) {
	if g.previousFollower.followerID != t.id || !g.peer(g.previousFollower.leader) {
		return groupBookmark{}, false
	}
	// The local output may be quiet before the leader finishes cancelling
	// its renderer and freezes the group's final position.
	budget, cancel := context.WithTimeout(ctx, 2400*time.Millisecond)
	defer cancel()
	revision := recordingRevision(rec)
	for {
		if b, ok := g.fetchPosition(budget, g.previousFollower, t.id, revision); ok {
			return b, true
		}
		if !waitFor(budget, 140*time.Millisecond) {
			return groupBookmark{}, false
		}
	}
}
func (g *musicGroup) fetchPosition(ctx context.Context, prev musicTrack, id, revision string) (groupBookmark, bool) {
	if prev.followerID != id || !g.peer(prev.leader) || prev.group == "" {
		return groupBookmark{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	dial := tls.Dialer{Config: g.tls, NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(g.Self)}}}
	raw, err := dial.DialContext(ctx, "tcp4", net.JoinHostPort(prev.leader, offerPort))
	if err != nil {
		return groupBookmark{}, false
	}
	defer raw.Close()
	deadline, _ := ctx.Deadline()
	raw.SetDeadline(deadline)
	if sendGroup(raw, groupMessage{Op: "position", Track: id, Session: prev.group, Revision: revision}) != nil {
		return groupBookmark{}, false
	}
	m, err := recvGroup(raw, "position")
	if err != nil || m.Track != id || m.Session != prev.group || m.Time <= 0 || m.OffsetMS <= 0 || m.OffsetMS >= 20*60*1000 || m.NativeMS < 0 || m.NativeMS >= 20*60*1000 {
		return groupBookmark{}, false
	}
	return groupBookmark{id: id, transferred: true, session: prev.group, at: time.Unix(0, m.Time), offset: time.Duration(m.OffsetMS) * time.Millisecond, native: time.Duration(m.NativeMS) * time.Millisecond}, true
}
