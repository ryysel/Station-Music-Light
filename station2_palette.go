package main

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"time"
)

// Keep one lease alive while the display loop supplies cover colors. Luna owns
// the firmware preset and releases it on EOF, including when this process dies.
type stationPalette struct {
	cmd       *exec.Cmd
	in        io.WriteCloser
	decoder   *json.Decoder
	desired   *[3]float64
	active    bool
	nextCheck time.Time
}

func (p *stationPalette) close() {
	if p.cmd != nil {
		p.in.Close()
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
		cmd := exec.CommandContext(ctx, mediaTool(), "palette")
		in, e := cmd.StdinPipe()
		if e != nil {
			return e
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			in.Close()
			return e
		}
		cmd.Cancel = in.Close
		cmd.WaitDelay = 2 * time.Second
		if e = cmd.Start(); e != nil {
			in.Close()
			return e
		}
		p.cmd, p.in, p.decoder = cmd, in, json.NewDecoder(out)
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
