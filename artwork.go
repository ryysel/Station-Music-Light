package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Mini 2's directive snapshot wraps the current audio_play JSON at 1/2/6.
// Only the public cover identifier leaves the device. Never log the directive:
// the same envelope contains credentials for the audio stream.
func directiveBytes(data []byte, field uint64) []byte {
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag == 0 {
			return nil
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			_, n = binary.Uvarint(data)
			if n <= 0 {
				return nil
			}
			data = data[n:]
		case 2:
			size, n := binary.Uvarint(data)
			if n <= 0 || size > uint64(len(data)-n) {
				return nil
			}
			data = data[n:]
			if tag>>3 == field {
				return data[:size]
			}
			data = data[size:]
		case 1:
			if len(data) < 8 {
				return nil
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return nil
			}
			data = data[4:]
		default:
			return nil
		}
	}
	return nil
}

var musicCoverPath = regexp.MustCompile(`^avatars\.yandex\.net/get-music-content/[0-9]+/[A-Za-z0-9._-]+/%%$`)

func coverAddress(path string) string {
	path = strings.TrimPrefix(path, "https://")
	if !musicCoverPath.MatchString(path) {
		return ""
	}
	return "https://" + strings.TrimSuffix(path, "%%") + "100x100"
}

// Only extract the public track ID and artwork. The rest of a directive can
// contain stream credentials; never retain or log the envelope.
type musicTrack struct {
	id, cover string
	state     string // active, empty, paused, other or unknown
}

func (t musicTrack) quiet() bool { return t.state == "empty" || t.state == "paused" }

func parseMusicTrack(data []byte) musicTrack {
	if len(data) == 0 {
		return musicTrack{state: "empty"}
	}
	var d struct {
		Screen string `json:"screen_type"`
		Paused *bool  `json:"set_pause"`
		Stream struct {
			ID json.RawMessage `json:"id"`
		} `json:"stream"`
		Metadata struct {
			Art    string `json:"art_image_url"`
			Glagol struct {
				Music struct {
					ID    json.RawMessage `json:"id"`
					Cover string          `json:"cover_uri"`
				} `json:"music_metadata"`
			} `json:"glagol_metadata"`
		} `json:"metadata"`
	}
	payload := directiveBytes(directiveBytes(directiveBytes(data, 1), 2), 6)
	if json.Unmarshal(payload, &d) != nil {
		return musicTrack{state: "unknown"}
	}
	if d.Screen != "Music" {
		return musicTrack{state: "other"}
	}
	if d.Paused != nil && *d.Paused {
		return musicTrack{state: "paused"}
	}
	t := musicTrack{state: "active"}
	t.cover = coverAddress(d.Metadata.Art)
	if t.cover == "" {
		t.cover = coverAddress(d.Metadata.Glagol.Music.Cover)
	}
	if d.Paused != nil {
		t.id = catalogID(d.Metadata.Glagol.Music.ID)
		if t.id == "" {
			t.id = catalogID(d.Stream.ID)
		}
	}
	return t
}
func nativeTrack() musicTrack {
	const path = "/tmp/directiveSequencerState.proto"
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 256<<10 {
		return musicTrack{state: "unknown"}
	}
	f, err := os.Open(path)
	if err != nil {
		return musicTrack{state: "unknown"}
	}
	defer f.Close()
	data, err := readAllLimited(f, 256<<10)
	if err != nil {
		return musicTrack{state: "unknown"}
	}
	return parseMusicTrack(data)
}

type nativeArtwork struct {
	color       atomic.Pointer[[3]float64]
	replacement atomic.Pointer[musicTrack]
}

func (a *nativeArtwork) coverURL() string {
	if t := a.replacement.Load(); t != nil {
		return t.cover
	}
	paths, _ := filepath.Glob("/proc/asound/card*/pcm*p/sub*/status")
	for _, p := range paths {
		status, _ := os.ReadFile(p)
		if bytes.HasPrefix(status, []byte("state: RUNNING\n")) {
			return nativeTrack().cover
		}
	}
	return ""
}

func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("image exceeds size limit")
	}
	return b, err
}

type coverBin struct {
	count int
	sum   [3]float64
}

func (b coverBin) mean() [3]float64 {
	rgb := b.sum
	for i := range rgb {
		rgb[i] /= float64(b.count)
	}
	return rgb
}

