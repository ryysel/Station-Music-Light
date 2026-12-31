package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func testFrames() []byte {
	// MPEG-1, 320 kbit/s, 48 kHz: 960 bytes and 24 ms per frame.
	frame := make([]byte, 960)
	copy(frame, []byte{0xff, 0xfb, 0xe4, 0})
	return bytes.Repeat(frame, 1200)
}

func TestBufferSelection(t *testing.T) {
	native := musicTrack{state: "active", id: "42"}
	track := musicTrack{state: "active", id: "43"}
	g := new(musicGroup)
	plan := recoveryPlan{source: native}
	if !canBuffer(track, g, nil, &plan) {
		t.Fatal("missing fresh alternate")
	}
	if canBuffer(native, g, nil, &plan) || canBuffer(track, g, nil, nil) ||
		canBuffer(track, g, new(groupReturn), &plan) || canBuffer(track, nil, nil, &plan) ||
		canBuffer(track, &musicGroup{Members: []string{"a", "b"}}, nil, &plan) {
		t.Fatal("wrong playback route")
	}
	for _, other := range []recoveryPlan{
		{source: musicTrack{state: "radio"}},
		{source: musicTrack{state: "active", group: "group"}},
		{source: musicTrack{state: "active", offsetMS: 1}},
		{source: native, resume: groupBookmark{solo: true}},
		{},
	} {
		if canBuffer(track, g, nil, &other) {
			t.Fatalf("claimed %+v", other)
		}
	}
}

func TestBufferHeader(t *testing.T) {
	data := testFrames()
	size := int64(len(data))
	for _, tc := range []struct {
		name  string
		total int64
		want  bool
	}{
		{"CBR", size, true}, {"unknown length", -1, false}, {"ID3", size + 11, true},
		{"Xing", size, true}, {"Xing chunked", -1, true}, {"Xing bytes", size + 4096, false},
		{"Xing count", size, false}, {"bad header", size, false}, {"short", size, false},
		{"VBR without index", size, false}, {"non MP3", size, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.Clone(data[:mp3Lead])
			if len(tc.name) >= 4 && tc.name[:4] == "Xing" {
				copy(buf[36:], "Xing")
				binary.BigEndian.PutUint32(buf[40:], 3)
				binary.BigEndian.PutUint32(buf[44:], 1199)
				binary.BigEndian.PutUint32(buf[48:], uint32(size))
			}
			switch tc.name {
			case "ID3":
				buf = append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 1, 0}, buf...)
			case "Xing count":
				binary.BigEndian.PutUint32(buf[44:], 9)
			case "bad header":
				buf[960] = 0
			case "short":
				buf = buf[:960*660]
			case "VBR without index":
				buf[2] = 0xb4
				buf = append(buf[:576], buf[960:]...)
			case "non MP3":
				clear(buf)
			}
			d, err := scanMP3(buf, tc.total)
			if (err == nil) != tc.want || (tc.want && d != 28800*time.Millisecond) {
				t.Fatal(d, err)
			}
		})
	}
}

// Hold the tail until after the decoder produced PCM. No timing assumptions
// about how fast the host runs the decoder or schedules the writer.
type gatedBody struct {
	io.Reader
	gate   chan struct{}
	ctx    context.Context
	tail   []byte
	closed atomic.Bool
}

func (g *gatedBody) Read(p []byte) (int, error) {
	n, err := g.Reader.Read(p)
	if err != io.EOF || g.tail == nil {
		return n, err
	}
	select {
	case <-g.ctx.Done():
		return 0, g.ctx.Err()
	case <-g.gate:
		g.Reader = bytes.NewReader(g.tail)
		g.tail = nil
		return g.Reader.Read(p)
	}
}
func (g *gatedBody) Close() error { g.closed.Store(true); return nil }

func TestBufferStream(t *testing.T) {
	for _, mode := range []string{"normal", "broken tail", "truncated", "long body", "cancel", "decoder missing", "decoder rejects", "duration mismatch", "unknown length", "short body", "slow body"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			decoder := filepath.Join(dir, "decode")
			script := "#!/bin/sh\nexec /bin/cat\n"
			if mode == "decoder rejects" {
				script = "#!/bin/sh\nexit 1\n"
			}
			if mode != "decoder missing" {
				if err := os.WriteFile(decoder, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			data := testFrames()
			length := int64(len(data))
			r := recording{url: sampleURL}
			fallback := false
			switch mode {
			case "decoder missing", "decoder rejects":
				fallback = true
			case "duration mismatch":
				fallback = true
				r.durationMS = 80000
			case "unknown length":
				fallback = true
				length = -1
			case "short body":
				fallback = true
				data = data[:70000]
				length = -1
			case "broken tail":
				data[1000*960] = 0
			case "truncated":
				data = data[:len(data)-960]
			case "long body":
				data = append(data, 0)
			}
			cut := min(mp3Lead, len(data))
			b := &gatedBody{Reader: bytes.NewReader(data[:cut]), gate: make(chan struct{}), ctx: ctx, tail: data[cut:]}
			requests := 0
			c := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.String() != sampleURL {
					t.Fatal("invalid address")
				}
				b.ctx = req.Context()
				return &http.Response{StatusCode: 200, ContentLength: length, Body: b}, nil
			})}
			if fallback {
				close(b.gate)
			}
			f, buf, err := prepareRecording(ctx, c, r, decoder)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if requests != 1 || (buf == nil) != fallback {
				t.Fatal("unexpected decoder path", buf, requests)
			}
			if _, err := os.Stat(f.Name()); !os.IsNotExist(err) {
				t.Fatal("temporary file is linked")
			}
			if buf != nil {
				defer buf.close()
				if b.closed.Load() || buf.failed() || buf.duration != 28800*time.Millisecond {
					t.Fatal("invalid priming")
				}
				switch mode {
				case "cancel":
					cancel()
				case "slow body":
					if _, err := io.CopyN(io.Discard, buf.decoder.pcm, mp3Lead); err != nil {
						t.Fatal(err)
					}
					cancel()
				default:
					close(b.gate)
				}
				<-buf.done
				if mode == "normal" {
					got, err := io.ReadAll(buf.decoder.pcm)
					if err != nil || !bytes.Equal(got, data) || buf.decoder.eof() != nil || buf.failed() {
						t.Fatal("lost or duplicated bytes", len(got), err, buf.err)
					}
				} else if !buf.failed() {
					t.Fatal("accepted invalid tail")
				}
			}
			if !b.closed.Load() {
				t.Fatal("response not closed")
			}
			if fallback {
				got, err := io.ReadAll(io.NewSectionReader(f, 0, 1<<22))
				if err != nil || !bytes.Equal(got, data) {
					t.Fatal("wrong fallback file")
				}
			}
		})
	}
}
