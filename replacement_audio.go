package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const quasarDir = "/system/vendor/quasar"
const bytesPerSecond = int64(48000 * 2 * 2)
const maxDecoded = bytesPerSecond * 20 * 60

func fullMusicEnabled() bool {
	if state := os.Getenv("LUNA_PLUGIN_STATE"); state != "" {
		if _, err := os.Stat(filepath.Join(state, "light-only")); !os.IsNotExist(err) {
			return false
		}
	}
	for _, program := range []string{quasarDir + "/q", "aplay"} {
		if _, err := exec.LookPath(program); err != nil {
			return false
		}
	}
	_, native := exec.LookPath(quasarDir + "/maind")
	_, mpg := exec.LookPath("mpg123")
	return native == nil || mpg == nil
}

// Unlink the temporary file immediately. No persistent audio cache, even if
// Luna kills a plugin mid-download. Keep space available for the firmware.
func downloadRecording(ctx context.Context, c *http.Client, rec recording) (*os.File, error) {
	if !publicTrackURL.MatchString(rec.url) {
		return nil, fmt.Errorf("unsupported audio store")
	}
	resp, err := publicGet(ctx, c, rec.url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var space syscall.Statfs_t
	if err = syscall.Statfs(os.TempDir(), &space); err != nil {
		return nil, err
	}
	limit := min(int64(32<<20), int64(space.Bavail)*int64(space.Bsize)-(12<<20))
	if limit < 65536 || resp.ContentLength > limit {
		return nil, fmt.Errorf("recording exceeds available space")
	}
	f, err := os.CreateTemp("", "music-light-*.audio")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if err == nil && (n < 1024 || n > limit || (resp.ContentLength >= 0 && n != resp.ContentLength)) {
		err = fmt.Errorf("incomplete or oversized recording")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type pcmCount struct{ bytes int64 }

func (c *pcmCount) Write(b []byte) (int, error) { c.bytes += int64(len(b)); return len(b), nil }

// This Quasar utility may exit successfully without decoding the stream.
// Keep only the EOS flag and enough bytes to match a marker split across writes.
type decoderEvents struct {
	tail []byte
	eos  bool
}

func (e *decoderEvents) Write(p []byte) (int, error) {
	const marker = "EOS: end of stream"
	if !e.eos {
		b := append(e.tail, p...)
		e.eos = bytes.Contains(b, []byte(marker))
		e.tail = append(e.tail[:0], b[max(0, len(b)-len(marker)+1):]...)
	}
	return len(p), nil
}

// fd 3 is the seekable, unlinked MP3; fd 4 carries PCM only (no vendor logs).
// Use the same pipeline for the validation pass and for real playback.
func decodeRecording(ctx context.Context, file *os.File, audible, useMPG bool) (int64, error) {
	rd, wr, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer rd.Close()
	const pipeline = "filesrc location=/proc/self/fd/3 ! decodebin ! audioconvert ! audioresample ! audio/x-raw,format=S16LE,layout=interleaved,channels=2,rate=48000 ! fdsink fd=4 sync=false"
	decoder := exec.CommandContext(ctx, quasarDir+"/maind", "--gst-launch", pipeline)
	decoder.Dir = quasarDir
	decoder.Env = []string{"PATH=/usr/bin:/bin", "LD_LIBRARY_PATH=" + quasarDir + ":" + quasarDir + "/libs"}
	decoder.ExtraFiles = []*os.File{file, wr}
	var events decoderEvents
	decoder.Stdout = &events
	if useMPG {
		// Some firmware ships mpg123 instead of the Quasar GStreamer utility.
		decoder = exec.CommandContext(ctx, "mpg123", "-q", "--stereo", "-r", "48000", "-e", "s16", "-s", "/proc/self/fd/3")
		decoder.ExtraFiles = []*os.File{file}
		decoder.Stdout = wr
	}
	decoder.Stderr = &events
	err = decoder.Start()
	wr.Close()
	if err != nil {
		return 0, err
	}
	pcm := io.LimitReader(rd, maxDecoded+1)
	var count pcmCount
	if audible {
		player := exec.CommandContext(ctx, "aplay", "-q", "-D", "default", "-t", "raw", "-f", "S16_LE", "-c", "2", "-r", "48000")
		player.Stdin = io.TeeReader(pcm, &count)
		player.WaitDelay = 2 * time.Second
		err = player.Run()
	} else {
		_, err = io.Copy(&count, pcm)
	}
	rd.Close()
	if err != nil || count.bytes > maxDecoded {
		_ = decoder.Process.Kill()
	}
	decoderErr := decoder.Wait()
	if err != nil {
		return 0, err
	}
	if decoderErr != nil {
		return 0, decoderErr
	}
	if (!useMPG && !events.eos) || count.bytes < bytesPerSecond || count.bytes > maxDecoded {
		return 0, fmt.Errorf("invalid PCM length")
	}
	return count.bytes, nil
}

func waitFor(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// q cli accepts text via its interactive prompt. Recheck the selected item
// immediately before the actual submission, not merely before starting q.
func quasarText(parent context.Context, word string, allowed func() bool) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, quasarDir+"/q", "cli")
	cmd.Dir = quasarDir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	if !waitFor(ctx, 500*time.Millisecond) {
		err = ctx.Err()
	} else {
		_, err = io.WriteString(input, "q\n")
	}
	if err == nil {
		if !waitFor(ctx, 350*time.Millisecond) {
			err = ctx.Err()
		} else if !allowed() {
			err = fmt.Errorf("selection changed before command")
		} else {
			_, err = io.WriteString(input, word+"\n")
		}
	}
	if err != nil {
		cancel()
	} else {
		waitFor(ctx, 800*time.Millisecond)
		_, _ = io.WriteString(input, "x\n")
	}
	input.Close()
	exit := cmd.Wait()
	if err != nil {
		return err
	}
	return exit
}
