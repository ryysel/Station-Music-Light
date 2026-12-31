package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestStagedWindows(t *testing.T) {
	for _, mode := range []string{"complete", "cancel", "damaged middle", "short middle", "large tag", "unknown length", "slow start"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			decoder := filepath.Join(dir, "decode")
			if err := os.WriteFile(decoder, []byte("#!/bin/sh\nexec /bin/cat\n"), 0700); err != nil {
				t.Fatal(err)
			}
			data := testFrames()
			first := int64(mp3First)
			if mode == "large tag" {
				tag := make([]byte, 128<<10+10)
				copy(tag, []byte{'I', 'D', '3', 3, 0, 0, 0, 8, 0, 0})
				data = append(tag, data...)
				first = mp3Lead
			}
			if mode == "slow start" {
				first = mp3Lead
			}
			length := int64(len(data))
			if mode == "unknown length" {
				first = mp3Lead
				length = -1
				copy(data[36:], "Info")
				binary.BigEndian.PutUint32(data[40:], 3)
				binary.BigEndian.PutUint32(data[44:], uint32(len(data)/960-1))
				binary.BigEndian.PutUint32(data[48:], uint32(len(data)))
			}
			if mode == "damaged middle" {
				data[523*960] = 0
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			middle, tail := make(chan struct{}), make(chan struct{})
			delivered := make(chan struct{})
			read, write := io.Pipe()
			defer read.Close()
			go func() {
				defer write.Close()
				if mode == "slow start" {
					time.Sleep(1250 * time.Millisecond)
				}
				if _, err := write.Write(data[:first]); err != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-middle:
				}
				if mode == "short middle" {
					return
				}
				if first < mp3Lead {
					if _, err := write.Write(data[first:mp3Lead]); err != nil {
						return
					}
				}
				close(delivered)
				select {
				case <-ctx.Done():
					return
				case <-tail:
				}
				_, _ = write.Write(data[mp3Lead:])
			}()
			c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, ContentLength: length, Body: read}, nil
			})}
			f, b, err := prepareRecording(ctx, c, recording{url: sampleURL}, decoder)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if b == nil {
				t.Fatal("no decoder before EOF")
			}
			defer b.close()
			if b.first != first {
				t.Fatal(b.first, first)
			}
			var got bytes.Buffer
			if _, err = io.CopyN(&got, b.decoder.pcm, first); err != nil {
				t.Fatal(err)
			}
			if mode == "cancel" {
				cancel()
			} else {
				close(middle)
			}
			if mode == "cancel" || mode == "short middle" || mode == "damaged middle" {
				select {
				case <-b.done:
				case <-time.After(time.Second):
					t.Fatal("writer stuck")
				}
				if !b.failed() {
					t.Fatal("accepted unfinished window")
				}
				if n, _ := io.Copy(&got, b.decoder.pcm); n != 0 {
					t.Fatal("unverified bytes", n)
				}
				return
			}
			select {
			case <-delivered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err = io.CopyN(&got, b.decoder.pcm, mp3Lead-first); err != nil {
				t.Fatal(err)
			}
			close(tail)
			if _, err = io.Copy(&got, b.decoder.pcm); err != nil {
				t.Fatal(err)
			}
			<-b.done
			if b.err != nil || b.decoder.eof() != nil || !bytes.Equal(got.Bytes(), data) {
				t.Fatal("bad stream", b.err, got.Len())
			}
		})
	}
}

func TestStagedStall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	data := testFrames()
	body := &gatedBody{Reader: bytes.NewReader(data[:mp3First]), tail: data[mp3First:], gate: make(chan struct{})}
	c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		body.ctx = r.Context()
		return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Body: body}, nil
	})}
	decoder := filepath.Join(t.TempDir(), "decode")
	if err := os.WriteFile(decoder, []byte("#!/bin/sh\nexec /bin/cat\n"), 0700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	f, b, err := prepareRecording(ctx, c, recording{url: sampleURL}, decoder)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if b == nil {
		t.Fatal("no decoder")
	}
	defer b.close()
	<-b.done
	if !errors.Is(b.err, context.DeadlineExceeded) || ctx.Err() != nil || !body.closed.Load() || time.Since(started) > 6*time.Second {
		t.Fatal(b.err, ctx.Err(), body.closed.Load(), time.Since(started))
	}
}

