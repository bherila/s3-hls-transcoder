package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// Frame extraction from published HLS output: the exact frame a player shows
// at a playback time, cut from the highest-resolution rendition. See
// docs/INTEGRATION.md §7 and SPEC.md §6b.

// FrameThumbnailShortEdge is the short edge of frames/<ms>_thumb.jpg.
const FrameThumbnailShortEdge = 240

// ErrFrameUnavailable marks a request that can never succeed as asked (no
// such content, time past the end, no frame decoded). The frame worker
// records it as an error marker instead of retrying.
var ErrFrameUnavailable = errors.New("frame unavailable")

func unavailable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrFrameUnavailable, fmt.Sprintf(format, args...))
}

// hlsObjectGetter reads an object relative to a content's by-id/ directory.
// A missing object returns (nil, nil).
type hlsObjectGetter func(ctx context.Context, rel string) ([]byte, error)

type hlsVariant struct {
	uri           string
	width, height int
	bandwidth     int
}

type hlsSegment struct {
	uri      string
	start    float64
	duration float64
}

type hlsMedia struct {
	initURI  string
	segments []hlsSegment
}

// parseMasterPlaylist lists a multivariant playlist's variants.
func parseMasterPlaylist(body []byte) []hlsVariant {
	var variants []hlsVariant
	var pending *hlsVariant
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			v := hlsVariant{}
			for key, value := range parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:")) {
				switch key {
				case "BANDWIDTH":
					v.bandwidth, _ = strconv.Atoi(value)
				case "RESOLUTION":
					w, h, _ := strings.Cut(value, "x")
					v.width, _ = strconv.Atoi(w)
					v.height, _ = strconv.Atoi(h)
				}
			}
			pending = &v
		case line == "" || strings.HasPrefix(line, "#"):
		default:
			if pending != nil {
				pending.uri = line
				variants = append(variants, *pending)
				pending = nil
			}
		}
	}
	return variants
}

// bestVariant picks the highest resolution, then the highest bandwidth.
func bestVariant(variants []hlsVariant) (hlsVariant, bool) {
	if len(variants) == 0 {
		return hlsVariant{}, false
	}
	best := variants[0]
	for _, v := range variants[1:] {
		if v.width*v.height > best.width*best.height ||
			(v.width*v.height == best.width*best.height && v.bandwidth > best.bandwidth) {
			best = v
		}
	}
	return best, true
}

// parseMediaPlaylist reads a CMAF media playlist's init map and segments,
// with each segment's start on the playlist timeline.
func parseMediaPlaylist(body []byte) hlsMedia {
	var m hlsMedia
	var pendingDuration = -1.0
	var clock float64
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			m.initURI = parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))["URI"]
		case strings.HasPrefix(line, "#EXTINF:"):
			raw, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			if d, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && d >= 0 {
				pendingDuration = d
			}
		case line == "" || strings.HasPrefix(line, "#"):
		default:
			if pendingDuration >= 0 {
				m.segments = append(m.segments, hlsSegment{uri: line, start: clock, duration: pendingDuration})
				clock += pendingDuration
				pendingDuration = -1
			}
		}
	}
	return m
}

// parseHLSAttributes parses an attribute list such as
// `BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2"`.
func parseHLSAttributes(list string) map[string]string {
	out := map[string]string{}
	for len(list) > 0 {
		key, rest, found := strings.Cut(list, "=")
		if !found {
			break
		}
		var value string
		if strings.HasPrefix(rest, `"`) {
			end := strings.Index(rest[1:], `"`)
			if end < 0 {
				break
			}
			value = rest[1 : end+1]
			rest = strings.TrimPrefix(rest[end+2:], ",")
		} else {
			value, rest, _ = strings.Cut(rest, ",")
		}
		out[strings.TrimSpace(key)] = value
		list = rest
	}
	return out
}

// segmentsAround returns the segments that can hold the frame shown at t
// (seconds of playback): the one the playlist places t in, plus its
// neighbours. B-frame delay can put a segment's last frames past the next
// segment's playlist start, and the first frame at or after t can open the
// next segment. The measured playback lead bounds requests past the end.
func segmentsAround(m hlsMedia, t, playbackLead float64) ([]hlsSegment, bool) {
	if len(m.segments) == 0 || t < 0 {
		return nil, false
	}
	index := -1
	for i, s := range m.segments {
		if t >= s.start && t < s.start+s.duration {
			index = i
			break
		}
	}
	if index < 0 {
		last := m.segments[len(m.segments)-1]
		if t >= last.start+last.duration+playbackLead {
			return nil, false
		}
		index = len(m.segments) - 1
	}
	return m.segments[max(0, index-1):min(index+2, len(m.segments))], true
}

