package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Some audio stores publish replacement recordings as fragmented MP4 (fMP4)
// with AAC audio (issue #3). The GStreamer build in station firmware fails to
// decode them with "no decoder produced PCM", while the same AAC access units
// wrapped in ADTS decode fine. Convert such recordings to an ADTS temp file
// before they reach Luna's decoder. Everything else is left untouched.
//
// Station memory is limited (Yandex Mini 2 has 244 MB total, and playback
// already uses most of it), so conversion must stream: only moov/moof metadata
// is read into memory, while sample payloads are copied in small chunks into a
// new temp file. Keeping both the whole input and output in the plugin heap
// triggers the OOM killer on the station.

const maxMetadataBox = 1 << 20

type mp4Box struct {
	start int // offset of the box header in the data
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

func readBoxAt(r io.ReaderAt, off, end int64) (mp4Box, error) {
	if end-off < 8 {
		return mp4Box{}, fmt.Errorf("truncated box header at %d", off)
	}
	var head [16]byte
	if _, err := r.ReadAt(head[:8], off); err != nil {
		return mp4Box{}, err
	}
	size32 := binary.BigEndian.Uint32(head[:4])
	typ := string(head[4:8])
	hdr := int64(8)
	size := int64(size32)
	if size32 == 1 {
		if end-off < 16 {
			return mp4Box{}, fmt.Errorf("truncated large box header at %d", off)
		}
		if _, err := r.ReadAt(head[8:16], off+8); err != nil {
			return mp4Box{}, err
		}
		size = int64(binary.BigEndian.Uint64(head[8:16]))
		hdr = 16
	} else if size32 == 0 {
		size = end - off
	}
	if size < hdr || size > end-off {
		return mp4Box{}, fmt.Errorf("invalid size %d for box %q at %d", size, typ, off)
	}
	return mp4Box{start: int(off), size: int(size), hdr: int(hdr), typ: typ}, nil
}

func scanFileBoxes(r io.ReaderAt, size int64) ([]mp4Box, error) {
	var boxes []mp4Box
	for off := int64(0); off < size; {
		b, err := readBoxAt(r, off, size)
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, b)
		off += int64(b.size)
	}
	return boxes, nil
}

// readBoxBytes loads a metadata box (moov/moof) into memory. Metadata boxes
// are tiny compared to the media payload; refuse unreasonably large ones
// instead of risking the station's memory.
func readBoxBytes(r io.ReaderAt, b mp4Box) ([]byte, error) {
	if b.size > maxMetadataBox {
		return nil, fmt.Errorf("metadata box %q is too large: %d bytes", b.typ, b.size)
	}
	buf := make([]byte, b.size)
	if _, err := io.ReadFull(io.NewSectionReader(r, int64(b.start), int64(b.size)), buf); err != nil {
		return nil, err
	}
	return buf, nil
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
		bit := (b.data[bytePos] >> uint(7-(b.pos&7))) & 1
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

func adtsHeader(cfg aacADTSConfig, payloadLen int) ([7]byte, error) {
	length := 7 + payloadLen
	if length > 0x1fff {
		return [7]byte{}, fmt.Errorf("AAC frame too large for ADTS: %d bytes", length)
	}
	return [7]byte{
		0xff,
		0xf1, // MPEG-4, layer 0, no CRC
		byte(cfg.profile<<6 | cfg.freqIndex<<2 | (cfg.channels>>2)&1),
		byte((cfg.channels&3)<<6 | (length>>11)&3),
		byte(length >> 3),
		byte((length&7)<<5 | 0x1f),
		0xfc,
	}, nil
}

func adtsFrame(cfg aacADTSConfig, payload []byte) ([]byte, error) {
	header, err := adtsHeader(cfg, len(payload))
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, 7+len(payload))
	frame = append(frame, header[:]...)
	frame = append(frame, payload...)
	return frame, nil
}

var adtsSampleRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// adtsDuration walks ADTS frame headers to compute the exact duration without
// decoding the recording. The station takes tens of seconds to decode a
// multi-minute AAC recording through luna decode, so a converted replacement
// must be measured from its headers just like MP3.
func adtsDuration(data []byte) (time.Duration, error) {
	var samples int64
	var rate int
	frames := 0
	for off := 0; off < len(data); {
		if len(data)-off < 7 {
			return 0, fmt.Errorf("truncated ADTS frame")
		}
		h := data[off:]
		if h[0] != 0xff || h[1]&0xf6 != 0xf0 {
			if frames == 0 {
				return 0, errUnsupported
			}
			return 0, fmt.Errorf("invalid ADTS syncword")
		}
		profile := int(h[2] >> 6)
		freqIndex := int(h[2] >> 2 & 0x0f)
		if profile != 1 || freqIndex > 12 { // fixed 1024 samples/frame up to AAC-LC only
			return 0, errUnsupported
		}
		hz := adtsSampleRates[freqIndex]
		if rate != 0 && hz != rate {
			return 0, errUnsupported
		}
		rate = hz
		blocks := int(h[6]&0x03) + 1
		frameLen := int(h[3]&0x03)<<11 | int(h[4])<<3 | int(h[5])>>5
		headerLen := 7
		if h[1]&0x01 == 0 { // protection_absent == 0: 2-byte CRC follows the header
			headerLen = 9
		}
		if frameLen < headerLen || frameLen > len(data)-off {
			if frames == 0 {
				return 0, errUnsupported
			}
			return 0, fmt.Errorf("invalid ADTS frame length")
		}
		samples += int64(1024 * blocks)
		frames++
		off += frameLen
	}
	if frames == 0 {
		return 0, errUnsupported
	}
	return time.Duration(samples) * time.Second / time.Duration(rate), nil
}

