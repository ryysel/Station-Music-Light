package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const mangoConfig = `
pcm.speakers {
  type plug
  slave.pcm {
    type dmix
    ipc_key 1024 # speaker
    slave {
      pcm "hw:0,1"
      channels 2
      buffer_size 7680
      period_size 960
    }
  }
}
</etc/asound-bluetooth.conf>
pcm.dsp { type dspsound capture { vad_channel_mask 0x20 } }
pcm.!default { type asym
  playback.pcm "speakers"
  capture.pcm "dsp"
}`

func TestMangoSpeakers(t *testing.T) {
	for _, base := range []struct {
		value string
		key   int
	}{{"1024", 1029}, {"2048", 2053}} {
		m, err := configuredPlaybackMix("mango", strings.Replace(mangoConfig, "1024", base.value, 1))
		if err != nil || !m.mango || m.key != base.key || m.pcm != "/proc/asound/card0/pcm1p/sub0/" {
			t.Fatalf("mixer %+v: %v", m, err)
		}
	}
	if _, err := configuredPlaybackMix("other", mangoConfig); err == nil {
		t.Fatal("enabled nested path on another model")
	}
	for _, change := range [][2]string{
		{"type dmix", "type dsnoop"}, {"pcm.speakers", "#pcm.speakers"},
		{"1024", "0"}, {"1024", "9999999999999"}, {"1024", "1024 ipc_key_add_uid true"},
		{"hw:0,1", "hw:0,0"}, {"channels 2", "channels 1"}, {"7680", "8192"},
		{"slave.pcm", "capture.pcm"}, {"playback.pcm", "capture.pcm"},
		{"1024", "1024 } other {"}, {"pcm.dsp", "pcm.speakers { }\npcm.dsp"},
	} {
		if _, err := configuredPlaybackMix("mango", strings.Replace(mangoConfig, change[0], change[1], 1)); err == nil {
			t.Errorf("accepted %v", change)
		}
	}
}

func TestMangoMixerOwnership(t *testing.T) {
	control := unix.SysvShmDesc{Perm: unix.SysvIpcPerm{Key: 1028, Mode: 0600}, Cpid: 21, Segsz: 496, Nattch: 1}
	sums := control
	sums.Segsz = 61440
	sums.Perm.Key++
	if !mangoPair(control, sums, 1029, true) {
		t.Fatal("valid stock pair")
	}
	control.Nattch, sums.Nattch = 2, 2
	if mangoPair(control, sums, 1029, true) || !mangoPair(control, sums, 1029, false) {
		t.Fatal("expected second client only during replacement")
	}
	for _, bad := range []func(*unix.SysvShmDesc){
		func(d *unix.SysvShmDesc) { d.Perm.Key++ },
		func(d *unix.SysvShmDesc) { d.Perm.Mode = 0666 },
		func(d *unix.SysvShmDesc) { d.Perm.Cuid = 12 },
		func(d *unix.SysvShmDesc) { d.Cpid++ },
		func(d *unix.SysvShmDesc) { d.Nattch = 0 },
		func(d *unix.SysvShmDesc) { d.Segsz++ },
	} {
		a, b := control, sums
		bad(&a)
		bad(&b)
		if mangoPair(control, b, 1029, false) || mangoPair(a, sums, 1029, false) {
			t.Fatal("accepted mismatched segment")
		}
	}
}
