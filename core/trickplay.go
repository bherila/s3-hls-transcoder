package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// TrickplayTrack in metadata.json commits a complete seek preview track.
type TrickplayTrack struct {
	VTT        string `json:"vtt"`
	Interval   int    `json:"interval"` // seconds
	TileWidth  int    `json:"tileWidth"`
	TileHeight int    `json:"tileHeight"`
}

const (
	sheetSide     = 10
	tilesPerSheet = sheetSide * sheetSide
	maxTiles      = 1000
)

func smallestVariant(variants []hlsVariant) (hlsVariant, bool) {
	var best hlsVariant
	for _, v := range variants {
		if v.width <= 0 || v.height <= 0 || max(v.width, v.height) > 8192 {
			continue
		}
		if best.uri == "" || v.width*v.height < best.width*best.height ||
			(v.width*v.height == best.width*best.height && v.bandwidth < best.bandwidth) {
			best = v
		}
	}
	return best, best.uri != ""
}

// Stream the init and one fragment at a time. Neither an unbounded local
// copy of the rendition nor an ffmpeg network/playlist reader is needed.
type fragmentReader struct {
	fetch   func(string) ([]byte, error)
	paths   []string
	current bytes.Reader
}

func (f *fragmentReader) Read(p []byte) (int, error) {
	if f.current.Len() == 0 && len(f.paths) > 0 {
		part, err := f.fetch(f.paths[0])
		if err != nil {
			return 0, err
		}
		if len(part) == 0 {
			return 0, fmt.Errorf("empty fragment %s", f.paths[0])
		}
		f.current.Reset(part)
		f.paths = f.paths[1:]
	}
	return f.current.Read(p)
}

func planTrickplay(v hlsVariant, durationMs, interval int) TrickplayTrack {
	if interval <= 0 {
		interval = 2
	}
	scale := math.Min(160/float64(v.width), 320/float64(v.height))
	return TrickplayTrack{
		VTT:        "trickplay/thumbnails.vtt",
		Interval:   max(interval, (durationMs+maxTiles*1000-1)/(maxTiles*1000)),
		TileWidth:  roundEven(float64(v.width) * scale),
		TileHeight: roundEven(float64(v.height) * scale),
	}
}

func vttTime(ms int) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

func (t TrickplayTrack) vtt(durationMs int) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n")
	step := t.Interval * 1000
	for i, start := 0, 0; start < durationMs; i, start = i+1, start+step {
		fmt.Fprintf(&b, "\n%s --> %s\nsprite-%d.jpg#xywh=%d,%d,%d,%d\n",
			vttTime(start), vttTime(min(start+step, durationMs)), i/tilesPerSheet,
			i%sheetSide*t.TileWidth, i/sheetSide%sheetSide*t.TileHeight, t.TileWidth, t.TileHeight)
	}
	return b.String()
}

// renderTrickplay consumes the same CMAF bytes locally before encryption or
// via the decrypting bucket reader for backfill. Never reapply crop or HDR.
// A stream longer than maxSeconds (0 is unlimited) is refused.
func renderTrickplay(ctx context.Context, get hlsObjectGetter, out string, interval, maxSeconds int) (*TrickplayTrack, error) {
	r, err := loadRendition(ctx, get, smallestVariant)
	if err != nil {
		return nil, err
	}
	last := r.media.segments[len(r.media.segments)-1]
	duration := last.start + last.duration
	if !(duration >= 0.001 && duration <= 100*3600-0.001) {
		return nil, fmt.Errorf("invalid preview duration %g", duration)
	}
	// The last segment may end a little after the source's own length.
	if exceedsSourceLimit(duration-timelineSlackSeconds, maxSeconds) {
		return nil, sourceTooLong(duration, maxSeconds)
	}
	durationMs := int(math.Round(duration * 1000))
	t := planTrickplay(r.variant, durationMs, interval)
	step := 1000 * t.Interval
	count := (durationMs + step - 1) / step
	if err := os.MkdirAll(out, 0755); err != nil {
		return nil, err
	}

	// Round timestamps up to pick the frame at the start of each interval,
	// even for sub-interval clips. Allow a final cloned sample for fractional
	// differences between EXTINF and decoded frame times, then trim exactly.
	filter := fmt.Sprintf("fps=1/%d:start_time=0:round=up,scale=%d:%d,setsar=1,tpad=stop_mode=clone:stop=1,trim=end_frame=%d,tile=%dx%d",
		t.Interval, t.TileWidth, t.TileHeight, count, sheetSide, sheetSide)
	args := append([]string{"-hide_banner", "-loglevel", "error", "-xerror", "-f", "mp4"},
		restrictedInput("pipe", renditionDemuxers, "pipe:0")...)
	args = append(args, "-map", "0:v:0", "-an", "-vf", filter,
		"-fps_mode", "passthrough", "-q:v", "4", "-start_number", "0", filepath.Join(out, "sprite-%d.jpg"))
	input := &fragmentReader{fetch: r.fetch, paths: r.media.paths()}
	if _, err := runAnalysisInput(ctx, findFfmpeg(), args, input, io.Discard, 0); err != nil {
		return nil, fmt.Errorf("render trickplay: %w", err)
	}
	for i := 0; i < count; i += tilesPerSheet {
		if _, err := os.Stat(filepath.Join(out, fmt.Sprintf("sprite-%d.jpg", i/tilesPerSheet))); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(out, filepath.Base(t.VTT)), []byte(t.vtt(durationMs)), 0644); err != nil {
		return nil, err
	}
	return &t, nil
}

func newTrickplayBackfill(max int) *analysisBackfill {
	return &analysisBackfill{
		max: max, purpose: LeasePurposeTrickplay, seen: map[string]bool{},
		current: func(md *OutputMetadata) bool { return md.Trickplay != nil },
		publish: backfillTrickplay,
	}
}

func backfillTrickplay(ctx context.Context, a pairArgs, c backfillCandidate, md *OutputMetadata, tempDir string) (bool, error) {
	if md.ContentID != c.contentID {
		return false, fmt.Errorf("metadata content ID mismatch")
	}
	out := filepath.Join(tempDir, "trickplay")
	track, err := renderTrickplay(ctx, bucketHLSGetter(a, c.contentID), out, a.cfg.TrickplayIntervalSeconds, a.cfg.MaxSourceDurationSeconds)
	if err != nil {
		return false, err
	}
	dest := a.pair.Dest.Bucket
	if _, err := UploadDirectory(ctx, a.destClient, dest, ByIDPrefix(c.contentID)+"trickplay/", out, 8); err != nil {
		return false, err
	}
	md.Trickplay = track
	if err := WriteMetadata(ctx, a.destClient, dest, *md); err != nil {
		return false, err
	}
	return true, nil
}
