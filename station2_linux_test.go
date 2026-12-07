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

func TestMusicGapKeepsLogoAndYieldsToFirmware(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "fb0")
	if err != nil {
		t.Fatal(err)
	}
	fb := &framebufferLED{file: file, bytesPerPixel: 4}
	defer fb.Close()
	pixels := make([]byte, station2LEDs*4)
	logo := station2PanelLEDs * 4
	pixels[logo+3] = 22
	if _, err = file.WriteAt(pixels, 0); err != nil {
		t.Fatal(err)
	}
	color := [3]float64{0, .4, .6}
	if owned, err := fb.fillMusicGap(color); err != nil || !owned {
		t.Fatal(owned, err)
	}
	now, err := fb.currentFrame()
	if err != nil || now[2] == 0 || now[1] == 0 || now[0] != 0 || now[3] != 0 || now[logo+3] != 22 {
		t.Fatal("wrong fallback")
	}
	if _, err = file.WriteAt([]byte{80}, int64(logo+3)); err != nil {
		t.Fatal(err)
	}
	if err = fb.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	now, err = fb.currentFrame()
	if err != nil || len(bytes.Trim(now[:logo], "\x00")) != 0 || now[logo+3] != 80 {
		t.Fatal("release overwrote firmware pixels")
	}
	now[3] = 9
	file.WriteAt(now, 0)
	if owned, err := fb.fillMusicGap(color); err != nil || owned {
		t.Fatal("overwrote a stock white indication")
	}
}
