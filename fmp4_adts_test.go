package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testBox(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	b := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	copy(b[4:], typ)
	copy(b[8:], body)
	return b
}

func testFullBox(typ string, version byte, flags uint32, payload ...[]byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return testBox(typ, append([][]byte{head}, payload...)...)
}

func testDescriptor(tag byte, payload []byte) []byte {
	return append([]byte{tag, byte(len(payload))}, payload...)
}

func testUint32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// syntheticFragmentedMP4 builds a minimal fMP4 with AAC-LC 44.1 kHz stereo
// config (AudioSpecificConfig 12 10) and one moof/mdat pair per supplied
// sample set.
func syntheticFragmentedMP4(fragments [][][]byte) []byte {
	asc := []byte{0x12, 0x10}
	decoderConfig := append(make([]byte, 13), testDescriptor(0x05, asc)...)
	esDesc := append([]byte{0x00, 0x01, 0x00}, testDescriptor(0x04, decoderConfig)...)
	esds := testFullBox("esds", 0, 0, testDescriptor(0x03, esDesc))

	mp4aFixed := make([]byte, 28)
	binary.BigEndian.PutUint16(mp4aFixed[8:], 2)   // channel count
	binary.BigEndian.PutUint16(mp4aFixed[10:], 16) // sample size
	binary.BigEndian.PutUint32(mp4aFixed[16:], 44100<<16)
	mp4a := testBox("mp4a", mp4aFixed, esds)
	stsd := testFullBox("stsd", 0, 0, testUint32(1), mp4a)
	stbl := testBox("stbl", stsd)
	minf := testBox("minf", stbl)
	hdlr := testFullBox("hdlr", 0, 0, testUint32(0), []byte("soun"), make([]byte, 12))
	mdia := testBox("mdia", hdlr, minf)
	// tkhd v0: version/flags, creation, modification, track ID = 1.
	tkhd := testBox("tkhd", []byte{0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
	moov := testBox("moov", testBox("trak", tkhd, mdia))

	out := testBox("ftyp", []byte("iso5"), []byte{0, 0, 0, 0})
	out = append(out, moov...)

	for _, samples := range fragments {
		var mdatPayload []byte
		for _, s := range samples {
			mdatPayload = append(mdatPayload, s...)
		}
		mdat := testBox("mdat", mdatPayload)

		tfhd := testFullBox("tfhd", 0, 0x020038,
			testUint32(1),          // track ID
			testUint32(1024),       // default sample duration
			testUint32(0),          // default sample size
			testUint32(0x02000000), // default sample flags
		)
		makeTrun := func(dataOffset uint32) []byte {
			parts := [][]byte{testUint32(uint32(len(samples))), testUint32(dataOffset)}
			for _, s := range samples {
				parts = append(parts, testUint32(uint32(len(s))))
			}
			return testFullBox("trun", 0, 0x000201, parts...)
		}
		makeMoof := func(dataOffset uint32) []byte {
			return testBox("moof", testBox("traf", tfhd, makeTrun(dataOffset)))
		}
		moof := makeMoof(0)
		moof = makeMoof(uint32(len(moof) + 8)) // mdat payload follows the 8-byte mdat header
		out = append(out, moof...)
		out = append(out, mdat...)
	}
	return out
}

func TestFragmentedMP4ToADTS(t *testing.T) {
	first := []byte("abcde")
	second := []byte("0123456789")
	data := syntheticFragmentedMP4([][][]byte{{first}, {second}})

	out, converted, err := fragmentedMP4ToADTS(data)
	if err != nil {
		t.Fatalf("fragmentedMP4ToADTS: %v", err)
	}
	if !converted {
		t.Fatal("fragmented MP4 was not recognized")
	}

	// ADTS headers for AAC-LC, 44.1 kHz, stereo (profile 1, freq index 4,
	// channel config 2): frame lengths are 7+5=12 and 7+10=17.
	want := []byte{0xff, 0xf1, 0x50, 0x80, 0x01, 0x9f, 0xfc}
	want = append(want, first...)
	want = append(want, 0xff, 0xf1, 0x50, 0x80, 0x02, 0x3f, 0xfc)
	want = append(want, second...)
	if !bytes.Equal(out, want) {
		t.Fatalf("ADTS output mismatch:\n got %x\nwant %x", out, want)
	}
}

func TestFragmentedMP4ToADTSSkipsRegularAudio(t *testing.T) {
	plainMP3 := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), make([]byte, 64)...)
	if out, converted, err := fragmentedMP4ToADTS(plainMP3); err != nil || converted || out != nil {
		t.Fatalf("plain MP3: out=%x converted=%v err=%v", out, converted, err)
	}
	// ftyp + moov without moof is an ordinary (non-fragmented) MP4.
	nonFragmented := testBox("ftyp", []byte("isom"), []byte{0, 0, 0, 0})
	nonFragmented = append(nonFragmented, testBox("moov")...)
	if out, converted, err := fragmentedMP4ToADTS(nonFragmented); err != nil || converted || out != nil {
		t.Fatalf("non-fragmented MP4: out=%x converted=%v err=%v", out, converted, err)
	}
}

