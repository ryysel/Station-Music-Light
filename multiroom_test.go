package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFollowerPlayPauseAndExpiredSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maind.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var p followerPlayback
	write := func(message string) {
		t.Helper()
		if _, err := f.WriteString("[11:22] [" + now.Format("2006-01-02 15:04:05.000") + "] [multiroom] [info] " + message + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	write("[multiroom_slave_player.cpp:272] MultiroomSlavePlayer.play: playerId=x, stream=42, next=y")
	if !p.playing(path, "42", now) || p.playing(path, "43", now) {
		t.Fatal("wrong active stream")
	}
	now = now.Add(15 * time.Second)
	write("[multiroom_capability.cpp:1288]     isMultiroomPlayerPlaying=1 trackId=x, stream=42")
	if !p.playing(path, "42", now.Add(30*time.Second)) || p.playing(path, "42", now.Add(time.Minute)) {
		t.Fatal("freshness after heartbeat")
	}
	write("[multiroom_slave_player.cpp:359] MultiroomSlavePlayer.stop(PAUSE): reason=x")
	if p.playing(path, "42", now) {
		t.Fatal("stale PLAYING snapshot survived group pause")
	}
	write("[multiroom_capability.cpp:1288]     isMultiroomPlayerPlaying=1 trackId=y, stream=43")
	if !p.playing(path, "43", now) {
		t.Fatal("did not reacquire the new track")
	}
	write("[multiroom_capability.cpp:1288]     isMultiroomPlayerPlaying=0 trackId=y, stream=43")
	if p.playing(path, "43", now) {
		t.Fatal("inactive player accepted")
	}
}