// resolveHLSURI resolves a playlist reference against the playlist's own
// directory, refusing anything that escapes the content directory.
func resolveHLSURI(playlistRel, ref string) (string, error) {
	if strings.Contains(ref, "://") || strings.HasPrefix(ref, "/") {
		return "", unavailable("unsupported playlist reference %q", ref)
	}
	joined := path.Clean(path.Join(path.Dir(playlistRel), ref))
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", unavailable("playlist reference %q escapes the content directory", ref)
	}
	return joined, nil
}

// FrameResult is a successfully extracted frame.
type FrameResult struct {
	FullPath, ThumbPath string
}

type hlsRendition struct {
	variant hlsVariant
	media   hlsMedia
	fetch   func(rel string) ([]byte, error)
}

// loadRendition resolves all reads under the same content prefix. The getter
// sees the playlist before any media, so it can bind the right decryption key.
func loadRendition(ctx context.Context, get hlsObjectGetter, choose func([]hlsVariant) (hlsVariant, bool)) (*hlsRendition, error) {
	masterBody, err := get(ctx, "master.m3u8")
	if err != nil {
		return nil, err
	}
	if masterBody == nil {
		return nil, unavailable("no master playlist")
	}
	variant, ok := choose(parseMasterPlaylist(masterBody))
	if !ok {
		return nil, unavailable("master playlist lists no variants")
	}
	mediaRel, err := resolveHLSURI("master.m3u8", variant.uri)
	if err != nil {
		return nil, err
	}
	mediaBody, err := get(ctx, mediaRel)
	if err != nil {
		return nil, err
	}
	if mediaBody == nil {
		return nil, unavailable("no media playlist %s", mediaRel)
	}
	media := parseMediaPlaylist(mediaBody)
	if media.initURI == "" || len(media.segments) == 0 {
		return nil, unavailable("media playlist %s has no init map or segments", mediaRel)
	}

	r := &hlsRendition{variant: variant, media: media}
	r.fetch = func(rel string) ([]byte, error) {
		resolved, err := resolveHLSURI(mediaRel, rel)
		if err != nil {
			return nil, err
		}
		body, err := get(ctx, resolved)
		if err != nil {
			return nil, err
		}
		if body == nil {
			return nil, unavailable("missing object %s", resolved)
		}
		return body, nil
	}
	return r, nil
}

// topRendition holds the highest-resolution rendition with its init and
// first segment already fetched.
type topRendition struct {
	*hlsRendition
	initBody, firstBody []byte
	firstPath           string
}

func loadTopRendition(ctx context.Context, get hlsObjectGetter, workDir string) (*topRendition, error) {
	stream, err := loadRendition(ctx, get, bestVariant)
	if err != nil {
		return nil, err
	}
	r := &topRendition{hlsRendition: stream}
	if r.initBody, err = r.fetch(r.media.initURI); err != nil {
		return nil, err
	}
	if r.firstBody, err = r.fetch(r.media.segments[0].uri); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	r.firstPath = filepath.Join(workDir, "first.mp4")
	if err := writeConcat(r.firstPath, r.initBody, r.firstBody); err != nil {
		return nil, err
	}
	return r, nil
}

// HLSPlaybackLead is how much later players show frames than the source's own
// timeline: the published stream's first presentation time minus its first
// decode time (two frames of B-frame delay with x264's defaults). Adding it
// to a source time gives the playback time players report for that frame.
func HLSPlaybackLead(ctx context.Context, get hlsObjectGetter, workDir string) (float64, error) {
	r, err := loadTopRendition(ctx, get, workDir)
	if err != nil {
		return 0, err
	}
	_, lead, err := r.playbackTiming(ctx)
	return lead, err
}

func (r *topRendition) playbackTiming(ctx context.Context) (base, lead float64, err error) {
	base, err = firstDecodeTime(ctx, r.firstPath)
	if err != nil {
		return 0, 0, err
	}
	first, err := firstPresentationTime(ctx, r.firstPath)
	if err != nil {
		return 0, 0, err
	}
	return base, math.Max(0, first-base), nil
}

