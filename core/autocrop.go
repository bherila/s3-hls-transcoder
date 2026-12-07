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

// Automatic black-bar removal (AUTO_CROP). Some uploads carry black bars baked
// into the picture: a widescreen film letterboxed into 16:9, 4:3 video
// pillarboxed into 16:9, a portrait phone clip saved inside a landscape frame.
// The player already fits the frame to the screen, so baked-in bars shrink the
// picture for nothing. With AUTO_CROP=on the worker measures the bars with
// ffmpeg's cropdetect and encodes only the picture inside them.
//
// The measurement is deliberately conservative: it keeps the union of the
// picture seen in every sampled frame, so a frame whose content reaches into
// the "bars" (a title card, a bright flash, subtitles placed in the letterbox)
// keeps that area for the whole video. Frames with no picture at all (fades,
// black scenes) say nothing about the bars and are ignored. Narrow slivers are
// left alone, and a result that would keep implausibly little of the frame is
// discarded. The source is never modified; only the HLS output is cropped.

// AutoCropMode selects what the worker does about black bars.
type AutoCropMode string

const (
	// AutoCropOff neither measures nor removes bars.
	AutoCropOff AutoCropMode = "off"
	// AutoCropDetect measures bars and records them in metadata.json without
	// changing the output, so the detector can be checked against a library
	// before anything is cropped.
	AutoCropDetect AutoCropMode = "detect"
	// AutoCropOn measures bars and encodes the picture without them.
	AutoCropOn AutoCropMode = "on"
)

// AutoCropDetectorVersion identifies the detection rules below. A stored
// measurement from an older detector is measured again by the backfill.
const AutoCropDetectorVersion = 1

const (
	// cropdetectLimit is the luma level (0..1) at or below which a pixel counts
	// as black. ffmpeg's default; video black is 16/255.
	cropdetectLimit = 0.094
	// cropMinSamples is how many frames a measurement needs before it is
	// trusted. Keyframes are sampled first; a video with fewer is sampled at
	// cropFallbackFPS instead.
	cropMinSamples  = 5
	cropFallbackFPS = 8
	// cropMinBarFraction / cropMinBarPixels: a side is trimmed only when its
	// bar is at least this share of the frame's dimension and this many
	// pixels, so rounding noise and thin edge lines are left alone.
	cropMinBarFraction = 0.02
	cropMinBarPixels   = 8
	// cropMinKeepFraction / cropMinKeepPixels: a crop that would keep less of
	// either dimension than this is assumed to be a misreading (a mostly dark
	// video) and discarded.
	cropMinKeepFraction = 0.2
	cropMinKeepPixels   = 32
)

// ParseAutoCropMode parses an AUTO_CROP value. Empty means off.
func ParseAutoCropMode(raw string) (AutoCropMode, error) {
	switch AutoCropMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", AutoCropOff:
		return AutoCropOff, nil
	case AutoCropDetect:
		return AutoCropDetect, nil
	case AutoCropOn:
		return AutoCropOn, nil
	}
	return "", fmt.Errorf("must be off, detect or on, got %q", raw)
}

// CropBox is a rectangle in decoded-frame pixels: upright (rotation applied)
// but before any non-square pixels are stretched to display size. X, Y, Width
// and Height are even, as 4:2:0 chroma requires.
type CropBox struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Filter returns the ffmpeg crop filter for the box.
func (c CropBox) Filter() string {
	return fmt.Sprintf("crop=%d:%d:%d:%d", c.Width, c.Height, c.X, c.Y)
}

// AutoCropResult records a measurement in metadata.json (`autoCrop`).
type AutoCropResult struct {
	// Mode is the AUTO_CROP mode the content was measured under.
	Mode            AutoCropMode `json:"mode"`
	DetectorVersion int          `json:"detectorVersion"`
	// FrameWidth/FrameHeight are the decoded frame size Crop refers to.
	FrameWidth  int `json:"frameWidth"`
	FrameHeight int `json:"frameHeight"`
	// Samples is how many frames were examined.
	Samples int `json:"samples"`
	// Crop is the picture inside the bars, or null when there are no bars
	// worth removing (or too few frames with a picture to tell).
	Crop *CropBox `json:"crop"`
	// Applied says whether the HLS output was encoded from Crop.
	Applied bool `json:"applied"`
}

