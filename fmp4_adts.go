package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Some audio stores publish replacement recordings as fragmented MP4 (fMP4)
// with AAC audio (issue #3). The GStreamer build in station firmware fails to
// decode them with "no decoder produced PCM", while the same AAC access units
// wrapped in ADTS decode fine. Convert such recordings in place before they
// reach Luna's decoder. Everything else is left untouched.

type mp4Box struct {
	start int // offset of the box header in the file
	size  int // total box size, including the header
	hdr   int // header size: 8, or 16 for large-size boxes
	typ   string
}

func (b mp4Box) bodyStart() int { return b.start + b.hdr }
func (b mp4Box) end() int       { return b.start + b.size }

func listBoxes(data []byte, start, end int) ([]mp4Box, error) {
	if start < 0 || end > len(data) || start > end {
		return nil, fmt.Errorf("invalid box range %d..%d", start, end)
	}
	var boxes []mp4Box
	for off := start; off < end; {
		if end-off < 8 {
			return nil, fmt.Errorf("truncated box header at %d", off)
		}
		size := int(binary.BigEndian.Uint32(data[off:]))
		typ := string(data[off+4 : off+8])
		hdr := 8
		if size == 1 {
			if end-off < 16 {
				return nil, fmt.Errorf("truncated large box header at %d", off)
			}
			size64 := binary.BigEndian.Uint64(data[off+8:])
			if size64 > uint64(end-off) {
				return nil, fmt.Errorf("box %q at %d is larger than its parent", typ, off)
			}
			size, hdr = int(size64), 16
		} else if size == 0 {
			size = end - off
		}
		if size < hdr || size > end-off {
			return nil, fmt.Errorf("invalid size %d for box %q at %d", size, typ, off)
		}
		boxes = append(boxes, mp4Box{start: off, size: size, hdr: hdr, typ: typ})
		off += size
	}
	return boxes, nil
}

func boxChildren(data []byte, b mp4Box) ([]mp4Box, error) {
	return listBoxes(data, b.bodyStart(), b.end())
}

func findBox(boxes []mp4Box, typ string) *mp4Box {
	for i := range boxes {
		if boxes[i].typ == typ {
			return &boxes[i]
		}
	}
	return nil
}

func trackIDFromTkhd(body []byte) (uint32, bool) {
	if len(body) < 4 {
		return 0, false
	}
	off := 4
	if body[0] == 1 {
		off += 16
	} else {
		off += 8
	}
	if len(body) < off+4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(body[off:]), true
}

func isSoundHandler(body []byte) bool {
	return len(body) >= 12 && string(body[8:12]) == "soun"
}

// descriptorLength reads an ISO/IEC 14496-1 descriptor length (up to four
// bytes of 7 bits with a continuation bit). ffmpeg encodes even small lengths
// in all four bytes (80 80 80 22), so the loop must accept that form.
func descriptorLength(d []byte, i int) (n, next int, ok bool) {
	for j := 0; j < 4 && i < len(d); j++ {
		b := d[i]
		i++
		n = n<<7 | int(b&0x7f)
		if b&0x80 == 0 {
			return n, i, true
		}
	}
	return 0, i, false
}

func findAudioSpecificConfig(d []byte) ([]byte, bool) {
	for i := 0; i < len(d); {
		tag := d[i]
		n, next, ok := descriptorLength(d, i+1)
		if !ok || n < 0 || next+n > len(d) {
			return nil, false
		}
		payload := d[next : next+n]
		switch tag {
		case 0x05: // DecoderSpecificInfo: AudioSpecificConfig
			if len(payload) >= 2 {
				return payload, true
			}
		case 0x03: // ES_Descriptor
			if len(payload) >= 3 {
				flags := payload[2]
				j := 3
				if flags&0x80 != 0 {
					j += 2
				}
				if flags&0x40 != 0 {
					if j >= len(payload) {
						break
					}
					j += 1 + int(payload[j])
				}
				if flags&0x20 != 0 {
					j += 2
				}
				if j <= len(payload) {
					if asc, ok := findAudioSpecificConfig(payload[j:]); ok {
						return asc, true
					}
				}
			}
		case 0x04: // DecoderConfigDescriptor
			if len(payload) >= 13 {
				if asc, ok := findAudioSpecificConfig(payload[13:]); ok {
					return asc, true
				}
			}
		}
		i = next + n
	}
	return nil, false
}

func audioSpecificConfigFromStsd(data []byte, stsd mp4Box) ([]byte, bool) {
	entries, err := listBoxes(data, stsd.bodyStart()+8, stsd.end())
	if err != nil {
		return nil, false
	}
	for _, e := range entries {
		if e.typ != "mp4a" || e.size < e.hdr+28 {
			continue
		}
		// AudioSampleEntry fixed fields are 28 bytes (ISO 14496-12); child
		// boxes such as esds follow them.
		children, err := listBoxes(data, e.bodyStart()+28, e.end())
		if err != nil {
			continue
		}
		for _, c := range children {
			if c.typ != "esds" {
				continue
			}
			body := data[c.bodyStart():c.end()]
			if len(body) < 4 {
				continue
			}
			if asc, ok := findAudioSpecificConfig(body[4:]); ok {
				return asc, true
			}
		}
	}
	return nil, false
}

