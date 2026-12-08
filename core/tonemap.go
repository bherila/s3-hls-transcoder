package core

import "fmt"

// HDR transfer characteristics as ffprobe names them. Phones record HLG
// (iPhone, including Dolby Vision 8.4, whose base layer is HLG) or PQ/HDR10.
const (
	TransferHLG = "arib-std-b67"
	TransferPQ  = "smpte2084"
)

// dolbyVisionIPTPQ is the Dolby Vision profile with no backward-compatible
// base layer (IPTPQc2). zscale cannot convert it; it is left as before.
const dolbyVisionIPTPQ = 5

// IsHDR reports whether the source uses an HDR transfer function.
func (p *ProbeResult) IsHDR() bool {
	return p.ColorTransfer == TransferHLG || p.ColorTransfer == TransferPQ
}

// ToneMappable reports whether the renditions should be tone-mapped to SDR.
func (p *ProbeResult) ToneMappable() bool {
	return p.IsHDR() && p.DolbyVisionProfile != dolbyVisionIPTPQ
}

// NeedsYUV420 reports whether the decoded frames must be converted for the
// ladder's H.264 Main profile, which takes only 8-bit 4:2:0: libx264 refuses
// a 10-bit or 4:2:2 picture rather than converting it ("main profile doesn't
// support a bit depth of 10"). An unknown format is left alone.
func (p *ProbeResult) NeedsYUV420() bool {
	switch p.PixFmt {
	case "", "yuv420p", "yuvj420p":
		return false
	}
	return true
}

// ToneMapFilter returns the filter chain that converts an HDR picture with
// the given transfer to 8-bit SDR BT.709 (tv range), or "" for any other
// transfer. When width and height are positive the picture is also resized
// to that size in the same step, so the float conversion runs at the size of
// the largest rendition instead of the source's (a 4K source costs a quarter
// as much).
//
// Mobius is linear through most of the SDR range and rolls off only the
// highlights, so a phone's diffuse white (203 nits, BT.2408) lands near SDR
// white and midtones keep their brightness; Hable darkened a test pattern's
// mean luma by about a fifth.
//
// BT.2020 primaries and matrix are assumed: HLG and PQ sources from cameras
// and phones always use them, and untagged values would otherwise stop zscale.
func ToneMapFilter(transfer string, width, height int) string {
	if transfer != TransferHLG && transfer != TransferPQ {
		return ""
	}
	size := ""
	if width > 0 && height > 0 {
		size = fmt.Sprintf("w=%d:h=%d:f=lanczos:", width, height)
	}
	return "zscale=" + size + "tin=" + transfer + ":pin=bt2020:min=bt2020nc:t=linear:npl=100," +
		"format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=mobius:desat=0," +
		"zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
}

// bt709OutputArgs tags every output stream as BT.709 so players apply no
// second conversion to tone-mapped renditions.
var bt709OutputArgs = []string{"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709"}

// SceneToneMap returns the chain scene thumbnails need to match the published
// renditions: tone-mapped exactly when the renditions were.
func (m *OutputMetadata) SceneToneMap() string {
	if m == nil || !m.ToneMapped {
		return ""
	}
	return ToneMapFilter(m.Source.ColorTransfer, 0, 0)
}
