package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

func TestNativeEventsBelongToTheirStream(t *testing.T) {
	message := func(player, stream string, kind, state uint64) []byte {
		desc := paletteBytes(paletteBytes(nil, 2, []byte(player)), 3, []byte(stream))
		audio := paletteInt(nil, 28, 18684)
		payload := paletteInt(paletteInt(nil, 1, kind), 2, state)
		payload = paletteBytes(paletteBytes(payload, 3, audio), 4, desc)
		return paletteInt(paletteBytes(nil, 252, payload), 253, 127)
	}
	if got := nativeEvent(message(nativeOwner, "own", 2, 3), "own"); got != (mediaEvent{3, 18684 * time.Millisecond}) {
		t.Fatal(got)
	}
	for _, b := range [][]byte{message("stock", "own", 1, 3), message(nativeOwner, "old", 1, 5), message(nativeOwner, "own", 5, 4), {0xff}, {0x12, 255}} {
		if v := nativeEvent(b, "own"); v.state != 0 {
			t.Fatal(v)
		}
	}
}
func TestNativeOutputAbortsOnShortGroupStream(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	s := nativeSong{Conn: a}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	n, e := s.groupPlay(ctx, time.Now().Add(time.Hour), []byte{1, 2, 3}, bytes.NewReader(nil), func() {}, 0, time.Minute)
	if e == nil || n != 3 || ctx.Err() != nil {
		t.Fatalf("n=%d err=%v ctx=%v", n, e, ctx.Err())
	}
}

func TestNativeMixerBufferTime(t *testing.T) {
	for _, tc := range []struct {
		params string
		want   time.Duration
	}{{"rate: 48000 (48000/1)\nbuffer_size: 7680\n", 160 * time.Millisecond}, {"rate: 48000 (48000/1)\nperiod_size: 960\nbuffer_size: 7680\n", 120 * time.Millisecond}, {"closed", 0}, {"rate: 0\nbuffer_size: 7680", 0}, {"rate: 48000\nbuffer_size: 2000000", 0}} {
		if got := musicBufferTime(tc.params); got != tc.want {
			t.Fatal(got)
		}
	}
}

func TestRecordingDigestCoversTheWholeFileWithoutMovingTheDecoder(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "recording")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := bytes.Repeat([]byte("fixture"), 300)
	if _, err = f.Write(b); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(123, 0); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(b))
	if got := recordingDigest(f); got != want {
		t.Fatal(got)
	}
	if at, e := f.Seek(0, 1); e != nil || at != 123 {
		t.Fatal(at, e)
	}
	if _, err = f.WriteAt([]byte{0}, 19); err != nil {
		t.Fatal(err)
	}
	if recordingDigest(f) == want {
		t.Fatal("accepted changed bytes for same catalog entry")
	}
}
