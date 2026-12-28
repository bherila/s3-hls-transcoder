package core

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// What ffmpeg and ffprobe may open, and how much of a source they work through.
// Every invocation names its input through sourceInput or restrictedInput.

// sourceDemuxers are the containers (and bare video streams) an uploaded
// source may be: those behind the extensions IsVideoKey accepts. Formats that
// name other files or URLs (HLS and DASH manifests, concat scripts) are not
// among them, whatever a source's extension says.
const sourceDemuxers = "mov,matroska,webm,avi,asf,flv,live_flv,mpeg,mpegts,mpegvideo,m4v,h264,hevc,ogg"

// renditionDemuxers reads fragments of our own published output, which are
// always joined into one fMP4 file or stream first: no ffmpeg process opens a
// playlist or a key.
const renditionDemuxers = "mov"

// restrictedInput is ffmpeg's or ffprobe's input argument, limited to one
// protocol and the named demuxers.
func restrictedInput(protocol, demuxers, input string) []string {
	return []string{"-protocol_whitelist", protocol, "-format_whitelist", demuxers, "-i", input}
}

// sourceInput is ffmpeg's input argument for a downloaded source, read no
// further than maxSeconds (0 is unlimited).
func sourceInput(path string, maxSeconds int) []string {
	args := restrictedInput("file", sourceDemuxers, path)
	if maxSeconds > 0 {
		args = append([]string{"-t", strconv.Itoa(maxSeconds)}, args...)
	}
	return args
}

const (
	// timelineSlackSeconds allows for a container's own rounding and lead-in
	// when its packets, rather than its header, give the length.
	timelineSlackSeconds = 10

	// Output frame rate limit: see outputFrameRateLimit.
	usualFrameRate         = 60
	highestFrameRate       = 240
	unquestionedFrameCount = 6 * 3600 * usualFrameRate
)

// probeLimitedSource probes a downloaded source and refuses one longer than
// maxSeconds (0 is unlimited) before any work that grows with its length. A
// header can leave the length out or have it wrong, so the video packets'
// own timestamps are read too; that only demuxes the local file.
func probeLimitedSource(ctx context.Context, path string, maxSeconds int) (*ProbeResult, error) {
	probe, err := ProbeSource(ctx, path)
	if err != nil {
		return nil, err
	}
	if exceedsSourceLimit(probe.DurationSeconds, maxSeconds) {
		return nil, sourceTooLong(probe.DurationSeconds, maxSeconds)
	}
	frames, seconds, err := measureTimeline(ctx, path)
	if err != nil {
		return nil, err
	}
	if timestampsAreAbsolute(probe.Container) && exceedsSourceLimit(seconds-timelineSlackSeconds, maxSeconds) {
		return nil, sourceTooLong(seconds, maxSeconds)
	}
	if seconds <= 0 {
		seconds = probe.DurationSeconds
	}
	probe.MaxFrameRate = outputFrameRateLimit(frames, seconds)
	return probe, nil
}

func exceedsSourceLimit(seconds float64, maxSeconds int) bool {
	return maxSeconds > 0 && seconds > float64(maxSeconds)
}

func sourceTooLong(seconds float64, maxSeconds int) error {
	return fmt.Errorf("source is too long: %.0f seconds, and MAX_SOURCE_DURATION_SECONDS is %d", seconds, maxSeconds)
}

// usableDuration parses a reported duration. One that is absent, unparsable,
// not finite or negative is unknown (0), never a length to compare or compute
// with: some recorders leave it out of perfectly good files.
func usableDuration(raw string) float64 {
	d, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
		return 0
	}
	return d
}

// timestampsAreAbsolute reports whether a container's timestamps give its
// length. Transport and program streams and Ogg may restart theirs midway (a
// recording joined from parts), which ffmpeg evens out while encoding, so there
// only the encode itself shows the real length.
func timestampsAreAbsolute(container string) bool {
	for _, name := range strings.Split(container, ",") {
		switch name {
		case "mov", "matroska", "avi", "asf", "flv":
			return true
		}
	}
	return false
}

// measureTimeline counts the first video stream's packets and measures the
// time from the earliest to the end of the latest (0 without timestamps).
func measureTimeline(ctx context.Context, path string) (frames int, seconds float64, err error) {
	args := append([]string{"-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0"},
		restrictedInput("file", sourceDemuxers, path)...)
	cmd := exec.CommandContext(ctx, findFfprobe(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, 0, fmt.Errorf("ffprobe timeline failed: %w", err)
	}
	first, last := math.Inf(1), math.Inf(-1)
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		if lines.Text() == "" {
			continue
		}
		frames++
		pts, rest, _ := strings.Cut(lines.Text(), ",")
		start, parseErr := strconv.ParseFloat(pts, 64)
		if parseErr != nil || math.IsNaN(start) || math.IsInf(start, 0) {
			continue // "N/A": the packet has no timestamp
		}
		duration, _, _ := strings.Cut(rest, ",")
		first = math.Min(first, start)
		last = math.Max(last, start+usableDuration(duration))
	}
	scanErr := lines.Err()
	if scanErr != nil {
		_ = cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil {
		return 0, 0, fmt.Errorf("ffprobe timeline failed: %w\nstderr: %s", err, tail(stderr.String(), 1000))
	}
	if scanErr != nil {
		return 0, 0, fmt.Errorf("reading ffprobe timeline: %w", scanErr)
	}
	return frames, math.Max(0, last-first), nil
}

// outputFrameRateLimit is the highest frame rate a source may be encoded at.
//
// ffmpeg writes HLS at a constant rate, repeating frames to fill the gaps of a
// sparse or variable-rate source. Sparse is ordinary (slides, a still screen)
// and repeats at an ordinary rate cost less than real video of that length, so
// a source is never refused for it. What must be bounded is the rate itself,
// which ffmpeg guesses from the closest-spaced timestamps and can put far above
// what the source holds.
//
// The limit leaves alone any rate up to 60, any rate up to 240 while the whole
// output stays under six hours' worth of frames at 60, and any rate that at
// least half of the source's own frames bear out.
func outputFrameRateLimit(frames int, seconds float64) float64 {
	if seconds <= 0 {
		return highestFrameRate
	}
	limit := min(highestFrameRate, max(usualFrameRate, unquestionedFrameCount/seconds))
	return max(limit, 2*float64(frames)/seconds)
}

// encodeReadLimit is where an encode stops reading a source: past everything the
// limit allows, so that reaching it can only mean the source is too long.
func encodeReadLimit(maxSeconds int) int {
	if maxSeconds <= 0 {
		return 0
	}
	return maxSeconds + 2*timelineSlackSeconds
}

// checkEncodedLength refuses an encode that ran past the source limit although
// nothing known beforehand said the source was that long: encodeReadLimit cut
// it, and publishing it would silently drop the rest of the video.
func checkEncodedLength(outputDir, rung string, maxSeconds int) error {
	if maxSeconds <= 0 {
		return nil
	}
	playlist, err := os.ReadFile(filepath.Join(outputDir, rung, "index.m3u8"))
	if err != nil {
		return err
	}
	encoded := 0.0
	for _, s := range parseMediaPlaylist(playlist).segments {
		encoded += s.duration
	}
	if exceedsSourceLimit(encoded-timelineSlackSeconds, maxSeconds) {
		return fmt.Errorf("source is too long: it runs past MAX_SOURCE_DURATION_SECONDS (%d), whatever length it reports", maxSeconds)
	}
	return nil
}
