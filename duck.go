package main

import (
	"encoding/binary"
	"io"
	"sync/atomic"
)

// duckActive mirrors the station's music ducking for PCM played through
// luna pcm-now, which does not join the firmware's audio focus path.
var duckActive atomic.Bool

const (
	duckGain        = 0.2
	duckRampSamples = 48000 * 60 / 1000 * 2 // 60 ms of stereo samples
	duckRampStep    = 1.0 / duckRampSamples
)

// pcmDuckReader attenuates 16-bit little-endian stereo PCM (48 kHz) in place
// while Alice is listening, thinking or speaking, with a short linear ramp to
// avoid clicks.
type pcmDuckReader struct {
	r        io.Reader
	gain     float64
	carry    byte
	hasCarry bool
}

func newPCMDuckReader(r io.Reader) *pcmDuckReader {
	return &pcmDuckReader{r: r, gain: 1}
}

func (d *pcmDuckReader) Read(p []byte) (int, error) {
	if len(p) < 2 {
		return d.r.Read(p)
	}
	total := 0
	if d.hasCarry {
		p[0] = d.carry
		d.hasCarry = false
		total = 1
	}
	n, err := d.r.Read(p[total:])
	total += n
	if total == 0 {
		return 0, err
	}
	if total == 1 {
		d.carry = p[0]
		d.hasCarry = true
		return 0, err
	}
	if total%2 == 1 {
		d.carry = p[total-1]
		d.hasCarry = true
		total--
	}
	target := 1.0
	if duckActive.Load() {
		target = duckGain
	}
	for i := 0; i+1 < total; i += 2 {
		switch {
		case d.gain < target:
			d.gain = min(target, d.gain+duckRampStep)
		case d.gain > target:
			d.gain = max(target, d.gain-duckRampStep)
		}
		v := int32(int16(binary.LittleEndian.Uint16(p[i:])))
		scaled := int32(float64(v) * d.gain)
		if scaled > 32767 {
			scaled = 32767
		} else if scaled < -32768 {
			scaled = -32768
		}
		binary.LittleEndian.PutUint16(p[i:], uint16(int16(scaled)))
	}
	return total, err
}
