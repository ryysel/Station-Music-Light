package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func testGroupTLS(t *testing.T) *tls.Config {
	t.Helper()
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, DNSNames: []string{"full-music.local"}}
	der, e := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if e != nil {
		t.Fatal(e)
	}
	crt, e := x509.ParseCertificate(der)
	if e != nil {
		t.Fatal(e)
	}
	pool := x509.NewCertPool()
	pool.AddCert(crt)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, RootCAs: pool, ClientCAs: pool, ServerName: "full-music.local", ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
}
func TestGroupPromotionPCM(t *testing.T) {
	cfg := testGroupTLS(t)
	dir := t.TempDir()
	t.Setenv("CAPTURE", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if e := os.WriteFile(filepath.Join(dir, "aplay"), []byte("#!/bin/sh\necho ready\nread -r deadline || exit 1\ncat >\"$CAPTURE/output.$$\"\ntouch \"$CAPTURE/peer-eof\"\n"), 0755); e != nil {
		t.Fatal(e)
	}
	leaderOut := filepath.Join(dir, "leader")
	const drain = `#!/bin/sh
echo ready
read -r deadline || exit 1
cat >"$CAPTURE/output.$$"
for i in 1 2 3 4 5 6 7 8 9 10; do
 test ! -f "$CAPTURE/peer-eof" || exit 0
 sleep 0.05
done
exit 1
`
	if err := os.WriteFile(leaderOut, []byte(drain), 0755); err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, bytesPerSecond*4)
	for i := range pcm {
		pcm[i] = byte(i % 251)
	}
	input := filepath.Join(dir, "recording")
	if e := os.WriteFile(input, pcm, 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	rd, wr, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.CommandContext(ctx, "cat", input)
	cmd.Stdout = wr
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	wr.Close()
	d := &pcmDecoder{pipe: rd, pcm: rd, cmd: cmd}
	defer d.close()
	members := []string{"127.0.0.21", "127.0.0.22", "127.0.0.23", "127.0.0.24"}
	track := musicTrack{id: "25319594", state: "active", group: "fixture", offsetMS: 10}
	var paused atomic.Bool
	var commands []string
	p := fullPlayer{func() musicTrack {
		if paused.Load() {
			return musicTrack{state: "empty"}
		}
		return track
	}, func(_ context.Context, s string, allow func() bool) error {
		if !allow() {
			t.Error("invalid command")
		}
		commands = append(commands, s)
		paused.Store(true)
		return nil
	}, new(nativeArtwork), new(atomic.Uint64)}
	g := musicGroup{output: leaderOut, Self: members[0], Members: members, tls: cfg, bookmark: groupBookmark{id: track.id, at: time.Now(), offset: time.Second, promotion: true}}
	errs := make(chan error, 3)
	for _, ip := range members[1:] {
		go func(ip string) {
			f := musicGroup{output: filepath.Join(dir, "aplay"), Self: ip, Members: members, tls: cfg}
			dial := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}}
			ft := musicTrack{followerID: track.id, group: track.group, leader: g.Self, state: "active"}
			fp := fullPlayer{func() musicTrack {
				if paused.Load() {
					return musicTrack{state: "empty"}
				}
				return ft
			}, nil, new(nativeArtwork), new(atomic.Uint64)}
			for {
				raw, e := dial.DialContext(ctx, "tcp4", net.JoinHostPort(g.Self, groupPort))
				if e == nil {
					c := raw.(*tls.Conn)
					e = f.receive(ctx, fp, ft, c, 0, paused.Load, musicTrack{})
					c.Close()
					errs <- e
					return
				}
				if !waitFor(ctx, 20*time.Millisecond) {
					errs <- ctx.Err()
					return
				}
			}
		}(ip)
	}
	if e = g.lead(ctx, p, track, d, nil, time.Now(), 4*time.Second, func() bool { return true }); e != nil {
		t.Fatal(e)
	}
	for range members[1:] {
		if e = <-errs; e != nil {
			t.Fatal(e)
		}
	}
	if !slices.Equal(commands, []string{"пауза", "дальше"}) {
		t.Fatalf("commands: %v", commands)
	}
	files, _ := filepath.Glob(dir + "/output.*")
	if len(files) != 4 {
		t.Fatalf("%d outputs", len(files))
	}
	var first []byte
	for _, name := range files {
		data, e := os.ReadFile(name)
		if e != nil || len(data) == 0 || len(data) > int(3*bytesPerSecond) || !bytes.HasSuffix(pcm, data) {
			t.Fatal("wrong source or promotion offset")
		}
		if first != nil && !bytes.Equal(first, data) {
			t.Fatal("different group frames")
		}
		first = data
	}
}

