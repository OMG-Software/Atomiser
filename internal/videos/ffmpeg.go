package videos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/h2non/filetype/matchers"
	"github.com/h2non/filetype/matchers/isobmff"
)

// format is one accepted container.
type format struct {
	contentType string
	demuxer     string
}

// formats maps the extension given to a stored original to its container.
var formats = map[string]format{
	".mp4":  {"video/mp4", "mov"},
	".mov":  {"video/quicktime", "mov"},
	".webm": {"video/webm", "matroska"},
	".mkv":  {"video/x-matroska", "matroska"},
}

// sniffLen is how much of a file sniff needs.
const sniffLen = 8192

// sniff identifies a container from its first bytes and returns the extension
// to store it under, or "" if it is not an accepted type.
//
// filetype.Match is not used because it tries its matchers in random order, and
// its QuickTime matcher also accepts many MP4 files.
func sniff(head []byte) string {
	switch {
	case matchers.Webm(head):
		return ".webm"
	case matchers.Mkv(head):
		return ".mkv"
	case !isobmff.IsISOBMFF(head):
		return ""
	}
	major, _, compatible := isobmff.GetFtyp(head)
	switch {
	case major == "qt  ":
		return ".mov"
	case matchers.Mp4(head), slices.ContainsFunc(compatible, func(brand string) bool {
		return brand == "isom" || brand == "mp41" || brand == "mp42"
	}):
		return ".mp4"
	}
	return ""
}

// inputArgs are the options that must precede an uploaded file on an ffmpeg or
// ffprobe command line. The file is hostile input: naming the demuxer stops it
// from being read as a playlist or concat script, and the protocol whitelist
// stops anything inside it from reaching the network.
func inputArgs(ext string) ([]string, error) {
	f, ok := formats[ext]
	if !ok {
		return nil, fmt.Errorf("unsupported file type %q", ext)
	}
	return []string{"-protocol_whitelist", "file", "-f", f.demuxer}, nil
}

// mediaInfo describes a video file. Zero values mean unknown.
type mediaInfo struct {
	duration      float64 // seconds
	height        int     // as stored
	displayHeight int     // after applying the rotation phones record
}

// probe inspects a file whose container is the one ext stands for.
func probe(ctx context.Context, path, ext string) (mediaInfo, error) {
	args, err := inputArgs(ext)
	if err != nil {
		return mediaInfo{}, err
	}
	out, err := run(ctx, "ffprobe", append(args,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "format=duration:stream=width,height:stream_side_data=rotation",
		"-of", "json",
		path)...)
	if err != nil {
		return mediaInfo{}, err
	}
	var result struct {
		Streams []struct {
			Width, Height int
			SideData      []struct{ Rotation float64 } `json:"side_data_list"`
		}
		Format struct{ Duration string }
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return mediaInfo{}, fmt.Errorf("reading ffprobe output: %w", err)
	}
	var info mediaInfo
	if d, err := strconv.ParseFloat(result.Format.Duration, 64); err == nil && d > 0 {
		info.duration = d
	}
	if len(result.Streams) > 0 {
		stream := result.Streams[0]
		info.height, info.displayHeight = stream.Height, stream.Height
		for _, side := range stream.SideData {
			if int(side.Rotation)%180 != 0 {
				info.displayHeight = stream.Width
			}
		}
	}
	return info, nil
}

// extractThumbnail writes one frame as a JPEG.
func extractThumbnail(ctx context.Context, src, dest string, at float64) error {
	return ffmpeg(ctx, src, dest,
		[]string{"-ss", strconv.FormatFloat(at, 'f', 3, 64)},
		"-frames:v", "1", "-q:v", "2", "-update", "1")
}

type rendition struct {
	label                      string
	height                     int
	videoBitrate, audioBitrate string
}

// renditions are the qualities produced, best first.
var renditions = []rendition{
	{"720p", 720, "2500k", "128k"},
	{"480p", 480, "1200k", "96k"},
	{"360p", 360, "700k", "64k"},
}