func audioConfigFromMoov(data []byte, moov mp4Box) (uint32, []byte, error) {
	children, err := boxChildren(data, moov)
	if err != nil {
		return 0, nil, err
	}
	for _, trak := range children {
		if trak.typ != "trak" {
			continue
		}
		tc, err := boxChildren(data, trak)
		if err != nil {
			continue
		}
		tk := findBox(tc, "tkhd")
		mdia := findBox(tc, "mdia")
		if tk == nil || mdia == nil {
			continue
		}
		id, ok := trackIDFromTkhd(data[tk.bodyStart():tk.end()])
		if !ok {
			continue
		}
		mc, err := boxChildren(data, *mdia)
		if err != nil {
			continue
		}
		hdlr := findBox(mc, "hdlr")
		if hdlr == nil || !isSoundHandler(data[hdlr.bodyStart():hdlr.end()]) {
			continue
		}
		minf := findBox(mc, "minf")
		if minf == nil {
			continue
		}
		minfChildren, err := boxChildren(data, *minf)
		if err != nil {
			continue
		}
		stbl := findBox(minfChildren, "stbl")
		if stbl == nil {
			continue
		}
		stblChildren, err := boxChildren(data, *stbl)
		if err != nil {
			continue
		}
		stsd := findBox(stblChildren, "stsd")
		if stsd == nil {
			continue
		}
		if asc, ok := audioSpecificConfigFromStsd(data, *stsd); ok {
			return id, asc, nil
		}
	}
	return 0, nil, errors.New("no AAC audio track in moov")
}

type bitReader struct {
	data []byte
	pos  int // bit offset
}

func (b *bitReader) bits(n int) (int, error) {
	v := 0
	for i := 0; i < n; i++ {
		bytePos := b.pos >> 3
		if bytePos >= len(b.data) {
			return 0, io.ErrUnexpectedEOF
		}
		bit := (b.data[bytePos] >> uint(7-b.pos&7)) & 1
		v = v<<1 | int(bit)
		b.pos++
	}
	return v, nil
}

type aacADTSConfig struct {
	profile   int // ADTS profile = audioObjectType - 1 (1 = AAC-LC)
	freqIndex int // MPEG-4 sampling frequency index
	channels  int // channel configuration from AudioSpecificConfig
}

func parseAudioSpecificConfig(asc []byte) (aacADTSConfig, error) {
	br := bitReader{data: asc}
	aot, err := br.bits(5)
	if err != nil {
		return aacADTSConfig{}, err
	}
	if aot == 31 {
		more, err := br.bits(6)
		if err != nil {
			return aacADTSConfig{}, err
		}
		aot = 32 + more
	}
	if aot < 1 || aot > 4 {
		return aacADTSConfig{}, fmt.Errorf("unsupported AAC object type %d", aot)
	}
	freqIndex, err := br.bits(4)
	if err != nil {
		return aacADTSConfig{}, err
	}
	if freqIndex > 12 {
		return aacADTSConfig{}, fmt.Errorf("explicit AAC sampling frequency is unsupported")
	}
	channels, err := br.bits(4)
	if err != nil {
		return aacADTSConfig{}, err
	}
	if channels < 1 || channels > 7 {
		return aacADTSConfig{}, fmt.Errorf("unsupported AAC channel configuration %d", channels)
	}
	return aacADTSConfig{profile: aot - 1, freqIndex: freqIndex, channels: channels}, nil
}

func adtsFrame(cfg aacADTSConfig, payload []byte) ([]byte, error) {
	length := 7 + len(payload)
	if length > 0x1fff {
		return nil, fmt.Errorf("AAC frame too large for ADTS: %d bytes", length)
	}
	header := [7]byte{
		0xff,
		0xf1, // MPEG-4, layer 0, no CRC
		byte(cfg.profile<<6 | cfg.freqIndex<<2 | (cfg.channels>>2)&1),
		byte((cfg.channels&3)<<6 | (length>>11)&3),
		byte(length >> 3),
		byte((length&7)<<5 | 0x1f),
		0xfc,
	}
	frame := make([]byte, 0, length)
	frame = append(frame, header[:]...)
	frame = append(frame, payload...)
	return frame, nil
}

