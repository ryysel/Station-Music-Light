package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

// The renderer must stop on a short group source even if the helper still
// considers the native stream playing. The parent context remains usable.
func TestNativeOutputAbortsOnShortGroupStream(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "media-io")
	script := `#!/bin/sh
printf '%s\n' '{"state":"ready"}'
read -r start || exit 0
printf '%s\n' '{"state":"playing","position_ms":0}'
cat >/dev/null
printf '%s\n' '{"state":"stopped","final":true}'
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUNA_MEDIA_IO", helper)
	f, e := os.CreateTemp(dir, "tone")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	song, e := prepareNative(ctx, musicTrack{id: "42"}, f, 0, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	defer song.close()
	n, e := song.groupPlay(ctx, time.Now(), []byte{1, 2, 3}, bytes.NewReader(nil), func() {}, 0, time.Minute)
	if e == nil || n != 3 || ctx.Err() != nil {
		t.Fatalf("n=%d err=%v ctx=%v", n, e, ctx.Err())
	}
}
