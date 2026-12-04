package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Source exclusion markers let an app withdraw a source it must keep (for
// example, an upload a moderation workflow rejected, which retention rules
// forbid deleting). The app writes <excludePrefix><sourceKey>.json to the
// source bucket; while it exists, the source is never processed, and the
// cleanup pass treats it as deleted. The marker body is ignored, and the
// transcoder never writes or deletes markers. See SPEC.md §1.1a.

const exclusionMarkerSuffix = ".json"

// NormalizeExcludePrefix trims surrounding slashes and appends exactly one, so
// "excluded", "/excluded" and "excluded/" all name the same marker tree. An
// empty value disables exclusion; a value made only of slashes is an error.
func NormalizeExcludePrefix(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("must name a prefix, got %q", raw)
	}
	return trimmed + "/", nil
}

// ExclusionMarkerKey is the source-bucket key whose presence excludes
// sourceKey. prefix must already be normalized.
func ExclusionMarkerKey(prefix, sourceKey string) string {
	return prefix + sourceKey + exclusionMarkerSuffix
}

// ListExcludedSources lists every marker under prefix (paginated) and returns
// the set of source keys they exclude. Keys under the prefix that are not
// markers (no .json suffix) are ignored. Any listing error is returned: the
// caller must then fail closed and neither process nor clean up the pair.
func ListExcludedSources(ctx context.Context, client *s3.Client, bucket, prefix string) (map[string]bool, error) {
	excluded := map[string]bool{}
	for obj, err := range ScanSource(ctx, client, bucket, ScanOptions{
		Prefix: prefix, Filter: func(key string) bool { return strings.HasSuffix(key, exclusionMarkerSuffix) },
	}) {
		if err != nil {
			return nil, err
		}
		if sourceKey := strings.TrimSuffix(strings.TrimPrefix(obj.Key, prefix), exclusionMarkerSuffix); sourceKey != "" {
			excluded[sourceKey] = true
		}
	}
	return excluded, nil
}

// validateExcludePrefixes rejects an exclude prefix equal to its pair's source
// prefix, and returns a warning for one that lies inside the scanned prefix:
// harmless, because markers end in .json and so are never treated as video or
// image sources, but every scan and cleanup listing then pages through them.
func validateExcludePrefixes(pairs []BucketPair) ([]string, error) {
	var warnings []string
	for i, pair := range pairs {
		exclude := pair.Source.ExcludePrefix
		if exclude == "" {
			continue
		}
		if source, _ := NormalizeExcludePrefix(pair.Source.Prefix); source == exclude {
			return nil, fmt.Errorf("configuration error: pairs[%d] source excludePrefix %q equals the source prefix %q; exclusion markers need a prefix of their own",
				i, exclude, pair.Source.Prefix)
		}
		if strings.HasPrefix(exclude, pair.Source.Prefix) {
			warnings = append(warnings, fmt.Sprintf("pairs[%d] source excludePrefix %q lies inside the scanned source prefix %q: markers are listed by every scan but never processed as sources (they end in .json)",
				i, exclude, pair.Source.Prefix))
		}
	}
	return warnings, nil
}