func TestGroupStopAndContinueKeepsReplacementPosition(t *testing.T) {
	now := time.Now()
	stopped := now.Add(-84 * time.Second)
	selected := musicTrack{id: "25319594", group: "new-session", offsetMS: 9085}
	b := groupBookmark{id: selected.id, at: stopped, offset: 82500 * time.Millisecond, native: 9731 * time.Millisecond}
	for _, resume := range []int64{0, now.Add(-2 * time.Second).UnixNano()} {
		got, why, ok := b.position(selected, resume, now)
		if !ok || why != "stopped replacement" || got != b.offset {
			t.Fatal(got, why, ok)
		}
	}
	selected.offsetMS = 0
	if _, _, ok := b.position(selected, 0, now); ok {
		t.Fatal("fresh request resumed old track")
	}
	selected.id = "other"
	if _, _, ok := b.position(selected, now.UnixNano(), now); ok {
		t.Fatal("resumed a different track")
	}
	b.promotion = true
	selected.id = b.id
	b.at = now.Add(-8 * time.Second)
	if got, _, ok := b.position(selected, 0, now); !ok || got != b.offset {
		t.Fatal("advanced during handoff", got, ok)
	}
}
func TestFreshTitleDoesNotSeekByDecoderStartupTime(t *testing.T) {
	now := time.Now()
	mark := groupBookmark{id: "42", at: now.Add(-time.Minute), offset: 3801 * time.Millisecond, transferred: true, session: "previous"}
	for _, group := range []string{"", "new-group"} {
		track := musicTrack{id: mark.id, group: group}
		for _, tc := range []struct {
			source string
			resume int64
			want   time.Duration
		}{
			{"estimated", 0, 0},
			{"player", 0, 5539 * time.Millisecond},
			{"estimated", now.UnixNano(), mark.offset},
		} {
			got, why := mark.handoff(track, tc.resume, now, 5539*time.Millisecond, tc.source)
			if got != tc.want {
				t.Fatalf("group=%q source=%s: %v (%s), want %v", group, tc.source, got, why, tc.want)
			}
		}
	}
}

func TestDeviceSubsecondPauseAge(t *testing.T) {
	now := time.Date(2026, 12, 6, 11, 6, 32, 0, time.UTC)
	line := []byte("[1915:11293] [2026-12-06 11:06:31.493] [media] [info] [g.cpp:368] [audio stream=25319594 mark=fixture] pause (position 9085 updated 646ms ago)")
	pos, ok := pausePosition(line, "25319594", now.Add(-time.Second), now)
	if !ok || pos != 9731*time.Millisecond {
		t.Fatal(pos, ok)
	}
}