// AppliedCrop returns the crop the output was encoded with, or nil.
func (m *OutputMetadata) AppliedCrop() *CropBox {
	if m == nil || m.AutoCrop == nil || !m.AutoCrop.Applied {
		return nil
	}
	return m.AutoCrop.Crop
}

// autoCropStamp is what a mapping records once its content has been checked
// under mode (see SourceMapping.AutoCropCheck); empty when the mode is off.
func autoCropStamp(mode AutoCropMode) string {
	if mode == "" || mode == AutoCropOff {
		return ""
	}
	return fmt.Sprintf("%s/%d", mode, AutoCropDetectorVersion)
}

// cropSample is one frame's picture box from cropdetect, inclusive. A frame
// with no picture (all black) has x2 < x1 or y2 < y1.
type cropSample struct{ x1, y1, x2, y2 int }

func (s cropSample) empty() bool { return s.x2 < s.x1 || s.y2 < s.y1 }

// DetectAutoCrop measures input's black bars. frameW/frameH are the decoded,
// upright frame size (ProbeResult.FrameWidth/FrameHeight). input may be a
// local path or a URL ffmpeg can read; workDir holds a scratch file.
func DetectAutoCrop(ctx context.Context, input string, frameW, frameH int, workDir string) (*AutoCropResult, error) {
	samples, err := runCropdetect(ctx, input, true, workDir)
	if err != nil {
		return nil, err
	}
	if len(samples) < cropMinSamples {
		// Few keyframes (a short clip, or a sparse GOP): look at decoded
		// frames instead. Only short or unusual videos get here.
		if samples, err = runCropdetect(ctx, input, false, workDir); err != nil {
			return nil, err
		}
	}
	return &AutoCropResult{
		DetectorVersion: AutoCropDetectorVersion,
		FrameWidth:      frameW, FrameHeight: frameH,
		Samples: len(samples),
		Crop:    decideCrop(samples, frameW, frameH),
	}, nil
}

func runCropdetect(ctx context.Context, input string, keyframesOnly bool, workDir string) ([]cropSample, error) {
	metaPath := filepath.Join(workDir, "cropdetect.txt")
	defer os.Remove(metaPath)

	// reset=1: every frame is measured on its own (the union is taken here,
	// where empty frames can be told apart); skip=0: keep the first frames.
	filters := []string{
		fmt.Sprintf("cropdetect=limit=%s:round=1:reset=1:skip=0", formatFloat(cropdetectLimit)),
		"metadata=mode=print:file=" + filterPath(metaPath),
	}
	args := []string{"-hide_banner", "-nostats", "-loglevel", "error"}
	if keyframesOnly {
		args = append(args, "-skip_frame", "nokey")
	} else {
		filters = append([]string{fmt.Sprintf("fps=%d", cropFallbackFPS)}, filters...)
	}
	args = append(args, "-i", input, "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", strings.Join(filters, ","), "-f", "null", "-")
	cmd := exec.CommandContext(ctx, findFfmpeg(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg cropdetect failed: %w\nstderr: %s", err, tail(stderr.String(), 1000))
	}
	printed, err := os.ReadFile(metaPath)
	if os.IsNotExist(err) {
		return nil, nil // no frame decoded
	}
	if err != nil {
		return nil, err
	}
	return parseCropdetect(printed), nil
}

// parseCropdetect reads the per-frame lavfi.cropdetect.{x1,y1,x2,y2} values
// the metadata filter printed. A frame missing any of them is skipped.
func parseCropdetect(printed []byte) []cropSample {
	var out []cropSample
	var cur map[string]int
	flush := func() {
		if cur == nil {
			return
		}
		x1, ok1 := cur["x1"]
		y1, ok2 := cur["y1"]
		x2, ok3 := cur["x2"]
		y2, ok4 := cur["y2"]
		if ok1 && ok2 && ok3 && ok4 {
			out = append(out, cropSample{x1, y1, x2, y2})
		}
		cur = nil
	}
	sc := bufio.NewScanner(bytes.NewReader(printed))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "frame:") {
			flush()
			cur = map[string]int{}
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "lavfi.cropdetect."), "=")
		if !ok || cur == nil || len(key) != 2 {
			continue
		}
		if n, err := strconv.Atoi(val); err == nil {
			cur[key] = n
		}
	}
	flush()
	return out
}