// copyRange streams n bytes at off from src into dst using buf, keeping the
// peak memory at buf's size instead of materializing the sample payload.
func copyRange(dst io.Writer, src io.ReaderAt, off, n int64, buf []byte) error {
	sr := io.NewSectionReader(src, off, n)
	for {
		nr, rerr := sr.Read(buf)
		if nr > 0 {
			if _, werr := dst.Write(buf[:nr]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// convertFragmentedMP4 streams the AAC access units of a fragmented MP4 into
// an ADTS elementary stream written to dst. converted is false when src is
// not fragmented MP4 at all, so regular MP3 and non-fragmented MP4 recordings
// keep their existing path untouched.
func convertFragmentedMP4(src io.ReaderAt, size int64, dst io.Writer) (converted bool, err error) {
	if size < 8 {
		return false, nil
	}
	var head [8]byte
	if _, err := src.ReadAt(head[:], 0); err != nil {
		return false, err
	}
	if string(head[4:8]) != "ftyp" && string(head[4:8]) != "styp" {
		return false, nil
	}
	top, err := scanFileBoxes(src, size)
	if err != nil {
		return false, err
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
		return false, nil
	}
	if moov == nil {
		return false, errors.New("fragmented MP4 has no moov box")
	}
	moovData, err := readBoxBytes(src, *moov)
	if err != nil {
		return false, err
	}
	trackID, asc, err := audioConfigFromMoov(moovData, mp4Box{start: 0, size: len(moovData), hdr: moov.hdr, typ: "moov"})
	if err != nil {
		return false, err
	}
	cfg, err := parseAudioSpecificConfig(asc)
	if err != nil {
		return false, err
	}

	buf := make([]byte, 32<<10)
	samples := 0
	for _, fb := range top {
		if fb.typ != "moof" {
			continue
		}
		moofData, err := readBoxBytes(src, fb)
		if err != nil {
			return false, err
		}
		mb := mp4Box{start: 0, size: len(moofData), hdr: fb.hdr, typ: "moof"}
		children, err := boxChildren(moofData, mb)
		if err != nil {
			return false, err
		}
		for _, traf := range children {
			if traf.typ != "traf" {
				continue
			}
			tc, err := boxChildren(moofData, traf)
			if err != nil {
				return false, err
			}
			tfhd := findBox(tc, "tfhd")
			if tfhd == nil {
				continue
			}
			body := moofData[tfhd.bodyStart():tfhd.end()]
			if len(body) < 8 {
				return false, errors.New("short tfhd box")
			}
			flags := binary.BigEndian.Uint32(body[:4]) & 0xffffff
			track := binary.BigEndian.Uint32(body[4:8])
			if track != trackID {
				continue
			}
			pos := 8
			var base int64 // relative to the enclosing moof
			if flags&0x000001 != 0 {
				if len(body) < pos+8 {
					return false, errors.New("short tfhd base offset")
				}
				base = int64(binary.BigEndian.Uint64(body[pos:])) - int64(fb.start)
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
					return false, errors.New("short tfhd default size")
				}
				defaultSize = binary.BigEndian.Uint32(body[pos:])
				pos += 4
			}
			if flags&0x000020 != 0 {
				pos += 4
			}
			if pos > len(body) {
				return false, errors.New("short tfhd box")
			}

			cursor := int64(0)
			cursorSet := false
			for _, trun := range tc {
				if trun.typ != "trun" {
					continue
				}
				tb := moofData[trun.bodyStart():trun.end()]
				if len(tb) < 8 {
					return false, errors.New("short trun box")
				}
				tflags := binary.BigEndian.Uint32(tb[:4]) & 0xffffff
				count := binary.BigEndian.Uint32(tb[4:8])
				p := 8
				if tflags&0x000001 != 0 {
					if len(tb) < p+4 {
						return false, errors.New("short trun data offset")
					}
					cursor = base + int64(int32(binary.BigEndian.Uint32(tb[p:])))
					cursorSet = true
					p += 4
				}
				if tflags&0x000004 != 0 {
					p += 4
				}
				if !cursorSet {
					return false, errors.New("trun without data offset")
				}
				if p > len(tb) {
					return false, errors.New("short trun box")
				}
				for s := uint32(0); s < count; s++ {
					if tflags&0x000100 != 0 { // sample duration
						if len(tb) < p+4 {
							return false, errors.New("short trun sample entry")
						}
						p += 4
					}
					var sampleSize uint32
					if tflags&0x000200 != 0 { // sample size
						if len(tb) < p+4 {
							return false, errors.New("short trun sample entry")
						}
						sampleSize = binary.BigEndian.Uint32(tb[p:])
						p += 4
					} else {
						sampleSize = defaultSize
					}
					if tflags&0x000400 != 0 { // sample flags
						if len(tb) < p+4 {
							return false, errors.New("short trun sample entry")
						}
						p += 4
					}
					if tflags&0x000800 != 0 { // composition time offset
						if len(tb) < p+4 {
							return false, errors.New("short trun sample entry")
						}
						p += 4
					}
					if sampleSize == 0 {
						return false, errors.New("zero-sized AAC sample")
					}
					if cursor < 0 || cursor > size-int64(fb.start) || int64(sampleSize) > size-int64(fb.start)-cursor {
						return false, errors.New("AAC sample data out of range")
					}
					header, err := adtsHeader(cfg, int(sampleSize))
					if err != nil {
						return false, err
					}
					if _, err := dst.Write(header[:]); err != nil {
						return false, err
					}
					if err := copyRange(dst, src, int64(fb.start)+cursor, int64(sampleSize), buf); err != nil {
						return false, err
					}
					cursor += int64(sampleSize)
					samples++
				}
			}
		}
	}
	if samples == 0 {
		return false, errors.New("fragmented MP4 has no audio samples")
	}
	return true, nil
}

// fragmentedMP4ToADTS is the in-memory entry point used by tests.
func fragmentedMP4ToADTS(data []byte) (out []byte, converted bool, err error) {
	var buf bytes.Buffer
	converted, err = convertFragmentedMP4(bytes.NewReader(data), int64(len(data)), &buf)
	if err != nil || !converted {
		return nil, converted, err
	}
	return buf.Bytes(), true, nil
}

// convertFragmentedRecording normalizes a downloaded temporary recording by
// streaming it into a new unlinked ADTS temp file. The returned file is
// positioned at offset 0. Non-fragmented MP4 and MP3 recordings are returned
// unchanged, and on conversion failure the original file is also returned so
// playback can still try Luna's decoder directly.
func convertFragmentedRecording(f *os.File) (out *os.File, converted bool, err error) {
	info, err := f.Stat()
	if err != nil {
		return f, false, err
	}
	if info.Size() < 8 || info.Size() > 32<<20 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return f, false, err
		}
		return f, false, nil
	}
	tmp, err := os.CreateTemp("", "music-light-*.adts")
	if err != nil {
		return f, false, err
	}
	// Unlink immediately on Unix so no audio cache can persist if Luna kills
	// the plugin mid-conversion. Windows keeps an open file locked until close;
	// there this simply fails and the temp file is removed in the error path.
	_ = os.Remove(tmp.Name())
	bw := bufio.NewWriterSize(tmp, 32<<10)
	converted, err = convertFragmentedMP4(f, info.Size(), bw)
	if err == nil && converted {
		err = bw.Flush()
	}
	if err != nil || !converted {
		tmp.Close()
		if _, serr := f.Seek(0, io.SeekStart); err == nil {
			err = serr
		}
		return f, false, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		return f, false, err
	}
	return tmp, true, nil
}