// renditionsFor picks the qualities for a source without enlarging it. The best
// one keeps the source's own height when that falls between two qualities, as a
// widescreen 1280x534 does: the original is deleted afterwards, so whatever is
// scaled away here is lost.
func renditionsFor(sourceHeight int) []rendition {
	if sourceHeight == 0 {
		return renditions
	}
	first := 0
	for first < len(renditions)-1 && sourceHeight <= renditions[first+1].height {
		first++
	}
	specs := slices.Clone(renditions[first:])
	specs[0].height = min(specs[0].height, max(2, sourceHeight&^1)) // H.264 needs even sizes
	return specs
}

// h264Encoders are the encoders to choose from, in order of preference. Fedora
// and RHEL 9 have the first one, Debian, Ubuntu and RPM Fusion the second.
var h264Encoders = []string{"libopenh264", "libx264"}

var workingEncoder struct {
	sync.Mutex
	name string
}

// h264Encoder returns the first encoder that works, and remembers it. Asking
// ffmpeg for a list is not enough: distributions that may not ship OpenH264
// install a stub that is listed, but fails when it is used.
func h264Encoder(ctx context.Context) (string, error) {
	workingEncoder.Lock()
	defer workingEncoder.Unlock()
	if workingEncoder.name != "" {
		return workingEncoder.name, nil
	}
	var errs []error
	for _, name := range h264Encoders {
		_, err := run(ctx, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=d=0.2:s=320x240",
			"-vf", "format=yuv420p", "-c:v", name, "-f", "null", "-")
		if err == nil {
			workingEncoder.name = name
			return name, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", name, err))
	}
	return "", fmt.Errorf("ffmpeg has no working H.264 encoder: %w", errors.Join(errs...))
}

// CheckEncoder logs which encoder is used. Without one every upload fails, so
// that should not only come to light with the first of them.
func (s *Service) CheckEncoder(ctx context.Context) {
	if !s.env.Cfg.TranscodeVideo {
		return
	}
	name, err := h264Encoder(ctx)
	switch {
	case err == nil:
		s.env.Log.Info("ready to transcode", "encoder", name)
	case ctx.Err() == nil:
		s.env.Log.Error("videos cannot be transcoded; see \"Uploads fail or videos do not transcode\" in docs/DEPLOYMENT.md", "error", err)
	}
}

// transcodeTo writes one H.264 MP4 rendition.
func transcodeTo(ctx context.Context, src, dest string, r rendition) error {
	encoder, err := h264Encoder(ctx)
	if err != nil {
		return err
	}
	return ffmpeg(ctx, src, dest, nil,
		"-vf", fmt.Sprintf("scale=-2:%d,format=yuv420p", r.height),
		"-c:v", encoder,
		"-b:v", r.videoBitrate,
		"-c:a", "aac",
		"-b:a", r.audioBitrate,
		"-movflags", "+faststart")
}

func ffmpeg(ctx context.Context, src, dest string, before []string, output ...string) error {
	args, err := inputArgs(filepath.Ext(src))
	if err != nil {
		return err
	}
	args = slices.Concat([]string{"-nostdin", "-v", "error", "-y"}, args, before, []string{"-i", src}, output, []string{dest})
	_, err = run(ctx, "ffmpeg", args...)
	return err
}

// run executes a tool and returns its output. The error carries the end of what
// the tool printed.
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	var stdout bytes.Buffer
	var stderr tail
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(strings.ToValidUTF8(string(stderr.buf), "")))
	}
	return stdout.Bytes(), nil
}

// tail keeps the last part of what is written to it. A damaged file can make
// ffmpeg log without end.
type tail struct{ buf []byte }

const tailLen = 2000

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p[max(0, len(p)-tailLen):]...)
	t.buf = t.buf[max(0, len(t.buf)-tailLen):]
	return len(p), nil
}

// killedBySignal reports whether a tool stopped because someone signalled it.
// ffmpeg catches SIGINT and SIGTERM and exits with 255.
func killedBySignal(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && (exit.ExitCode() == -1 || exit.ExitCode() == 255)
}
