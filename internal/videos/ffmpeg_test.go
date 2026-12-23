package videos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSniff(t *testing.T) {
	ftyp := func(brands string) string {
		return "\x00\x00\x00" + string(rune(12+len(brands))) + "ftyp" + brands[:4] + "\x00\x00\x02\x00" + brands[4:]
	}
	tests := map[string]string{
		ftyp("isomisomiso2avc1mp41"):                      ".mp4",
		ftyp("mp42mp42isom"):                              ".mp4",
		ftyp("isommp41"):                                  ".mp4", // 0x14 bytes, which filetype may call QuickTime
		ftyp("M4V M4V isom"):                              ".mp4",
		ftyp("qt  qt  "):                                  ".mov",
		ftyp("3gp43gp4isom"):                              ".mp4", // some phones; the Python version took these too
		ftyp("3gp43gp4"):                                  "",
		ftyp("heicmif1heic"):                              "",
		"\x1aE\xdf\xa3\x9fB\x82\x84webmB\x87\x81\x02":     ".webm",
		"\x1aE\xdf\xa3\x9fB\x82\x88matroskaB\x87\x81\x02": ".mkv",
		"#EXTM3U\n#EXTINF:1,\nfile:///etc/passwd\n":       "",
		"ffconcat version 1.0\nfile /etc/passwd\n":        "",
		"": "",
	}
	for head, want := range tests {
		if got := sniff([]byte(head)); got != want {
			t.Errorf("sniff(%q) = %q, want %q", head, got, want)
		}
	}
}

func TestRenditionsFor(t *testing.T) {
	for source, want := range map[int]string{
		0: "720p=720 480p=480 360p=360", 1080: "720p=720 480p=480 360p=360", 720: "720p=720 480p=480 360p=360",
		719: "720p=718 480p=480 360p=360", 534: "720p=534 480p=480 360p=360", 480: "480p=480 360p=360",
		400: "480p=400 360p=360", 360: "360p=360", 240: "360p=240", 1: "360p=2",
	} {
		var got []string
		for _, r := range renditionsFor(source) {
			got = append(got, fmt.Sprintf("%s=%d", r.label, r.height))
		}
		if got := strings.Join(got, " "); got != want {
			t.Errorf("source %d: %s, want %s", source, got, want)
		}
	}
	if renditions[0].height != 720 {
		t.Error("the shared table was modified")
	}
}

func TestTailIsBounded(t *testing.T) {
	var tl tail
	for i := range 500 {
		fmt.Fprintf(&tl, "line %d\n", i)
	}
	_, _ = tl.Write(bytes.Repeat([]byte("x"), 10*tailLen))
	fmt.Fprint(&tl, "the end")
	if len(tl.buf) != tailLen || !strings.HasSuffix(string(tl.buf), "xthe end") {
		t.Fatalf("kept %d bytes ending in %q", len(tl.buf), tl.buf[len(tl.buf)-10:])
	}
}

// A service manager may signal ffmpeg before the site knows it is stopping.
func TestSignalledToolWaitsForShutdown(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexit $1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, signalled := run(t.Context(), tool, "255")
	_, failed := run(t.Context(), tool, "1")
	synctest.Test(t, func(t *testing.T) {
		if err := interrupted(t.Context(), failed); err != nil {
			t.Errorf("an ordinary failure was taken for an interruption: %v", err)
		}
		ctx, stop := context.WithTimeout(t.Context(), shutdownGrace/2)
		defer stop()
		if err := interrupted(ctx, signalled); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("with a shutdown following: %v", err)
		}
		start := time.Now()
		if err := interrupted(t.Context(), signalled); !errors.Is(err, signalled) || time.Since(start) != shutdownGrace {
			t.Errorf("without a shutdown: %v after %v", err, time.Since(start))
		}
	})
}

func TestHostileInputIsConfined(t *testing.T) {
	for ext := range formats {
		args, err := inputArgs(ext)
		if err != nil || !slices.Equal(args[:3], []string{"-protocol_whitelist", "file", "-f"}) || len(args) != 4 {
			t.Errorf("%s: %q, %v", ext, args, err)
		}
	}
	// A playlist that got past sniff must not be read as one.
	dir := t.TempDir()
	list := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(list, []byte("ffconcat version 1.0\nfile /etc/hostname\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := probe(t.Context(), list, ".mp4"); err == nil {
		t.Errorf("probed a playlist: %+v", info)
	}
}

// Fedora's and EPEL's stub for OpenH264 is listed by ffmpeg but cannot encode.
func TestEncoderThatOnlyLooksAvailableIsPassedOver(t *testing.T) {
	forget := func() { workingEncoder.name = "" }
	forget()
	t.Cleanup(forget)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	use := func(script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	use(`echo "Invalid argument" >&2; exit 171`)
	if _, err := h264Encoder(t.Context()); err == nil || !strings.Contains(err.Error(), "no working H.264 encoder") ||
		!strings.Contains(err.Error(), "libx264: ") || !strings.Contains(err.Error(), "Invalid argument") {
		t.Errorf("with no encoder: %v", err)
	}
	use(`case "$*" in *libopenh264*) exit 171;; esac`) // installed while the site is running
	if name, err := h264Encoder(t.Context()); name != "libx264" || err != nil {
		t.Errorf("chose %q, %v", name, err)
	}
	use("exit 1")
	if name, err := h264Encoder(t.Context()); name != "libx264" || err != nil {
		t.Errorf("the choice was not remembered: %q, %v", name, err)
	}
}

// Phones store portrait video sideways and record a rotation.
func TestRotationIsApplied(t *testing.T) {
	dir := t.TempDir()
	flat, turned := filepath.Join(dir, "flat.mp4"), filepath.Join(dir, "turned.mp4")
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "testsrc=s=64x48:d=1:r=5", "-c:v", "mpeg4", flat},
		{"-display_rotation", "90", "-i", flat, "-c", "copy", turned},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("cannot make the clip: %v\n%s", err, out)
		}
	}
	info, err := probe(t.Context(), turned, ".mp4")
	if err != nil || info.height != 48 || info.displayHeight != 64 {
		t.Errorf("probe = %+v, %v", info, err)
	}
}

// ffmpeg can succeed without writing anything.
func TestEmptyOutputIsAFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.mp4")
	for content, ok := range map[string]bool{"": false, "x": true} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if size, err := finished(path); (err == nil) != ok || size != int64(len(content)) {
			t.Errorf("%q: %d, %v", content, size, err)
		}
	}
}
