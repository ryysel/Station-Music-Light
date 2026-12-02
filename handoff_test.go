package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestFastMP3Duration(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0})
	data := bytes.Repeat(frame, 120)
	copy(data[36:], "Info")
	binary.BigEndian.PutUint32(data[40:], 1)
	binary.BigEndian.PutUint32(data[44:], 119)
	tagged := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 1, 0}, data...)
	d, err := mp3Duration(tagged)
	if err != nil || d != 120*1152*time.Second/44100 {
		t.Fatalf("duration=%v err=%v", d, err)
	}
	for _, broken := range [][]byte{data[:len(data)-1], data[:len(data)-417*2], []byte("not an MP3")} {
		if _, err := mp3Duration(broken); err == nil {
			t.Fatal("accepted incomplete or invalid MP3")
		}
	}
}
func TestPausePosition(t *testing.T) {
	now := time.Date(2026, 11, 28, 18, 10, 10, 0, time.UTC)
	b := []byte("[p] [2026-11-28 18:10:08.924] [media] [info] [g.cpp:3] [audio stream=25319594 mark=example] pause (position 15849 updated 1.03s ago)\n")
	v, ok := pausePosition(b, "25319594", now.Add(-2*time.Second), now)
	if !ok || v != 16879*time.Millisecond {
		t.Fatalf("%v %t", v, ok)
	}
	if _, ok = pausePosition(b, "42", now.Add(-time.Minute), now); ok {
		t.Fatal("wrong track")
	}
	if _, ok = pausePosition(b, "25319594", now.Add(-time.Second), now); ok {
		t.Fatal("old pause reused")
	}
}
func TestLightDiscoveryRetriesAfterColdStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var calls atomic.Int32
	l := luna{url: "http://localhost", client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return response(503, ""), nil
		}
		return response(200, `{"model":"yandexplum","features":["led.ring.rgb","led.ring.3"]}`), nil
	})}}
	o, err := deviceOutput(ctx, l)
	if err != nil || o.count != 3 || o.path != "/led/ring" {
		t.Fatal(o, err)
	}
}

func TestLegacyDarkCoverRemainsVisible(t *testing.T) {
	colors := (output{model: "yandexmicro", count: 6}).frame([3]float64{.087, .149, .167}, new(spectrum), false)
	if colors[0] != "#3b6672" && colors[0] != "#3b6673" {
		t.Fatalf("unexpected dark cover colour: %s", colors[0])
	}
}
