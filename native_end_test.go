package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeEndRequiresCurrentStream(t *testing.T) {
	start := time.Now().Add(-2 * time.Second)
	line := func(stamp time.Time, stream, event string) string {
		return fmt.Sprintf("[1:9] [%s] [info] [audio stream=%s mark=m] Notification: %s\n", stamp.Format("2006-01-02 15:04:05.000"), stream, event)
	}
	for _, tc := range []struct {
		name, previous, current string
		want                    bool
	}{
		{"matching end after rotation", line(start.Add(time.Second), "own", "End"), "", true},
		{"superseded by another stream", "", line(start, "own", "Stopped") + line(start, "other", "End"), false},
		{"ignore older end", line(start.Add(-time.Millisecond), "own", "End"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mediad.log")
			for name, data := range map[string]string{path: tc.current, path + ".1": tc.previous} {
				if e := os.WriteFile(name, []byte(data), 0600); e != nil {
					t.Fatal(e)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if got := musicEnded(ctx, path, "own", start); got != tc.want {
				t.Fatalf("musicEnded = %t, want %t", got, tc.want)
			}
		})
	}
}
