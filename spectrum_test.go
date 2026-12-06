package main

import (
	"context"
	"math"
	"os"
	"testing"
)

func TestToneLightsItsZone(t *testing.T) {
	for zone, freq := range []float64{80, 900, 8000} {
		var s spectrum
		for i := range s.pcmWindow {
			s.pcmWindow[i] = .6 * math.Sin(2*math.Pi*freq*float64(i)/48000)
			s.pcmRightWindow[i] = -s.pcmWindow[i]
		}
		for i := 0; i < 10; i++ {
			s.analyzeFrequencyRanges()
		}
		led := (output{model: "yandexmini_2", count: 6}).frame([3]float64{1, 0, 0}, &s, true)
		for i := 0; i < 3; i++ {
			if led[2*i] != led[2*i+1] || i != zone && led[2*i] >= led[2*zone] {
				t.Fatalf("tone %.0f Hz: %v", freq, led)
			}
		}
	}
}

func TestOutputGeometry(t *testing.T) {
	for _, count := range []int{3, 4, 6, 24, 89} {
		s := spectrum{history: [4]float64{1, .4, .5, .1}}
		colors := (output{count: count}).frame([3]float64{1, 0, 0}, &s, true)
		if len(colors) != count || colors[0] <= colors[count-1] {
			t.Fatalf("%d zones: %v", count, colors)
		}
	}
}
func TestSpeakerMixer(t *testing.T) {
	for _, tt := range []struct {
		config string
		key    int
		path   string
	}{
		{"pcm.dmix_spk {\n type dmix\n ipc_key 1024\n slave.pcm \"hw:0,0\"\n}", 1025, "/proc/asound/card0/pcm0p/sub0/"},
		{"pcm.dmixer { # speaker mixer\n ipc_key 2048\n slave { pcm \"hw:1,2,0\" }\n}", 2049, "/proc/asound/card1/pcm2p/sub0/"},
	} {
		m, err := parsePlaybackMix(tt.config)
		if err != nil || m.key != tt.key || m.pcm != tt.path {
			t.Fatalf("%v: %v", m, err)
		}
	}
	if _, err := parsePlaybackMix("pcm.mic { ipc_key 1024 }"); err == nil {
		t.Fatal("accepted capture profile")
	}
}

func TestArtworkOutputsKeepDarkCoversDim(t *testing.T) {
	full := &spectrum{history: [4]float64{1, 1, 1, 1}}
	for _, tt := range []struct{ model, dark, red string }{
		{"yandexmini_2", "#0e0e0f", "#fc0000"},
		{"yandexstation_2", "#0e0e0f", "#fc0000"},
		{"yandexplum", "#16070b", "#fc0000"},
		{"plum", "#16070b", "#fc0000"},
	} {
		o := output{model: tt.model, count: 3}
		if !o.usesArtworkAccents() {
			t.Fatal(tt.model)
		}
		if got := o.frame([3]float64{15. / 255, 15. / 255, 16. / 255}, full, true)[0]; got != tt.dark {
			t.Errorf("%s: dark cover = %s, want %s", tt.model, got, tt.dark)
		}
		if got := o.frame([3]float64{1, 0, 0}, full, true)[0]; got != tt.red {
			t.Errorf("%s: red = %s, want %s", tt.model, got, tt.red)
		}
	}
}

func TestBlackArtworkStaysBlackAtEveryBandLevel(t *testing.T) {
	s := &spectrum{history: [4]float64{1, .5, .75, .2}}
	for model, count := range map[string]int{"yandexmini_2": 6, "plum": 3, "yandexplum": 3, "yandexstation_2": 89} {
		o := output{model: model, count: count}
		for _, animated := range []bool{false, true} {
			for _, c := range o.frame([3]float64{}, s, animated) {
				if c != "#000000" {
					t.Fatalf("%s: %s", model, c)
				}
			}
		}
	}
}

func TestStation2CoverTransitionWritesRGBAndClearsWhite(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "frame")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(station2LEDs * 4); err != nil {
		t.Fatal(err)
	}
	out := output{model: "yandexstation_2", count: station2LEDs, fb: &framebufferLED{file: file, bytesPerPixel: 4}}
	for _, tc := range []struct {
		rgb  [3]float64
		want [4]byte
	}{
		{[3]float64{1, 0, 0}, [4]byte{191, 0, 0, 0}},
		{[3]float64{.1, .1, .1}, [4]byte{19, 19, 19, 0}},
		{[3]float64{}, [4]byte{}},
	} {
		if err := out.draw(context.Background(), out.frame(tc.rgb, &spectrum{}, false)); err != nil {
			t.Fatal(err)
		}
		frame := make([]byte, station2LEDs*4)
		if _, err := file.ReadAt(frame, 0); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(frame); i += 4 {
			if got := [4]byte(frame[i : i+4]); got != tc.want {
				t.Fatalf("pixel %d: %v, want %v", i/4, got, tc.want)
			}
		}
	}
}
