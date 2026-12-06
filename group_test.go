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
	if e := os.WriteFile(filepath.Join(dir, "aplay"), []byte("#!/bin/sh\ncat >\"$CAPTURE/output.$$\"\n"), 0755); e != nil {
		t.Fatal(e)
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
	d := &pcmDecoder{pipe: rd, pcm: rd, cmd: cmd, mpg: true}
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
	g := musicGroup{Self: members[0], Members: members, tls: cfg, carryID: track.id, carryAt: time.Now(), carryOffset: time.Second}
	errs := make(chan error, 3)
	for _, ip := range members[1:] {
		go func(ip string) {
			f := musicGroup{Self: ip, Members: members, tls: cfg}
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
					e = f.receive(ctx, fp, ft, c, 0, paused.Load)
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
	if e = g.lead(ctx, p, track, d, time.Now(), 4*time.Second, func() bool { return true }); e != nil {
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
