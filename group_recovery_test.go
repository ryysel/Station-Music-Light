package main

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"
)

func TestBusyListenerRecoversPositionService(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.91", "127.0.0.92"}
	session := sessionFingerprint("previous")
	leader := musicGroup{Self: members[0], Members: members, tls: cfg}
	rec := recording{sampleURL, 180000}
	leader.stopped.Store(&stoppedRecording{mark: groupBookmark{id: "42", session: session, offset: 16 * time.Second, at: time.Now().Add(-time.Minute)}, revision: recordingRevision(rec)})
	peer := musicGroup{Self: members[1], Members: members, tls: cfg, previousFollower: musicTrack{leader: leader.Self, group: session, followerID: "42"}}
	busy, err := net.Listen("tcp4", net.JoinHostPort(leader.Self, offerPort))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); leader.listen(ctx, fullPlayer{}) }()
	defer func() { cancel(); <-done }()
	select {
	case <-done:
		t.Fatal("gave up on temporary bind error")
	case <-time.After(100 * time.Millisecond):
		busy.Close()
	}
	mark, ok := peer.previousPosition(ctx, musicTrack{id: "42"}, rec)
	if !ok || mark.offset != 16*time.Second {
		t.Fatal("position service did not recover", mark)
	}
}

func TestRemoteBookmarkAge(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.71", "127.0.0.72"}
	peer := musicGroup{Self: members[1], Members: members, tls: cfg}
	source := musicTrack{leader: members[0], group: sessionFingerprint("old"), followerID: "42"}
	server, err := tls.Listen("tcp4", net.JoinHostPort(source.leader, offerPort), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, tc := range []struct {
		age, skew     time.Duration
		group, legacy bool
	}{
		{299800 * time.Millisecond, -350 * time.Millisecond, true, false},
		{300200 * time.Millisecond, 470 * time.Millisecond, false, false},
		{299800 * time.Millisecond, 0, true, true},
	} {
		// Skew applies to both readings of the same remote clock. Moving
		// just the stop timestamp would change the actual pause duration.
		now := time.Now()
		done := make(chan error, 1)
		go func() {
			conn, e := server.Accept()
			if e != nil {
				done <- e
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			req, e := recvGroup(conn, "position")
			if e != nil {
				done <- e
				return
			}
			req.Time = now.Add(-tc.age + tc.skew).UnixNano()
			if !tc.legacy {
				req.SampleNS = time.Now().Add(tc.skew).UnixNano()
			}
			req.OffsetMS = 16000
			done <- sendGroup(conn, req)
		}()
		mark, ok := peer.fetchPosition(context.Background(), source, "42", "rev")
		if !ok {
			t.Fatal("position unavailable")
		}
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		if peer.resumePolicy.applies(mark, resumeRequest{at: now, play: true}) != tc.group {
			t.Errorf("age=%s skew=%s computed=%s", tc.age, tc.skew, now.Sub(mark.at))
		}
	}
}

func TestOfferedCoverMatchesRecording(t *testing.T) {
	old := musicTrack{followerID: "11", cover: "old"}
	m := groupMessage{Track: "42", Cover: "invalid"}
	if got := offerCover(old, m); got != "" {
		t.Fatal("inherited unrelated cover", got)
	}
	old.followerID = m.Track
	if got := offerCover(old, m); got != old.cover {
		t.Fatal("lost matching cover")
	}
	m.Cover = "https://avatars.yandex.net/get-music-content/123/current/100x100"
	if got := offerCover(old, m); got != m.Cover {
		t.Fatal("ignored leader cover")
	}
}
