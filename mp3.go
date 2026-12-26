package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// A complete Layer III frame walk is much cheaper than decoding several minutes
// of PCM on a station. Unsupported containers still use the full decoder check.
var mpeg1Rates = [...]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
var mpeg2Rates = [...]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
var errUnsupported = errors.New("no supported MP3 framing")

func mp3Duration(data []byte) (time.Duration, error) {
	if len(data) >= 10 && string(data[:3]) == "ID3" {
		n := 0
		for _, v := range data[6:10] {
			if v >= 128 {
				return 0, errUnsupported
			}
			n = n*128 + int(v)
		}
		n += 10
		if data[3] == 4 && data[5]&16 != 0 {
			n += 10
		}
		if n > len(data) {
			return 0, fmt.Errorf("truncated ID3 tag")
		}
		data = data[n:]
	}
	if len(data) >= 128 && string(data[len(data)-128:len(data)-125]) == "TAG" {
		data = data[:len(data)-128]
	}
	var samples int64
	var rate, frames, declared int
	for len(data) > 0 {
		if len(data) < 4 || data[0] != 255 || data[1]&0xe6 != 0xe2 {
			return 0, errUnsupported
		}
		v := (data[1] >> 3) & 3
		ri := (data[2] >> 2) & 3
		if v == 1 || ri == 3 {
			return 0, errUnsupported
		}
		hz := [3]int{44100, 48000, 32000}[ri]
		bitrate := mpeg1Rates[data[2]>>4]
		per := 1152
		if v != 3 {
			per = 576
			hz /= 2
			bitrate = mpeg2Rates[data[2]>>4]
			if v == 0 {
				hz /= 2
			}
		}
		if bitrate == 0 || (rate != 0 && hz != rate) {
			return 0, errUnsupported
		}
		rate = hz
		size := per/8*1000*bitrate/hz + int(data[2]>>1&1)
		if size > len(data) {
			return 0, fmt.Errorf("truncated MP3 frame")
		}
		if frames == 0 { // Xing/Info may advertise the number of frames excluding the tag frame.
			side := 32
			if data[3]>>6 == 3 {
				side = 17
			}
			if v != 3 {
				side = 17
				if data[3]>>6 == 3 {
					side = 9
				}
			}
			pos := 4 + side
			if data[1]&1 == 0 {
				pos += 2
			}
			if pos+12 <= size && (bytes.Equal(data[pos:pos+4], []byte("Xing")) || bytes.Equal(data[pos:pos+4], []byte("Info"))) && binary.BigEndian.Uint32(data[pos+4:])&1 != 0 {
				declared = int(binary.BigEndian.Uint32(data[pos+8:]))
			}
		}
		samples += int64(per)
		frames++
		data = data[size:]
	}
	if frames < 3 {
		return 0, errUnsupported
	}
	if declared != 0 && declared != frames && declared != frames-1 {
		return 0, fmt.Errorf("incomplete MP3 frame sequence")
	}
	return time.Duration(samples) * time.Second / time.Duration(rate), nil
}
func recordingDuration(f *os.File) (time.Duration, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 || info.Size() > 32<<20 {
		return 0, fmt.Errorf("invalid recording size")
	}
	data, err := unix.Mmap(int(f.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return 0, errUnsupported
	}
	defer unix.Munmap(data)
	duration, err := mp3Duration(data)
	if !errors.Is(err, errUnsupported) {
		return duration, err
	}
	return adtsDuration(data)
}

// mp3RecordingDuration accepts only MPEG audio, so Station 2's native MP3
// renderer is not selected for converted ADTS recordings.
func mp3RecordingDuration(f *os.File) (time.Duration, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 || info.Size() > 32<<20 {
		return 0, fmt.Errorf("invalid recording size")
	}
	data, err := unix.Mmap(int(f.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return 0, errUnsupported
	}
	defer unix.Munmap(data)
	return mp3Duration(data)
}
