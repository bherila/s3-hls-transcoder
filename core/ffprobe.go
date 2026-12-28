package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

// ProbeResult is the subset of ffprobe output we use.
type ProbeResult struct {
	// Width and Height are the display size: the coded size with the
	// stream's rotation applied (phones store portrait video as rotated
	// landscape frames).
	Width    int
	Height   int
	Rotation int
	// FrameWidth/FrameHeight are the decoded frame size with rotation applied
	// but without the SAR: the pixel grid ffmpeg filters (cropdetect, crop)
	// see. They equal Width/Height unless the pixels aren't square.
	FrameWidth  int
	FrameHeight int
	// Anamorphic is true when the stream's pixels aren't square (SAR ≠ 1:1);
	// Width already includes the SAR.
	Anamorphic bool
	// DurationSeconds is the container's stated length, 0 when it states none
	// that can be used (see usableDuration).
	DurationSeconds float64
	// Container is ffprobe's demuxer name ("mov,mp4,m4a,3gp,3g2,mj2").
	Container string
	// LongestSeconds is the longer of DurationSeconds and what the video's own
	// timestamps span, and MaxFrameRate the highest rate to encode at. Set by
	// probeLimitedSource only.
	LongestSeconds float64
	MaxFrameRate   float64
	BitrateKbps    *int
	VideoCodec     string
	AudioCodec     string
	HasAudio       bool
	// FrameRate is the video stream's frame rate as "num/den", or "" if unknown.
	FrameRate string
	// ColorTransfer, ColorPrimaries and ColorSpace are ffprobe's colour tags
	// ("arib-std-b67", "bt2020", "bt2020nc"); "" when untagged.
	ColorTransfer  string
	ColorPrimaries string
	ColorSpace     string
	// DolbyVisionProfile is the Dolby Vision configuration's profile, 0 when
	// the stream carries none.
	DolbyVisionProfile int
	// PixFmt is the decoded pixel format ("yuv420p", "yuv420p10le").
	PixFmt string
}

