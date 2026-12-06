package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
)

func TestStation2YieldsToStockIndication(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "fb0")
	if err != nil {
		t.Fatal(err)
	}
	fb := &framebufferLED{file: file, bytesPerPixel: 4}
	t.Cleanup(func() { _ = fb.Close() })
	blank := make([]byte, station2LEDs*4)
	stock := bytes.Clone(blank)
	stock[3] = 90 // The firmware can use only the white die.
	write := func(p []byte) {
		t.Helper()
		if _, err := file.WriteAt(p, 0); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want []byte) {
		t.Helper()
		got, err := fb.currentFrame()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("unexpected framebuffer, err=%v", err)
		}
	}
	ctx := context.Background()
	colors := make([]string, station2LEDs)
	for i := range colors {
		colors[i] = "#304050"
	}
	write(blank)
	if err := fb.Colors(ctx, colors); err != nil {
		t.Fatal(err)
	}
	write(stock)
	if err := fb.Colors(ctx, colors); !errors.Is(err, errFramebufferBusy) {
		t.Fatalf("expected busy, got %v", err)
	}
	if err := fb.Release(ctx); err != nil {
		t.Fatal(err)
	}
	check(stock)
	write(blank)
	if err := fb.Colors(ctx, colors); err != nil {
		t.Fatal(err)
	}
	if err := fb.Release(ctx); err != nil {
		t.Fatal(err)
	}
	check(blank)
	if err := fb.Colors(ctx, colors); err != nil {
		t.Fatal(err)
	}
	write(stock)
	if err := fb.Release(ctx); err != nil {
		t.Fatal(err)
	}
	check(stock)
}
