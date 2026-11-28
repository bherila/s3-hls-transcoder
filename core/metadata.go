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

// OutputMetadata is written to by-id/<contentID>/metadata.json.
type OutputMetadata struct {
	ContentID      string          `json:"contentId"`
	EncoderVersion string          `json:"encoderVersion"`
	EncodedAt      string          `json:"encodedAt"`
	Source         MetadataSource  `json:"source"`
	Ladder         []LadderRung    `json:"ladder"`
	Analysis       *OutputAnalysis `json:"analysis,omitempty"`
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
