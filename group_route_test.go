package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExplicitRoomSelection(t *testing.T) {
	g := musicGroup{Self: "192.168.0.1", Members: []string{"192.168.0.1", "192.168.0.2", "192.168.0.3"}}
	when := time.Date(2026, 12, 6, 19, 12, 46, 139e6, time.UTC)
	line := func(ts, component, text string) string {
		return "[99:42] [2026-12-06 19:12:46." + ts + "] [multiroom] [info] [multiroom_" + component + ".cpp:22] " + text + "\n"
	}
	route := line("131", "preprocessor", "Generate new multiroom token for directive start_multiroom: fixture") + line("139", "capability", "Mode change to MASTER, multiroomSessionId=fixture") + line("142", "capability", "Net clock ip address changed from <none> to 192.168.0.1") + line("143", "capability", "    add multiroom device one, host=192.168.0.2, connnection time=12s, timeout=0s")
	last := line("144", "capability", "    add multiroom device two, host=192.168.0.3, connnection time=9s, timeout=0s")
	path := filepath.Join(t.TempDir(), "maind.log")
	for _, tc := range []struct {
		name, log string
		want      bool
	}{{"all selected", route + last, true}, {"one room missing", route, false}, {"ended", route + last + line("999", "capability", "Mode change to NONE, multiroomSessionId="), false}, {"different leader", strings.Replace(route, "to 192.168.0.1", "to 192.168.0.4", 1) + last, false}, {"extra room", route + last + strings.Replace(last, "192.168.0.3", "192.168.0.4", 1), false}} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.log), 0600); err != nil {
				t.Fatal(err)
			}
			got := g.confirmedRoute(path, when, when.Add(time.Second))
			if (got == sessionFingerprint("fixture")) != tc.want {
				t.Fatal(got)
			}
			if g.confirmedRoute(path, when, when.Add(8*time.Second)) != "" {
				t.Fatal("stale route")
			}
		})
	}
}
