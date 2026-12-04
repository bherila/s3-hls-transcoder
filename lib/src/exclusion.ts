import type { S3Client } from "@aws-sdk/client-s3";

import type { BucketPair } from "./config.js";
import { scanSource } from "./scanner.js";

/**
 * Source exclusion markers let an app withdraw a source it must keep (for
 * example, an upload a moderation workflow rejected, which retention rules
 * forbid deleting). The app writes `<excludePrefix><sourceKey>.json` to the
 * source bucket; while it exists, the source is never processed, and the
 * cleanup pass treats it as deleted. The marker body is ignored, and the
 * transcoder never writes or deletes markers. See SPEC.md §1.1a.
 */

const MARKER_SUFFIX = ".json";

/**
 * Trims surrounding slashes and appends exactly one, so "excluded",
 * "/excluded" and "excluded/" all name the same marker tree. Returns undefined
 * for an empty value (feature off); throws for a value made only of slashes.
 */
export function normalizeExcludePrefix(raw: string | undefined, name: string): string | undefined {
  if (!raw) return undefined;
  const trimmed = raw.replace(/^\/+|\/+$/g, "");
  if (!trimmed) throw new Error(`${name} must name a prefix, got ${JSON.stringify(raw)}`);
  return `${trimmed}/`;
}

/** The source-bucket key whose presence excludes `sourceKey`. */
export function exclusionMarkerKey(excludePrefix: string, sourceKey: string): string {
  return `${excludePrefix}${sourceKey}${MARKER_SUFFIX}`;
}

/**
 * Lists every marker under `excludePrefix` (paginated) and returns the source
 * keys they exclude. Keys under the prefix without a `.json` suffix are
 * ignored. A listing error propagates: the caller must then fail closed and
 * neither process nor clean up the pair.
 */
export async function listExcludedSources(
  client: S3Client,
  bucket: string,
  excludePrefix: string,
): Promise<Set<string>> {
  const excluded = new Set<string>();
  for await (const obj of scanSource(client, bucket, {
    prefix: excludePrefix,
    filter: (key) => key.endsWith(MARKER_SUFFIX),
  })) {
    const sourceKey = obj.key.slice(excludePrefix.length, obj.key.length - MARKER_SUFFIX.length);
    if (sourceKey) excluded.add(sourceKey);
  }
  return excluded;
}

/**
 * Rejects an exclude prefix equal to its pair's source prefix, and returns a
 * warning for one inside the scanned prefix: harmless, because markers end in
 * `.json` and so are never treated as video sources, but every scan and
 * cleanup listing then pages through them.
 */
export function validateExcludePrefixes(pairs: readonly BucketPair[]): string[] {
  const warnings: string[] = [];
  pairs.forEach((pair, i) => {
    const exclude = pair.source.excludePrefix;
    if (!exclude) return;
    const sourcePrefix = pair.source.prefix ?? "";
    const trimmedSource = sourcePrefix.replace(/^\/+|\/+$/g, "");
    if (trimmedSource && `${trimmedSource}/` === exclude) {
      throw new Error(
        `Configuration error: pairs[${i}] source excludePrefix '${exclude}' equals the source ` +
          `prefix '${sourcePrefix}'. Exclusion markers need a prefix of their own.`,
      );
    }
    if (exclude.startsWith(sourcePrefix)) {
      warnings.push(
        `pairs[${i}] source excludePrefix '${exclude}' lies inside the scanned source prefix ` +
          `'${sourcePrefix}': markers are listed by every scan but never processed as sources ` +
          `(they end in .json)`,
      );
    }
  });
  return warnings;
}
