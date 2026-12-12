package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"time"
)

// Keep one lease alive while the display loop supplies cover colors. Luna owns
// the firmware preset and releases it on EOF, including when this process dies.
type stationPalette struct {
	cmd       *exec.Cmd
	in, out   *os.File
	cancel    context.CancelFunc
	decoder   *json.Decoder
	desired   *[3]float64
	active    bool
	nextCheck time.Time
}

func (p *stationPalette) close() {
	if p.cmd != nil {
		// Request a graceful EOF first; CommandContext enforces WaitDelay
		// even if the helper no longer reads its input.
		p.cancel()
		_ = p.cmd.Wait()
		p.cmd = nil
	}
	p.active = false
}
func (p *stationPalette) update(ctx context.Context, rgb *[3]float64) error {
	same := rgb == nil && p.desired == nil || rgb != nil && p.desired != nil && *rgb == *p.desired
	if same && time.Now().Before(p.nextCheck) {
		return nil
	}
	p.nextCheck = time.Now().Add(2 * time.Second)
	p.desired = rgb
	if p.cmd == nil {
		if rgb == nil {
			return nil
		}
		session, cancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(session, mediaTool(), "palette")
		in, e := cmd.StdinPipe()
		if e != nil {
			cancel()
			return e
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			in.Close()
			cancel()
			return e
		}
		cmd.Cancel = in.Close
		cmd.WaitDelay = 250 * time.Millisecond
		if e = cmd.Start(); e != nil {
			in.Close()
			cancel()
			return e
		}
		p.cmd, p.cancel = cmd, cancel
		p.in, p.out = in.(*os.File), out.(*os.File)
		p.decoder = json.NewDecoder(out)
	}
	// Deadlines cover both a blocked write and a missing/partial JSON reply.
	deadline := time.Now().Add(300 * time.Millisecond)
	if e := p.in.SetWriteDeadline(deadline); e != nil {
		p.close()
		return e
	}
	if e := p.out.SetReadDeadline(deadline); e != nil {
		p.close()
		return e
	}
	if e := json.NewEncoder(p.in).Encode(rgb); e != nil {
		p.close()
		return e
	}
	if e := p.decoder.Decode(&p.active); e != nil {
		p.close()
		return e
	}
	if rgb == nil {
		p.close()
	}
	return nil
}
