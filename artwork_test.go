package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"
)

func TestStockMusicDirective(t *testing.T) {
	wrap := func(field byte, p []byte) []byte {
		return append(binary.AppendUvarint([]byte{field<<3 | 2}, uint64(len(p))), p...)
	}
	const cover = "avatars.yandex.net/get-music-content/123/album-1/%%"
	for _, tc := range []struct {
		screen, art  string
		paused, want bool
	}{
		{"Music", cover, false, true}, {"Music", cover, true, false}, {"Radio", cover, false, false}, {"Music", "example.com/a", false, false}, {"Music", "", false, false},
	} {
		p := []byte(fmt.Sprintf(`{"screen_type":%q,"set_pause":%t,"metadata":{"art_image_url":%q}}`, tc.screen, tc.paused, tc.art))
		b := wrap(1, wrap(2, wrap(6, p)))
		want := ""
		if tc.want {
			want = "https://avatars.yandex.net/get-music-content/123/album-1/100x100"
		}
		if got := parseMusicTrack(b).cover; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if parseMusicTrack(b[:len(b)-1]).cover != "" {
			t.Fatal("accepted partial snapshot")
		}
	}
}

func TestNeutralCoverBackgroundAndRedSubject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subject image.Rectangle
		wantRed bool
	}{
		{"red subject", image.Rect(10, 10, 26, 26), true},
		{"one red pixel", image.Rect(10, 10, 11, 11), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := image.NewRGBA(image.Rect(0, 0, 48, 48))
			draw.Draw(img, img.Bounds(), image.NewUniform(color.Gray{Y: 45}), image.Point{}, draw.Src)
			draw.Draw(img, tc.subject, image.NewUniform(color.RGBA{R: 200, G: 16, B: 20, A: 255}), image.Point{}, draw.Src)
			var data bytes.Buffer
			if err := png.Encode(&data, img); err != nil {
				t.Fatal(err)
			}
			for _, useAccents := range []bool{false, true} {
				rgb, ok := coverColor(bytes.NewReader(data.Bytes()), useAccents)
				if !ok {
					t.Fatal("undecodable fixture")
				}
				if useAccents && tc.wantRed {
					if rgb[0] < .7 || rgb[1] > .10 || rgb[2] > .10 {
						t.Fatalf("lost red subject: %v", rgb)
					}
				} else if rgb[0] != rgb[1] || rgb[1] != rgb[2] || rgb[0] > .2 {
					t.Fatalf("background became %v", rgb)
				}
			}
		})
	}
}
