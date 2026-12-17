package core

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// MetadataSource captures the probed source characteristics.
type MetadataSource struct {
	Width           int     `json:"width"`
	Height          int     `json:"height"`
	DurationSeconds float64 `json:"durationSeconds"`
	BitrateKbps     *int    `json:"bitrateKbps,omitempty"`
	// FrameRate is the probed average frame rate as a rational ("30000/1001"),
	// so players can step one frame at a time. Empty when ffprobe reports none.
	FrameRate string `json:"frameRate,omitempty"`
	// ColorTransfer and ColorPrimaries are the source's colour tags as ffprobe
	// names them ("arib-std-b67", "bt2020"); absent when untagged.
	ColorTransfer  string `json:"colorTransfer,omitempty"`
	ColorPrimaries string `json:"colorPrimaries,omitempty"`
	// HDR is true when the source uses an HDR transfer (HLG or PQ), whether or
	// not the renditions were tone-mapped (see OutputMetadata.ToneMapped).
	HDR bool `json:"hdr,omitempty"`
	// DolbyVisionProfile is the source's Dolby Vision profile, if any.
	DolbyVisionProfile int `json:"dolbyVisionProfile,omitempty"`
}

// SceneAnalysisRef points at a content's scenes.json. Its presence in
// metadata.json is the commit marker: everything the analysis names exists.
type SceneAnalysisRef struct {
	Key             string `json:"key"`
	DetectorVersion int    `json:"detectorVersion"`
}

// OutputAnalysis lists optional analyses of the content.
type OutputAnalysis struct {
	Scenes *SceneAnalysisRef `json:"scenes,omitempty"`
}

// MetadataPerceptualMatch is one advisory perceptual match recorded at encode
// time: another content in the same destination whose video signature was at
// least PERCEPTUAL_THRESHOLD similar. It proves nothing about ownership.
type MetadataPerceptualMatch struct {
	ContentID  string  `json:"contentId"`
	Similarity float64 `json:"similarity"`
}

// OutputMetadata is written to by-id/<contentID>/metadata.json.
type OutputMetadata struct {
	Trickplay      *TrickplayTrack     `json:"trickplay,omitempty"`
	Encryption     *EncryptionMetadata `json:"encryption,omitempty"`
	ContentID      string              `json:"contentId"`
	EncoderVersion string              `json:"encoderVersion"`
	EncodedAt      string              `json:"encodedAt"`
	Source         MetadataSource      `json:"source"`
	Ladder         []LadderRung        `json:"ladder"`
	Analysis       *OutputAnalysis     `json:"analysis,omitempty"`
	// PerceptualMatches lists earlier-encoded content that looked the same at
	// encode time, highest similarity first. nil (absent) means an encoder that
	// predates the field; an empty list means checked, none found. Advisory
	// only: consumers must filter to content they may relate (see SPEC §5).
	PerceptualMatches *[]MetadataPerceptualMatch `json:"perceptualMatches,omitempty"`
	// AutoCrop is the black-bar measurement (AUTO_CROP=detect or on); absent
	// when the content was never measured. When Applied, Ladder describes the
	// cropped picture and every rendition, scene thumbnail and frame shows it.
	AutoCrop *AutoCropResult `json:"autoCrop,omitempty"`
	// ToneMapped is true when an HDR source was converted to SDR BT.709 for
	// the renditions, scene thumbnails and frames. An HDR source that is not
	// tone-mapped (Dolby Vision profile 5) has source.hdr without this.
	ToneMapped bool `json:"toneMapped,omitempty"`
}

// HasCurrentSceneAnalysis reports whether the metadata points at a scene
// analysis from the current detector.
func (m *OutputMetadata) HasCurrentSceneAnalysis() bool {
	return m != nil && m.Analysis != nil && m.Analysis.Scenes != nil &&
		m.Analysis.Scenes.DetectorVersion >= SceneDetectorVersion
}

// ReadMetadata returns a content ID's metadata, or nil if none exists.
func ReadMetadata(ctx context.Context, client *s3.Client, bucket, contentID string) (*OutputMetadata, error) {
	return getJSONObject[OutputMetadata](ctx, client, bucket, MetadataKey(contentID))
}

// WriteMetadata writes a content ID's metadata.json.
func WriteMetadata(ctx context.Context, client *s3.Client, bucket string, m OutputMetadata) error {
	return putJSONObject(ctx, client, bucket, MetadataKey(m.ContentID), m)
}