// decideCrop turns per-frame picture boxes into the crop to apply, or nil.
// See the file comment for the rules.
func decideCrop(samples []cropSample, w, h int) *CropBox {
	if w <= 0 || h <= 0 {
		return nil
	}
	x1, y1, x2, y2 := w, h, -1, -1
	seen := 0
	for _, s := range samples {
		if s.empty() {
			continue
		}
		seen++
		x1, y1 = min(x1, max(s.x1, 0)), min(y1, max(s.y1, 0))
		x2, y2 = max(x2, min(s.x2, w-1)), max(y2, min(s.y2, h-1))
	}
	if seen < cropMinSamples {
		return nil
	}

	left, right := barToTrim(x1, w), barToTrim(w-1-x2, w)
	top, bottom := barToTrim(y1, h), barToTrim(h-1-y2, h)
	if left == 0 && right == 0 && top == 0 && bottom == 0 {
		return nil
	}

	// Round outward to even edges: never into the picture.
	x, y := left-left%2, top-top%2
	endX, endY := ceilEvenWithin(w-right, w), ceilEvenWithin(h-bottom, h)
	box := CropBox{X: x, Y: y, Width: endX - x, Height: endY - y}
	if box.Width%2 != 0 {
		box.Width-- // only an odd-sized frame's last column, which 4:2:0 output drops anyway
	}
	if box.Height%2 != 0 {
		box.Height--
	}
	if box.Width < cropMinKeepPixels || box.Height < cropMinKeepPixels ||
		float64(box.Width) < cropMinKeepFraction*float64(w) || float64(box.Height) < cropMinKeepFraction*float64(h) {
		return nil
	}
	if box.Width == floorEven(w) && box.Height == floorEven(h) {
		return nil // rounding left nothing to trim
	}
	return &box
}

// barToTrim returns bar when it is wide enough to remove, else 0.
func barToTrim(bar, dim int) int {
	if bar < cropMinBarPixels || float64(bar) < cropMinBarFraction*float64(dim) {
		return 0
	}
	return bar
}

func ceilEvenWithin(v, limit int) int {
	if v%2 != 0 {
		v++
	}
	return min(v, limit)
}

// croppedDisplaySize is the display size of box within a source whose decoded
// frame is frameW×frameH and whose display size is dispW×dispH (they differ
// for non-square pixels).
func croppedDisplaySize(box CropBox, frameW, frameH, dispW, dispH int) (int, int) {
	if frameW <= 0 || frameH <= 0 {
		return box.Width, box.Height
	}
	return int(math.Round(float64(box.Width) * float64(dispW) / float64(frameW))),
		int(math.Round(float64(box.Height) * float64(dispH) / float64(frameH)))
}

// croppedLadder resizes a ladder chosen for the full dispW×dispH frame to the
// cropped cropW×cropH picture, keeping each rung's scale factor: the picture
// keeps the resolution it would have had inside its bars and only the bars go.
// (Choosing rungs from the cropped size instead would drop a letterboxed
// 1920×1080 film, 1920×804 once cropped, to the 720p rung.) Bitrates stay as
// they were: the bars cost almost nothing to encode.
func croppedLadder(ladder []LadderRung, dispW, dispH, cropW, cropH int) []LadderRung {
	out := make([]LadderRung, len(ladder))
	for i, r := range ladder {
		r.Width = min(roundEven(float64(r.Width)*float64(cropW)/float64(dispW)), floorEven(cropW))
		r.Height = min(roundEven(float64(r.Height)*float64(cropH)/float64(dispH)), floorEven(cropH))
		out[i] = r
	}
	return out
}