func TestReserveFollowersRejectsUnrelatedSelection(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.41", "127.0.0.42"}
	leader := musicGroup{Self: members[0], Members: members, tls: cfg}
	follower := musicGroup{Self: members[1], Members: members, tls: cfg}
	track := musicTrack{id: "25319594", group: sessionFingerprint("fixture")}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var state atomic.Pointer[musicTrack]
	state.Store(&musicTrack{state: "active", id: "other"})
	p := fullPlayer{func() musicTrack { return *state.Load() }, nil, new(nativeArtwork), new(atomic.Uint64)}
	done := make(chan struct{})
	go func() { defer close(done); follower.listen(ctx, p) }()
	defer func() { cancel(); <-done }()
	for {
		c, err := net.DialTimeout("tcp4", net.JoinHostPort(members[1], offerPort), 40*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if !waitFor(ctx, 5*time.Millisecond) {
			t.Fatal(err)
		}
	}
	if peers := leader.offer(ctx, track); len(peers) != 0 {
		for _, c := range peers {
			c.Close()
		}
		t.Fatal("claimed another selection")
	}
	state.Store(&musicTrack{state: "active", leader: members[0], followerID: track.id, group: track.group})
	peers := leader.offer(ctx, track)
	if len(peers) != 1 {
		t.Fatal("matching group not ready")
	}
	for _, c := range peers {
		c.Close()
	}
}

func TestReadyMarkerAcrossReads(t *testing.T) {
	q := quasarReady{ready: make(chan struct{})}
	for _, s := range []string{"connecting... Connec", "ted to Di", "rectiveSequencer", "Connected to DirectiveSequencer"} {
		q.Write([]byte(s))
	}
	select {
	case <-q.ready:
	default:
		t.Fatal("lost CLI readiness notification")
	}
}

func TestDelayedStockPauseDoesNotStartFollowerEarly(t *testing.T) {
	cfg := testGroupTLS(t)
	a, b := net.Pipe()
	server, client := tls.Server(a, cfg), tls.Client(b, cfg)
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	track := musicTrack{state: "active", group: "fixture", followerID: "42", leader: "127.0.0.1"}
	p := fullPlayer{func() musicTrack { return track }, nil, new(nativeArtwork), new(atomic.Uint64)}
	sink := filepath.Join(t.TempDir(), "wait-for-start")
	if err := os.WriteFile(sink, []byte("#!/bin/sh\necho ready\nread -r deadline || exit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	const delay = 4500 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		g := musicGroup{output: sink}
		done <- g.receive(ctx, p, track, client, 0, func() bool { return time.Since(start) >= delay }, musicTrack{})
	}()
	server.SetDeadline(time.Now().Add(8 * time.Second))
	if _, e := recvGroup(server, "join"); e != nil {
		t.Fatal(e)
	}
	if e := sendGroup(server, groupMessage{Op: "prepare"}); e != nil {
		t.Fatal(e)
	}
	if _, e := server.Write(make([]byte, groupPrefix)); e != nil {
		t.Fatal(e)
	}
	if _, e := recvGroup(server, "ready"); e != nil {
		t.Fatal(e)
	}
	if time.Since(start) < delay {
		t.Fatal("claimed hardware before stock PAUSE")
	}
	a.Close()
	if e := <-done; e == nil {
		t.Fatal("played without synchronized start")
	}
}

func TestStoppedBookmarkOutlivesUnlinkedFile(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "recording")
	if e != nil {
		t.Fatal(e)
	}
	stopped := time.Now().Add(-30 * time.Minute)
	b := groupBookmark{id: "42", at: stopped, offset: 82 * time.Second, native: 9 * time.Second}
	g := musicGroup{bookmark: b, cached: f}
	g.expireRecording(musicTrack{state: "empty"}, time.Now())
	if g.cached != nil || g.bookmark.id != "42" {
		t.Fatal("cache and playhead have different lifetimes")
	}
	if _, e = f.Stat(); e == nil {
		t.Fatal("file still open")
	}
	t42 := musicTrack{id: "42", group: "new", offsetMS: 9085}
	if got, _, ok := g.bookmark.position(t42, 0, time.Now()); !ok || got != 82*time.Second {
		t.Fatal(got, ok)
	}
	g.expireRecording(musicTrack{id: "43"}, time.Now())
	if g.bookmark.id != "" {
		t.Fatal("kept bookmark across track change")
	}
}

func TestUnavailableMemberKeepsNativeQueue(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.51", "127.0.0.52", "127.0.0.53"}
	g := musicGroup{Self: members[0], Members: members, tls: cfg}
	track := musicTrack{id: "25319594", state: "active", group: sessionFingerprint("partial")}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	var command atomic.Bool
	p := fullPlayer{func() musicTrack { return track }, func(context.Context, string, func() bool) error { command.Store(true); return nil }, new(nativeArtwork), new(atomic.Uint64)}
	done := make(chan error, 1)
	go func() {
		done <- g.lead(ctx, p, track, nil, nil, time.Now(), 2*time.Minute, func() bool { return true })
	}()
	dial := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(members[1])}}}
	for {
		c, err := dial.DialContext(ctx, "tcp4", net.JoinHostPort(g.Self, groupPort))
		if err == nil {
			defer c.Close()
			if err := sendGroup(c, groupMessage{Op: "join", Track: track.id, Session: track.group}); err != nil {
				t.Fatal(err)
			}
			break
		}
		if !waitFor(ctx, 5*time.Millisecond) {
			t.Fatal(err)
		}
	}
	if err := <-done; err == nil || command.Load() {
		t.Fatal("incomplete group interfered with native playback")
	}
}

