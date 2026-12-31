package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Only qualify the nested speaker path verified on Mango. In particular,
// never combine a key in one slave with a hardware device in another.
var mangoSpeakers = regexp.MustCompile(`(?m)^[ \t]*pcm\.speakers\s*\{\s*type\s+plug\s+slave\.pcm\s*\{\s*type\s+dmix\s+ipc_key\s+([1-9][0-9]*)\s+slave\s*\{\s*pcm\s+"hw:0,1"\s+channels\s+2\s+buffer_size\s+7680\s+period_size\s+960\s*\}\s*\}\s*\}[ \t]*$`)
var mangoDefault = regexp.MustCompile(`(?m)^[ \t]*pcm\.!default\s*\{\s*type\s+asym\s+playback\.pcm\s+"speakers"\s+capture\.pcm\s+"dsp"\s*\}[ \t]*$`)
var mangoDefinition = regexp.MustCompile(`(?m)^[ \t]*pcm\.(?:!?speakers|!?default)\b`)

const mangoFrames = 7680

func configuredPlaybackMix(model, text string) (playbackMix, error) {
	if model != "mango" {
		return parsePlaybackMix(text)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i], _, _ = strings.Cut(line, "#")
	}
	text = strings.Join(lines, "\n")
	m := mangoSpeakers.FindStringSubmatch(text)
	if m == nil || !mangoDefault.MatchString(text) || len(mangoDefinition.FindAllStringIndex(text, 3)) != 2 {
		return playbackMix{}, fmt.Errorf("unsupported Mango speaker path")
	}
	base, err := strconv.ParseUint(m[1], 10, 30)
	if err != nil {
		return playbackMix{}, fmt.Errorf("invalid Mango dmix key")
	}
	// alsa-lib pcm_direct.c: (device << 2) for playback on hw:0,1,0.
	// pcm_dmix.c keeps the accumulation buffer one key above that.
	return playbackMix{key: int(base) + (1 << 2) + 1, pcm: "/proc/asound/card0/pcm1p/sub0/", mango: true}, nil
}

func mangoPair(control, sums unix.SysvShmDesc, key int, stock bool) bool {
	if int(control.Perm.Key) != key-1 || int(sums.Perm.Key) != key ||
		control.Segsz != 496 || sums.Segsz != mangoFrames*8 ||
		control.Cpid <= 0 || control.Cpid != sums.Cpid ||
		control.Nattch != sums.Nattch || sums.Nattch < 1 || sums.Nattch > 2 ||
		stock && sums.Nattch != 1 {
		return false
	}
	for _, p := range []unix.SysvIpcPerm{control.Perm, sums.Perm} {
		if p.Cuid != 0 || p.Uid != 0 || p.Mode != 0600 {
			return false
		}
	}
	return true
}

// Check the actual shmid that will be attached read-only. When the firmware
// has closed the PCM, Luna's pcm-now execs aplay as our direct child and
// that child can become the first opener instead of maind.
func (m playbackMix) mangoOwner(id int, stock bool) bool {
	controlID, err := unix.SysvShmGet(m.key-1, 0, 0)
	if err != nil {
		return false
	}
	var control, sums unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(controlID, unix.IPC_STAT, &control); err != nil {
		return false
	}
	if _, err := unix.SysvShmCtl(id, unix.IPC_STAT, &sums); err != nil || !mangoPair(control, sums, m.key, stock) {
		return false
	}
	proc := fmt.Sprintf("/proc/%d/", sums.Cpid)
	exe, err := os.Readlink(proc + "exe")
	if err != nil {
		return false
	}
	if exe == quasarDir+"/maind" {
		return true
	}
	if stock || exe != "/usr/bin/aplay" || sums.Nattch != 1 {
		return false
	}
	status, err := os.ReadFile(proc + "status")
	return err == nil && strings.Contains(string(status), fmt.Sprintf("\nPPid:\t%d\n", os.Getpid()))
}
