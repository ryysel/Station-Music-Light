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

func wrapField(field byte, p []byte) []byte {
	return append(binary.AppendUvarint([]byte{field<<3 | 2}, uint64(len(p))), p...)
}

func TestStockMusicDirective(t *testing.T) {
	const cover = "avatars.yandex.net/get-music-content/123/album-1/%%"
	for _, tc := range []struct {
		screen, art  string
		paused, want bool
	}{
		{"Music", cover, false, true}, {"Music", cover, true, false}, {"Radio", cover, false, false}, {"Music", "example.com/a", false, false}, {"Music", "", false, false},
	} {
		p := []byte(fmt.Sprintf(`{"screen_type":%q,"set_pause":%t,"metadata":{"art_image_url":%q}}`, tc.screen, tc.paused, tc.art))
		b := wrapField(1, wrapField(2, wrapField(6, p)))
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

func TestMultiroomFollowerArtwork(t *testing.T) {
	const cover = "avatars.yandex.net/get-music-content/123/album-1/%%"
	const wantCover = "https://avatars.yandex.net/get-music-content/123/album-1/100x100"
	for _, tc := range []struct {
		name, action, group, player, kind, art, want string
	}{
		{"playing", "multiroom_slave_play", "PLAYING", "PLAYING", "Track", cover, wantCover},
		{"paused group", "multiroom_slave_play", "PAUSED", "PLAYING", "Track", cover, ""},
		{"paused player", "multiroom_slave_play", "PLAYING", "PAUSED", "Track", cover, ""},
		{"prefetch", "multiroom_slave_prefetch", "PLAYING", "PLAYING", "Track", cover, ""},
		{"non-track audio", "multiroom_slave_play", "PLAYING", "PLAYING", "Other", cover, ""},
		{"unexpected artwork host", "multiroom_slave_play", "PLAYING", "PLAYING", "Track", "https://example.org/cover", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"state":%q,"multiroomParams":{"audioParams":{"state":%q,"audio":{"id":"42","type":%q,"metadata":{"artImageUrl":%q}}}}}`, tc.group, tc.player, tc.kind, tc.art)
			d := append(wrapField(1, []byte(tc.action)), wrapField(6, []byte(payload))...)
			track := parseMusicTrack(wrapField(1, wrapField(2, d)))
			if track.cover != tc.want || track.id != "" || track.quiet() {
				t.Fatalf("unexpected follower track: %+v", track)
			}
		})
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
					// The subject stays red, at no more than twice the dark background.
					if rgb[0] < .34 || rgb[0] > .36 || rgb[1] > .02 || rgb[2] > .02 {
						t.Fatalf("lost red subject: %v", rgb)
					}
				} else if rgb[0] != rgb[1] || rgb[1] != rgb[2] || rgb[0] > .2 {
					t.Fatalf("background became %v", rgb)
				}
			}
		})
	}
}

func TestDarkSleevesAndTransparency(t *testing.T) {
	for _, tc := range []struct {
		name                string
		background, subject color.NRGBA
		area                image.Rectangle
		min, max            [3]float64
	}{
		{"black", color.NRGBA{A: 255}, color.NRGBA{}, image.Rectangle{}, [3]float64{}, [3]float64{}},
		{"neutral photo", color.NRGBA{R: 43, G: 45, B: 46, A: 255}, color.NRGBA{}, image.Rectangle{}, [3]float64{.17, .17, .17}, [3]float64{.18, .18, .18}},
		{"white type on charcoal", color.NRGBA{R: 12, G: 12, B: 12, A: 255}, color.NRGBA{R: 245, G: 245, B: 245, A: 255}, image.Rect(4, 4, 20, 20), [3]float64{.19, .19, .19}, [3]float64{.21, .21, .21}},
		{"blue subject on black", color.NRGBA{A: 255}, color.NRGBA{R: 30, G: 45, B: 220, A: 255}, image.Rect(4, 4, 20, 20), [3]float64{0, 0, .19}, [3]float64{.06, .07, .21}},
		{"translucent red", color.NRGBA{}, color.NRGBA{R: 190, G: 12, B: 8, A: 64}, image.Rect(0, 0, 48, 48), [3]float64{.73, 0, 0}, [3]float64{.76, .02, .02}},
		{"faint coloured background", color.NRGBA{R: 255, A: 1}, color.NRGBA{B: 210, A: 255}, image.Rect(0, 0, 24, 24), [3]float64{0, 0, .8}, [3]float64{.01, .01, .84}},
		{"white", color.NRGBA{R: 255, G: 255, B: 255, A: 255}, color.NRGBA{}, image.Rectangle{}, [3]float64{.999, .999, .999}, [3]float64{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := image.NewNRGBA(image.Rect(0, 0, 48, 48))
			draw.Draw(img, img.Bounds(), image.NewUniform(tc.background), image.Point{}, draw.Src)
			draw.Draw(img, tc.area, image.NewUniform(tc.subject), image.Point{}, draw.Src)
			var data bytes.Buffer
			if err := png.Encode(&data, img); err != nil {
				t.Fatal(err)
			}
			rgb, ok := coverColor(&data, true)
			if !ok {
				t.Fatal("undecodable fixture")
			}
			for i, v := range rgb {
				if v < tc.min[i] || v > tc.max[i] {
					t.Fatalf("RGB %v outside %v–%v", rgb, tc.min, tc.max)
				}
			}
		})
	}
}