// A neutral background can occupy most of a cover with a red or gold subject.
// Choose a visible cluster with real area; ignore isolated JPEG noise.
func ringCoverColor(bins *[512]coverBin, dominant [3]float64, samples int) [3]float64 {
	peak := max(dominant[0], dominant[1], dominant[2])
	low := min(dominant[0], dominant[1], dominant[2])
	if peak < .12 || low >= .85*peak {
		var accent, visible coverBin
		for _, b := range bins {
			if b.count < 2 || b.count*200 < samples {
				continue
			}
			rgb := b.mean()
			v := max(rgb[0], rgb[1], rgb[2])
			if v < .12 {
				continue
			}
			if b.count > visible.count {
				visible = b
			}
			if min(rgb[0], rgb[1], rgb[2]) <= .75*v && b.count > accent.count {
				accent = b
			}
		}
		if accent.count > 0 {
			dominant = accent.mean()
		} else if peak < .12 && visible.count > 0 {
			dominant = visible.mean()
		}
	}
	peak = max(dominant[0], dominant[1], dominant[2])
	low = min(dominant[0], dominant[1], dominant[2])
	// Match the warm white used by AirPlay on these rings.
	if peak >= .75 && low > .90*peak {
		return [3]float64{peak, .40 * peak, .40 * peak}
	}
	if low < .85*peak {
		for i, v := range dominant {
			dominant[i] = max(0, v-.30*(peak-v))
		}
	}
	return dominant
}

// Pick the most populated colour neighbourhood rather than averaging
// complementary colours into grey. Sample at most a 64x64 grid.
func coverColor(r io.Reader, ringColors bool) ([3]float64, bool) {
	var zero [3]float64
	b, err := readAllLimited(r, 1<<20)
	if err != nil {
		return zero, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 1024*1024/cfg.Height {
		return zero, false
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return zero, false
	}
	var bins [512]coverBin
	samples := 0
	best := 0
	bounds := img.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y += max(1, (cfg.Height+63)/64) {
		for x := bounds.Min.X; x < bounds.Max.X; x += max(1, (cfg.Width+63)/64) {
			r, g, b, a := img.At(x, y).RGBA()
			if a == 0 {
				continue
			}
			i := (r>>13)<<6 | (g>>13)<<3 | b>>13
			slot := &bins[i]
			slot.count++
			samples++
			for j, v := range [3]uint32{r, g, b} {
				slot.sum[j] += float64(v) / 65535
			}
			if slot.count > bins[best].count {
				best = int(i)
			}
		}
	}
	if bins[best].count == 0 {
		return zero, false
	}
	rgb := bins[best].mean()
	if ringColors {
		rgb = ringCoverColor(&bins, rgb, samples)
	}
	return rgb, true
}

func (a *nativeArtwork) watch(ctx context.Context, ringColors bool) {
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var cached, attempt string
	var lookupID, lookupCover string
	var lookupRetry time.Time
	var color *[3]float64
	var retry time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			url := a.coverURL()
			if t := a.replacement.Load(); t != nil && url == "" && numericID.MatchString(t.id) {
				if lookupID != t.id || (lookupCover == "" && !now.Before(lookupRetry)) {
					lookupID = t.id
					lookupRetry = now.Add(15 * time.Second)
					lookupCover = trackCover(ctx, client, t.id)
				}
				url = lookupCover
			}
			if url != "" && url == cached {
				a.color.Store(color)
				continue
			}
			a.color.Store(nil)
			if url == "" || (url == attempt && now.Before(retry)) {
				continue
			}
			attempt = url
			retry = now.Add(15 * time.Second)
			req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			if resp.StatusCode != 200 {
				resp.Body.Close()
				continue
			}
			rgb, ok := coverColor(resp.Body, ringColors)
			resp.Body.Close()
			if !ok {
				continue
			}
			color = &rgb
			cached = url
			if t := a.replacement.Load(); a.coverURL() == url || (t != nil && lookupCover == url && lookupID == t.id) {
				a.color.Store(color)
			}
		}
	}
}

func trackCover(ctx context.Context, client *http.Client, id string) string {
	if !numericID.MatchString(id) {
		return ""
	}
	r, err := publicGet(ctx, client, "https://api.music.yandex.net/tracks/"+id)
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	var reply struct {
		Result []struct {
			Cover string          `json:"coverUri"`
			ID    json.RawMessage `json:"id"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&reply) != nil {
		return ""
	}
	for _, track := range reply.Result {
		if catalogID(track.ID) == id {
			return coverAddress(track.Cover)
		}
	}
	return ""
}