type ffprobeStream struct {
	CodecType string `json:"codec_type"`
	CodecName string `json:"codec_name"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	// SampleAspectRatio is the pixel shape, e.g. "32:27" for anamorphic
	// 720×480 shown at 16:9; "1:1", "0:1" or absent means square pixels.
	SampleAspectRatio string `json:"sample_aspect_ratio"`
	AvgFrameRate      string `json:"avg_frame_rate"`
	RFrameRate        string `json:"r_frame_rate"`
	ColorTransfer     string `json:"color_transfer"`
	ColorPrimaries    string `json:"color_primaries"`
	ColorSpace        string `json:"color_space"`
	PixFmt            string `json:"pix_fmt"`
	SideDataList      []struct {
		SideDataType string  `json:"side_data_type"`
		Rotation     float64 `json:"rotation"`
		DVProfile    int     `json:"dv_profile"`
	} `json:"side_data_list"`
	Tags struct {
		Rotate string `json:"rotate"`
	} `json:"tags"`
}

type ffprobeOutput struct {
	Streams []ffprobeStream `json:"streams"`
	Format  struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		BitRate    string `json:"bit_rate"`
	} `json:"format"`
}

// ProbeSource extracts resolution, duration, audio presence, and bitrate of a
// local file. A source that will be encoded or analysed goes through
// probeLimitedSource instead.
func ProbeSource(ctx context.Context, input string) (*ProbeResult, error) {
	args := append([]string{"-v", "error", "-print_format", "json", "-show_streams", "-show_format"},
		restrictedInput("file", sourceDemuxers, input)...)
	cmd := exec.CommandContext(ctx, findFfprobe(), args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffprobe failed: %w\nstderr: %s", err, tail(errb.String(), 1000))
	}

	return parseProbeOutput(out.Bytes(), input)
}

// parseProbeOutput turns ffprobe's JSON into a ProbeResult.
// Validate both the decoded frame and the square-pixel display before
// selecting any rungs. Include UHD 8K and its portrait equivalent.
func supportedVideoSize(w, h int) bool {
	return w > 0 && h > 0 && max(w, h) <= 8192 && w*h <= 8192*4320 && max(w, h) <= 6*min(w, h)
}

func parseProbeOutput(raw []byte, input string) (*ProbeResult, error) {
	var data ffprobeOutput
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("parsing ffprobe output: %w", err)
	}

	var video, audio *ffprobeStream
	for i := range data.Streams {
		switch data.Streams[i].CodecType {
		case "video":
			if video == nil {
				video = &data.Streams[i]
			}
		case "audio":
			if audio == nil {
				audio = &data.Streams[i]
			}
		}
	}
	if video == nil || video.Width == 0 || video.Height == 0 {
		return nil, fmt.Errorf("no video stream found in %s", input)
	}

	if !supportedVideoSize(video.Width, video.Height) {
		return nil, fmt.Errorf("unsupported video frame size %dx%d", video.Width, video.Height)
	}
	rotation := streamRotation(video)
	width, height := video.Width, video.Height
	// Non-square pixels: the display width is the coded width × SAR, which is
	// what the rungs must be sized from (FFmpeg: DAR = iw/ih × sar).
	anamorphic := false
	if num, den, ok := parseRatio(video.SampleAspectRatio); ok && num != den {
		displayWidth := math.Round(float64(width) * float64(num) / float64(den))
		if displayWidth > 8192 || !supportedVideoSize(int(displayWidth), height) {
			return nil, fmt.Errorf("unsupported video display size %.0fx%d", displayWidth, height)
		}
		width = int(displayWidth)
		anamorphic = true
	}
	frameWidth, frameHeight := video.Width, video.Height
	if rotation%180 != 0 {
		width, height = height, width
		frameWidth, frameHeight = frameHeight, frameWidth
	}
	res := &ProbeResult{
		Width:       width,
		Height:      height,
		FrameWidth:  frameWidth,
		FrameHeight: frameHeight,
		Rotation:    rotation,
		Anamorphic:  anamorphic,
		VideoCodec:  video.CodecName,
		HasAudio:    audio != nil,
		FrameRate:   streamFrameRate(video),

		DurationSeconds: usableDuration(data.Format.Duration),
		Container:       data.Format.FormatName,

		ColorTransfer:      colorTag(video.ColorTransfer),
		ColorPrimaries:     colorTag(video.ColorPrimaries),
		ColorSpace:         colorTag(video.ColorSpace),
		DolbyVisionProfile: dolbyVisionProfile(video),
		PixFmt:             video.PixFmt,
	}
	if data.Format.BitRate != "" {
		if br, err := strconv.ParseFloat(data.Format.BitRate, 64); err == nil {
			kbps := int(math.Round(br / 1000))
			res.BitrateKbps = &kbps
		}
	}
	if audio != nil {
		res.AudioCodec = audio.CodecName
	}
	return res, nil
}

// streamRotation returns the stream's display rotation in degrees, normalized
// to 0, 90, 180 or 270. Newer ffprobe reports it as Display Matrix side data,
// older versions as a "rotate" tag.
func streamRotation(s *ffprobeStream) int {
	deg := 0.0
	found := false
	for _, sd := range s.SideDataList {
		if sd.SideDataType == "Display Matrix" {
			deg, found = sd.Rotation, true
			break
		}
	}
	if !found && s.Tags.Rotate != "" {
		if v, err := strconv.ParseFloat(s.Tags.Rotate, 64); err == nil {
			deg = v
		}
	}
	r := int(math.Round(deg/90)) * 90 % 360
	if r < 0 {
		r += 360
	}
	return r
}

// streamFrameRate returns the average frame rate, falling back to the base
// rate, as "num/den". ffprobe reports "0/0" when it cannot tell.
func streamFrameRate(s *ffprobeStream) string {
	for _, raw := range []string{s.AvgFrameRate, s.RFrameRate} {
		if n, d, found := strings.Cut(raw, "/"); found {
			num, err1 := strconv.Atoi(n)
			den, err2 := strconv.Atoi(d)
			if err1 == nil && err2 == nil && num > 0 && den > 0 {
				return fmt.Sprintf("%d/%d", num, den)
			}
		}
	}
	return ""
}

// colorTag drops ffprobe's placeholders for an untagged property.
func colorTag(v string) string {
	switch v {
	case "unknown", "unspecified", "reserved":
		return ""
	}
	return v
}

// dolbyVisionProfile returns the stream's Dolby Vision profile, or 0.
func dolbyVisionProfile(s *ffprobeStream) int {
	for _, sd := range s.SideDataList {
		if sd.SideDataType == "DOVI configuration record" {
			return sd.DVProfile
		}
	}
	return 0
}

// parseRatio parses "num:den" with both parts positive.
func parseRatio(s string) (int, int, bool) {
	n, d, found := strings.Cut(s, ":")
	if !found {
		return 0, 0, false
	}
	num, err1 := strconv.Atoi(n)
	den, err2 := strconv.Atoi(d)
	if err1 != nil || err2 != nil || num <= 0 || den <= 0 {
		return 0, 0, false
	}
	return num, den, true
}
