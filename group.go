package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const groupLog = "/data/quasar/daemons_logs/maind.log"
const groupPort = "18762"
const clockSamples = 5
const groupPrefix = 96000 // half a second of stereo S16LE at 48 kHz

type musicGroup struct {
	Self        string   `json:"self"`
	Members     []string `json:"members"`
	tls         *tls.Config
	carryID     string
	carryAt     time.Time
	carryOffset time.Duration
}

func loadGroup() *musicGroup {
	dir := os.Getenv("LUNA_PLUGIN_STATE")
	if dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "group.json"))
	if os.IsNotExist(err) {
		return nil
	}
	var g musicGroup
	if err != nil || len(b) > 4096 || json.Unmarshal(b, &g) != nil || len(g.Members) < 2 || len(g.Members) > 12 || !slices.Contains(g.Members, g.Self) {
		log.Print("Full Music: invalid group configuration")
		return nil
	}
	seen := map[string]bool{}
	for _, s := range g.Members {
		ip, e := netip.ParseAddr(s)
		if e != nil || !ip.Is4() || !ip.IsPrivate() || seen[s] {
			log.Print("Full Music: invalid group address")
			return nil
		}
		seen[s] = true
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "group.crt"), filepath.Join(dir, "group.key"))
	if err != nil {
		log.Print("Full Music: group certificate unavailable")
		return nil
	}
	pem, err := os.ReadFile(filepath.Join(dir, "group.crt"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		return nil
	}
	g.tls = &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, ServerName: "full-music.local", MinVersion: tls.VersionTLS13}
	log.Printf("Full Music: group configured (%d stations)", len(g.Members))
	return &g
}
func (g *musicGroup) peer(host string) bool {
	return host != g.Self && slices.Contains(g.Members, host)
}

type groupMessage struct {
	Op, Track, Session string
	Time, Bytes        int64
}

// Length prefix separates small control records from lossless PCM on the same connection.
func sendGroup(w io.Writer, m groupMessage) error {
	b, e := json.Marshal(m)
	if e != nil {
		return e
	}
	buf := make([]byte, 4, len(b)+4)
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	_, e = w.Write(append(buf, b...))
	return e
}
func recvGroup(r io.Reader, op string) (groupMessage, error) {
	var m groupMessage
	var h [4]byte
	if _, e := io.ReadFull(r, h[:]); e != nil {
		return m, e
	}
	n := binary.BigEndian.Uint32(h[:])
	if n == 0 || n > 2048 {
		return m, errors.New("invalid group record")
	}
	b := make([]byte, n)
	_, e := io.ReadFull(r, b)
	if e != nil {
		return m, e
	}
	if json.Unmarshal(b, &m) != nil || m.Op != op {
		return m, fmt.Errorf("expected group %s", op)
	}
	return m, nil
}

func (g *musicGroup) gather(ctx context.Context, p fullPlayer, t musicTrack) (peers []*tls.Conn, err error) {
	addr := &net.TCPAddr{IP: net.ParseIP(g.Self), Port: 18762}
	l, e := net.ListenTCP("tcp4", addr)
	if e != nil {
		return nil, e
	}
	defer l.Close()
	undo := context.AfterFunc(ctx, func() { l.Close() })
	defer undo()
	defer func() {
		if err != nil {
			for _, c := range peers {
				c.Close()
			}
		}
	}()
	seen := map[string]bool{}
	end := time.Now().Add(35 * time.Second)
	for len(peers) < len(g.Members)-1 {
		current := p.state()
		if current.id != t.id || current.group != t.group {
			return peers, errors.New("group selection changed")
		}
		if time.Now().After(end) {
			return peers, fmt.Errorf("only %d/%d group followers ready", len(peers), len(g.Members)-1)
		}
		l.SetDeadline(time.Now().Add(350 * time.Millisecond))
		raw, e := l.AcceptTCP()
		if e != nil {
			if n, ok := e.(net.Error); ok && n.Timeout() {
				continue
			}
			return peers, e
		}
		host := raw.RemoteAddr().(*net.TCPAddr).IP.String()
		if !g.peer(host) || seen[host] {
			raw.Close()
			continue
		}
		raw.SetWriteBuffer(65536)
		c := tls.Server(raw, g.tls)
		c.SetDeadline(time.Now().Add(2 * time.Second))
		m, e := recvGroup(c, "join")
		if e != nil || m.Track != t.id || m.Session != t.group {
			c.Close()
			continue
		}
		seen[host] = true
		peers = append(peers, c)
	}
	return peers, nil
}