func TestStagedMetadata(t *testing.T) {
	for _, mode := range []string{"overlap", "changed title", "failed index", "new selection", "different model", "group configured", "unrelated artist", "ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			at := time.Now().Add(-4500 * time.Millisecond)
			path := filepath.Join(t.TempDir(), "maind.log")
			events := routeEvent(at.Add(-time.Second), "listen.VOICE_INPUT", sampleRequest) + routeEvent(at.Add(3890*time.Millisecond), "audio_play.activation", sampleRequest)
			if err := os.WriteFile(path, []byte(events), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			art := new(nativeArtwork)
			art.mangoBuffer.Store(mode != "different model")
			art.speechIdleUntil.Store(time.Now().Add(5 * time.Second).UnixNano())
			req := &editionRequest{digest: sessionFingerprint(sampleRequest), candidates: []edition{{"50941920", "подруга", "кис кис"}}}
			if mode == "ambiguous" {
				req.candidates = append(req.candidates, edition{"42", "иная", "иная"})
			}
			art.lastSpeech.Store(&resumeRequest{at: at, edition: req})
			native := musicTrack{state: "active", id: "134400321"}
			p := fullPlayer{art: art, interrupts: new(atomic.Uint64), state: func() musicTrack { return native }, command: func(context.Context, string, func() bool) error { t.Fatal("unexpected command"); return nil }}
			rooms := new(musicGroup)
			if mode == "group configured" {
				rooms.Members = []string{"a", "b"}
			}
			concurrent := mode == "overlap" || mode == "changed title" || mode == "failed index" || mode == "new selection"
			started := make(chan struct{})
			var indexDone, cancelled, early atomic.Bool
			var titles, catalogs, files atomic.Int32
			c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case "https://api.music.yandex.net/tracks/134400321":
					artist := "кис-кис"
					if mode == "unrelated artist" {
						artist = "other"
					}
					return response(200, `{"result":[{"id":"134400321","type":"music","title":"подруга","version":"8-bit","artists":[{"name":"`+artist+`"}],"available":true}]}`), nil
				case catalogURL:
					if concurrent {
						select {
						case <-started:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					indexDone.Store(true)
					if mode == "failed index" {
						return response(503, ""), nil
					}
					if mode == "new selection" {
						p.interrupts.Add(1)
					}
					return response(200, sampleIndex), nil
				case "https://api.music.yandex.net/tracks/50941920":
					if titles.Add(1) != 1 {
						return nil, errors.New("duplicate title")
					}
					early.Store(!indexDone.Load())
					close(started)
					if mode == "failed index" || mode == "new selection" {
						<-r.Context().Done()
						cancelled.Store(true)
						return nil, r.Context().Err()
					}
					if mode == "changed title" {
						return response(200, "{}"), nil
					}
					return response(200, unavailableSong), nil
				case originalCatalog:
					catalogs.Add(1)
					return response(200, supplemental), nil
				default:
					files.Add(1)
					return response(404, ""), nil
				}
			})}
			var gate editionGate
			_, _ = gate.try(ctx, p, c, new(indexStore), rooms, native, path)
			shouldCancel := mode == "failed index" || mode == "new selection"
			if ctx.Err() != nil || early.Load() != concurrent || cancelled.Load() != shouldCancel {
				t.Fatal(ctx.Err(), early.Load(), cancelled.Load())
			}
			var want int32 = 1
			if shouldCancel || mode == "changed title" || mode == "unrelated artist" {
				want = 0
			}
			if files.Load() != want || catalogs.Load() != want || titles.Load() > 1 || (mode == "unrelated artist" && titles.Load() != 0) {
				t.Fatal(files.Load(), catalogs.Load(), titles.Load())
			}
		})
	}
}