// fragmentedMP4ToADTS converts the AAC access units of a fragmented MP4 into
// an ADTS elementary stream. converted is false when data is not fragmented
// MP4 at all, so regular MP3 and non-fragmented MP4 recordings keep their
// existing path untouched.
func fragmentedMP4ToADTS(data []byte) (out []byte, converted bool, err error) {
	if len(data) < 8 || (string(data[4:8]) != "ftyp" && string(data[4:8]) != "styp") {
		return nil, false, nil
	}
	top, err := listBoxes(data, 0, len(data))
	if err != nil {
		return nil, false, err
	}
	moov := findBox(top, "moov")
	hasMoof := false
	for _, b := range top {
		if b.typ == "moof" {
			hasMoof = true
			break
		}
	}
	if !hasMoof {
		return nil, false, nil
	}
	if moov == nil {
		return nil, false, errors.New("fragmented MP4 has no moov box")
	}
	trackID, asc, err := audioConfigFromMoov(data, *moov)
	if err != nil {
		return nil, false, err
	}
	cfg, err := parseAudioSpecificConfig(asc)
	if err != nil {
		return nil, false, err
	}

	var buf bytes.Buffer
	buf.Grow(len(data) + 8192)
	samples := 0
	for _, mb := range top {
		if mb.typ != "moof" {
			continue
		}
		children, err := boxChildren(data, mb)
		if err != nil {
			return nil, false, err
		}
		for _, traf := range children {
			if traf.typ != "traf" {
				continue
			}
			tc, err := boxChildren(data, traf)
			if err != nil {
				return nil, false, err
			}
			tfhd := findBox(tc, "tfhd")
			if tfhd == nil {
				continue
			}
			body := data[tfhd.bodyStart():tfhd.end()]
			if len(body) < 8 {
				return nil, false, errors.New("short tfhd box")
			}
			flags := binary.BigEndian.Uint32(body[:4]) & 0xffffff
			track := binary.BigEndian.Uint32(body[4:8])
			if track != trackID {
				continue
			}
			pos := 8
			base := mb.start // default-base-is-moof (0x020000) or fallback
			if flags&0x000001 != 0 {
				if len(body) < pos+8 {
					return nil, false, errors.New("short tfhd base offset")
				}
				base = int(binary.BigEndian.Uint64(body[pos:]))
				pos += 8
			}
			if flags&0x000002 != 0 {
				pos += 4
			}
			if flags&0x000008 != 0 {
				pos += 4
			}
			var defaultSize uint32
			if flags&0x000010 != 0 {
				if len(body) < pos+4 {
					return nil, false, errors.New("short tfhd default size")
				}
				defaultSize = binary.BigEndian.Uint32(body[pos:])
				pos += 4
			}
			if flags&0x000020 != 0 {
				pos += 4
			}

			cursor := 0
			cursorSet := false
			for _, trun := range tc {
				if trun.typ != "trun" {
					continue
				}
				tb := data[trun.bodyStart():trun.end()]
				if len(tb) < 8 {
					return nil, false, errors.New("short trun box")
				}
				tflags := binary.BigEndian.Uint32(tb[:4]) & 0xffffff
				count := binary.BigEndian.Uint32(tb[4:8])
				p := 8
				if tflags&0x000001 != 0 {
					if len(tb) < p+4 {
						return nil, false, errors.New("short trun data offset")
					}
					cursor = base + int(int32(binary.BigEndian.Uint32(tb[p:])))
					cursorSet = true
					p += 4
				}
				if tflags&0x000004 != 0 {
					p += 4
				}
				if !cursorSet {
					return nil, false, errors.New("trun without data offset")
				}
				for s := uint32(0); s < count; s++ {
					if tflags&0x000100 != 0 { // sample duration
						p += 4
					}
					var size uint32
					if tflags&0x000200 != 0 { // sample size
						if len(tb) < p+4 {
							return nil, false, errors.New("short trun sample entry")
						}
						size = binary.BigEndian.Uint32(tb[p:])
						p += 4
					} else {
						size = defaultSize
					}
					if tflags&0x000400 != 0 { // sample flags
						p += 4
					}
					if tflags&0x000800 != 0 { // composition time offset
						p += 4
					}
					if size == 0 {
						return nil, false, errors.New("zero-sized AAC sample")
					}
					if cursor < 0 || cursor+int(size) > len(data) {
						return nil, false, errors.New("AAC sample data out of range")
					}
					frame, err := adtsFrame(cfg, data[cursor:cursor+int(size)])
					if err != nil {
						return nil, false, err
					}
					buf.Write(frame)
					cursor += int(size)
					samples++
				}
			}
		}
	}
	if samples == 0 {
		return nil, false, errors.New("fragmented MP4 has no audio samples")
	}
	return buf.Bytes(), true, nil
}

// convertFragmentedRecording normalizes a downloaded temporary recording in
// place. It reports whether the file was rewritten; recordings that are not
// fragmented MP4, or that cannot be converted, are left as they were so
// playback can still try Luna's decoder directly.
func convertFragmentedRecording(f *os.File) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() < 8 || info.Size() > 32<<20 {
		return false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	out, converted, err := fragmentedMP4ToADTS(data)
	if err != nil {
		_, _ = f.Seek(0, io.SeekStart)
		return false, err
	}
	if !converted {
		_, _ = f.Seek(0, io.SeekStart)
		return false, nil
	}
	if err := f.Truncate(0); err != nil {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	if _, err := f.Write(out); err != nil {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return true, nil
}