// ExtractHLSFrame writes the frame presented at ms into workDir as full.jpg
// and thumb.jpg. ms is the floor of the frame's playback time in milliseconds:
// its presentation time minus the stream's first decode time, which is what
// hls.js reports as mediaTime.
func ExtractHLSFrame(ctx context.Context, get hlsObjectGetter, ms int64, workDir string) (*FrameResult, error) {
	r, err := loadTopRendition(ctx, get, workDir)
	if err != nil {
		return nil, err
	}
	media := r.media

	// The playback timeline starts at the first segment's first decode time.
	base, lead, err := r.playbackTiming(ctx)
	if err != nil {
		return nil, err
	}
	t := float64(ms) / 1000
	segments, ok := segmentsAround(media, t, lead)
	if !ok {
		return nil, unavailable("%dms is past the end of the video", ms)
	}
	initBody, firstBody, fetch := r.initBody, r.firstBody, r.fetch

	bodies := [][]byte{initBody}
	for _, s := range segments {
		body := firstBody
		if s.uri != media.segments[0].uri {
			if body, err = fetch(s.uri); err != nil {
				return nil, err
			}
		}
		bodies = append(bodies, body)
	}
	windowPath := filepath.Join(workDir, "window.mp4")
	if err := writeConcat(windowPath, bodies...); err != nil {
		return nil, err
	}

	target := base + t
	full := filepath.Join(workDir, "full.jpg")
	thumb := filepath.Join(workDir, "thumb.jpg")
	if err := selectFrameJPEG(ctx, windowPath, target, full, 0, 2); err != nil {
		return nil, err
	}
	if err := selectFrameJPEG(ctx, windowPath, target, thumb, FrameThumbnailShortEdge, 4); err != nil {
		return nil, err
	}
	return &FrameResult{FullPath: full, ThumbPath: thumb}, nil
}

func writeConcat(dest string, parts ...[]byte) error {
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	for _, part := range parts {
		if _, err := f.Write(part); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

// firstDecodeTime reads the raw decode timestamp of a file's first video packet.
func firstDecodeTime(ctx context.Context, input string) (float64, error) {
	args := append([]string{"-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=dts_time", "-read_intervals", "%+#1", "-of", "csv=p=0"},
		restrictedInput("file", renditionDemuxers, input)...)
	cmd := exec.CommandContext(ctx, findFfprobe(), args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("ffprobe first decode time failed: %w\nstderr: %s", err, tail(stderr.String(), 500))
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out.String()), "\n")
	v, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
	if err != nil || math.IsNaN(v) {
		return 0, unavailable("no video packets in the first segment")
	}
	return v, nil
}

// firstPresentationTime is the earliest presentation time among a file's
// first few decoded frames.
func firstPresentationTime(ctx context.Context, input string) (float64, error) {
	args := append([]string{"-v", "error", "-select_streams", "v:0",
		"-show_entries", "frame=pts_time", "-read_intervals", "%+#8", "-of", "csv=p=0"},
		restrictedInput("file", renditionDemuxers, input)...)
	cmd := exec.CommandContext(ctx, findFfprobe(), args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("ffprobe first presentation time failed: %w\nstderr: %s", err, tail(stderr.String(), 500))
	}
	first := math.Inf(1)
	for _, line := range strings.Fields(out.String()) {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64); err == nil {
			first = math.Min(first, v)
		}
	}
	if math.IsInf(first, 1) {
		return 0, unavailable("no decodable frames in the first segment")
	}
	return first, nil
}

// selectFrameJPEG writes the first decoded frame whose raw presentation time
// is at least target seconds. -copyts keeps the stream's own timestamps, so
// the comparison is against the same clock firstDecodeTime read.
func selectFrameJPEG(ctx context.Context, input string, target float64, out string, shortEdge, quality int) error {
	vf := fmt.Sprintf("select='gte(t\\,%s)'", strconv.FormatFloat(target-0.0005, 'f', 6, 64))
	if shortEdge > 0 {
		vf += "," + shortEdgeScale(shortEdge)
	}
	args := append([]string{"-hide_banner", "-loglevel", "error", "-y", "-copyts"},
		restrictedInput("file", renditionDemuxers, input)...)
	args = append(args, "-map", "0:v:0", "-an", "-vf", vf, "-frames:v", "1", "-fps_mode", "passthrough",
		"-q:v", strconv.Itoa(quality), out)
	cmd := exec.CommandContext(ctx, findFfmpeg(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ffmpegProducedNothing(err, stderr.String(), out) {
		return unavailable("no frame at or after %.3fs", target)
	}
	if err != nil {
		return fmt.Errorf("ffmpeg frame selection failed: %w\nstderr: %s", err, tail(stderr.String(), 500))
	}
	return nil
}