func (g *musicGroup) lead(ctx context.Context, p fullPlayer, t musicTrack, d *pcmDecoder, observed time.Time, duration time.Duration, valid func() bool) error {
	peers, err := g.gather(ctx, p, t)
	if err != nil {
		return err
	}
	defer func() {
		for _, c := range peers {
			c.Close()
		}
	}()
	gen := p.interrupts.Load()
	requested := time.Now()
	ok := func() bool {
		current := p.state()
		return valid() && current.id == t.id && current.group == t.group && p.interrupts.Load() == gen
	}
	before := func() bool { requested = time.Now(); return ok() }
	if !ok() {
		return nil
	}
	return p.takeOver(ctx, t, before, func(session context.Context) error {
		killDecode := context.AfterFunc(session, func() { _ = d.cmd.Process.Kill() })
		defer killDecode()
		undo := context.AfterFunc(session, func() {
			for _, c := range peers {
				c.Close()
			}
		})
		defer undo()
		pos, source := handoffPosition(t.id, observed, requested)
		if source == "estimated" {
			pos += time.Duration(t.offsetMS) * time.Millisecond
		}
		if g.carryID == t.id && observed.Sub(g.carryAt) < duration {
			pos = g.carryOffset + requested.Sub(g.carryAt)
			source = "solo replacement"
		}
		g.carryID = ""
		if pos < 0 || pos+time.Second >= duration {
			return errors.New("group playhead outside recording")
		}
		if _, err := io.CopyN(io.Discard, d.pcm, pos.Milliseconds()*bytesPerSecond/1000); err != nil {
			return err
		}
		prefix := make([]byte, groupPrefix)
		if _, err := io.ReadFull(d.pcm, prefix); err != nil {
			return err
		}
		for _, c := range peers {
			c.SetDeadline(time.Now().Add(6 * time.Second))
			if err := sendGroup(c, groupMessage{Op: "prepare"}); err != nil {
				return err
			}
			if _, err := c.Write(prefix); err != nil {
				return err
			}
		}
		// Each follower measures its offset to the leader immediately before start.
		for _, c := range peers {
			if _, err := recvGroup(c, "ready"); err != nil {
				return err
			}
			if err := sendGroup(c, groupMessage{Op: "ping"}); err != nil {
				return err
			}
			for range clockSamples {
				if _, err := recvGroup(c, "clock"); err != nil {
					return err
				}
				if err := sendGroup(c, groupMessage{Op: "time", Time: time.Now().UnixNano()}); err != nil {
					return err
				}
			}
			if _, err := recvGroup(c, "armed"); err != nil {
				return err
			}
		}
		start := time.Now().Add(800 * time.Millisecond)
		deadline := start.Add(duration - pos + 15*time.Second)
		outputs := make([]io.Writer, 0, len(peers))
		type result struct {
			n   int64
			err error
		}
		results := make(chan result, len(peers))
		play, stop := context.WithDeadline(session, deadline)
		defer stop()
		for _, c := range peers {
			c.SetDeadline(deadline)
			if err := sendGroup(c, groupMessage{Op: "start", Time: start.UnixNano()}); err != nil {
				return err
			}
			outputs = append(outputs, groupWriter{c})
			go func(c *tls.Conn) {
				m, e := recvGroup(c, "end")
				if e != nil || m.Bytes <= 0 {
					if m.Op == "user-stop" {
						p.interrupts.Add(1)
					}
					stop()
					if e == nil {
						e = errors.New("group member stopped")
					}
				}
				results <- result{m.Bytes, e}
			}(c)
		}
		log.Printf("Full Music: group track %s: %d stations, offset %d ms (%s)", t.id, len(peers)+1, pos.Milliseconds(), source)
		n, err := playGroupPCM(play, start, prefix, io.TeeReader(d.pcm, io.MultiWriter(outputs...)))
		if err != nil {
			return err
		}
		if err = d.eof(); err != nil {
			return err
		}
		for _, c := range peers {
			if err = c.CloseWrite(); err != nil {
				return err
			}
		}
		for range peers {
			select {
			case r := <-results:
				if r.err != nil {
					return r.err
				}
				if r.n != n {
					return errors.New("group byte count differs")
				}
			case <-play.Done():
				return play.Err()
			}
		}
		if delta := time.Duration(n)*time.Second/time.Duration(bytesPerSecond) - (duration - pos); delta.Abs() > 250*time.Millisecond {
			return errors.New("incomplete group recording")
		}
		log.Printf("Full Music: group track %s finished (%d bytes/member)", t.id, n)
		return nil
	})
}

type groupWriter struct{ c *tls.Conn }

func (w groupWriter) Write(b []byte) (int, error) {
	w.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return w.c.Write(b)
}