func TestParseAudioSpecificConfig(t *testing.T) {
	cfg, err := parseAudioSpecificConfig([]byte{0x12, 0x10})
	if err != nil {
		t.Fatalf("parseAudioSpecificConfig: %v", err)
	}
	if cfg.profile != 1 || cfg.freqIndex != 4 || cfg.channels != 2 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if _, err := parseAudioSpecificConfig([]byte{0x00}); err == nil {
		t.Fatal("expected error for AOT 0")
	}
}

func TestADTSDuration(t *testing.T) {
	cfg := aacADTSConfig{profile: 1, freqIndex: 4, channels: 2}
	var buf bytes.Buffer
	const frames = 12
	for i := 0; i < frames; i++ {
		frame, err := adtsFrame(cfg, []byte{1, 2, 3})
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(frame)
	}
	got, err := adtsDuration(buf.Bytes())
	if err != nil {
		t.Fatalf("adtsDuration: %v", err)
	}
	want := time.Duration(frames*1024) * time.Second / 44100
	if got != want {
		t.Fatalf("adtsDuration = %v, want %v", got, want)
	}
	if _, err := adtsDuration([]byte("ID3\x04\x00\x00\x00\x00\x00\x00payload")); !errors.Is(err, errUnsupported) {
		t.Fatalf("plain MP3 should be unsupported, got %v", err)
	}
}

func TestConvertFragmentedRecording(t *testing.T) {
	dir := t.TempDir()
	fragmented := syntheticFragmentedMP4([][][]byte{{[]byte("abcde")}})
	path := filepath.Join(dir, "repl.bin")
	if err := os.WriteFile(path, fragmented, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, converted, err := convertFragmentedRecording(f)
	if err != nil || !converted {
		t.Fatalf("convertFragmentedRecording: converted=%v err=%v", converted, err)
	}
	if _, err := out.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(out)
	out.Close()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 7 || !bytes.Equal(got[:7], []byte{0xff, 0xf1, 0x50, 0x80, 0x01, 0x9f, 0xfc}) {
		t.Fatalf("file was not rewritten to ADTS: %x", got)
	}

	mp3Path := filepath.Join(dir, "plain.bin")
	original := []byte("ID3\x04\x00\x00\x00\x00\x00\x00payload")
	if err := os.WriteFile(mp3Path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	mf, err := os.OpenFile(mp3Path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, converted, err = convertFragmentedRecording(mf)
	if err != nil || converted || out != mf {
		t.Fatalf("plain file: converted=%v err=%v", converted, err)
	}
	mf.Close()
	after, err := os.ReadFile(mp3Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatal("plain file was modified")
	}
}
