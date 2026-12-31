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
	return scanMP3(data, 0)
}

// total == 0 validates a complete file. For a prefix, total is the HTTP
// length (-1 if unavailable); never treat a partial last frame as an EOF.
func scanMP3(data []byte, total int64) (time.Duration, error) {
	return scanMP3Window(data, total, 16)
}

func scanMP3Window(data []byte, total, minimumSeconds int64) (time.Duration, error) {
	prefix := total != 0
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
		if prefix && total > 0 {
			total -= int64(n)
			if total <= int64(len(data)) {
				return 0, errUnsupported
			}
		}
	}
	if !prefix && len(data) >= 128 && string(data[len(data)-128:len(data)-125]) == "TAG" {
		data = data[:len(data)-128]
	}
	var samples int64
	var rate, frames, declared int
	var bitrateKbps int
	var variable bool
	for len(data) > 0 {
		if prefix && len(data) < 4 {
			break
		}
		if len(data) < 4 || data[0] != 255 || data[1]&0xe6 != 0xe2 {
			return 0, errUnsupported
		}
		v := (data[1] >> 3) & 3
		ri := (data[2] >> 2) & 3
		if v == 1 || ri == 3 || (prefix && v != 3) {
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
			if prefix {
				break
			}
			return 0, fmt.Errorf("truncated MP3 frame")
		}
		if frames == 0 {
			bitrateKbps = bitrate
		} else if bitrateKbps != bitrate {
			variable = true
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
				if prefix {
					if declared < 1 || declared > 50000 || pos+16 > size || binary.BigEndian.Uint32(data[pos+4:])&2 == 0 {
						return 0, errUnsupported
					}
					audioBytes := int64(binary.BigEndian.Uint32(data[pos+12:]))
					if audioBytes <= int64(len(data)) || audioBytes > 32<<20 ||
						(total >= 0 && total != audioBytes && total != audioBytes+128) {
						return 0, errUnsupported
					}
				}
			}
		}
		samples += int64(per)
		frames++
		data = data[size:]
	}
	if frames < 3 {
		return 0, errUnsupported
	}
	if prefix {
		if samples < int64(rate)*minimumSeconds {
			return 0, errUnsupported
		}
		if declared > frames {
			return time.Duration(declared+1) * 1152 * time.Second / time.Duration(rate), nil
		}
		if declared != 0 || variable || total <= 0 || total > 32<<20 {
			return 0, errUnsupported
		}
		return time.Duration(total) * 8 * time.Second / time.Duration(bitrateKbps*1000), nil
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
	return mp3Duration(data)
}