func TestPreviousLeaderSharesOnlyStoppedSessionAndRecording(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.61", "127.0.0.62"}
	now := time.Now()
	rec := recording{"fixture", 200000}
	session := sessionFingerprint("original")
	leader := musicGroup{Self: members[0], Members: members, tls: cfg, cachedRecording: rec, bookmark: groupBookmark{id: "25319594", session: session, at: now.Add(-4 * time.Second), offset: 52574 * time.Millisecond, native: 10 * time.Second}}
	leader.stopped.Store(&stoppedRecording{mark: leader.bookmark, revision: recordingRevision(rec)})
	// Reserving an output must not make the previous leader's position vanish.
	leader.use.Lock()
	defer leader.use.Unlock()
	mini := musicGroup{Self: members[1], Members: members, tls: cfg, previousFollower: musicTrack{followerID: "25319594", leader: members[0], group: session}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); leader.listen(ctx, fullPlayer{}) }()
	defer func() { cancel(); <-done }()
	t2 := musicTrack{id: "25319594", group: sessionFingerprint("resumed")}
	var mark groupBookmark
	for {
		var ok bool
		mark, ok = mini.previousPosition(ctx, t2, rec)
		if ok {
			break
		}
		if !waitFor(ctx, 5*time.Millisecond) {
			t.Fatal("former follower did not obtain stopped position")
		}
	}
	for _, g := range []string{t2.group, ""} {
		t2.group = g
		if p, _, ok := mark.position(t2, now.UnixNano(), time.Now()); !ok || p != 52574*time.Millisecond {
			t.Fatal(p, ok)
		}
		if _, _, ok := mark.position(t2, 0, time.Now()); ok {
			t.Fatal("fresh title resumed")
		}
	}
	t2.offsetMS = 79927
	if pos, _, ok := mark.position(t2, 0, time.Now()); !ok || pos != 52574*time.Millisecond {
		t.Fatal("used the new leader's unrelated native offset", pos, ok)
	}
	if _, ok := mini.previousPosition(ctx, t2, recording{"revised", 200000}); ok {
		t.Fatal("accepted revised recording")
	}
	mini.previousFollower.group = sessionFingerprint("other")
	if _, ok := mini.previousPosition(ctx, t2, rec); ok {
		t.Fatal("accepted another session")
	}
}

func TestLocalBookmarkRequiresResumeForZeroOffset(t *testing.T) {
	now := time.Now()
	b := groupBookmark{id: "42", solo: true, at: now.Add(-time.Second), offset: 18 * time.Second, native: 2 * time.Second}
	track := musicTrack{id: "42"}
	if _, _, ok := b.position(track, 0, now); ok {
		t.Fatal("fresh title received local bookmark")
	}
	if pos, _, ok := b.position(track, now.UnixNano(), now); !ok || pos != b.offset {
		t.Fatal(pos, ok)
	}
}
