import type { S3Client } from "@aws-sdk/client-s3";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";

import type { BucketPair, Config } from "./config.js";
import { runCleanupPass } from "./cleanup.js";
import { byIdPrefix, formatContentId, masterPlaylistKey } from "./contentId.js";
import { transcodedOutputExists } from "./dest.js";
import { downloadAndHash } from "./download.js";
import { listExcludedSources } from "./exclusion.js";
import type { ProbeResult } from "./ffmpeg/probe.js";
import { probeSource } from "./ffmpeg/probe.js";
import { transcodeToHls } from "./ffmpeg/transcode.js";
import { fingerprintVideo, serializeFingerprint } from "./fingerprint.js";
import {
  findPerceptualMatches,
  metadataMatches,
  uploadFingerprint,
  upsertIndexEntry,
  type FingerprintIndexEntry,
} from "./fingerprintIndex.js";
import { acquireLease } from "./lease.js";
import { acquireLock, computeBudgetSeconds, computeLockTtlSeconds } from "./lock.js";
import type { Logger } from "./logger.js";
import { isCachedMapping, readMapping, writeMapping, type SourceMapping } from "./mapping.js";
import { addRef, removeRef } from "./refs.js";
import { writeMetadata, type OutputMetadata } from "./metadata.js";
import { createS3Client } from "./s3.js";
import { scanSource, type SourceObject, type ScanOptions } from "./scanner.js";
import { uploadDirectory } from "./uploader.js";
import { computeEffectiveLadder } from "./ladder.js";
import { VERSION } from "./version.js";

export interface OrchestratorOptions {
  config: Config;
  logger: Logger;
}

export interface RunSummary {
  processed: number;
  cached: number;
  deduped: number;
  busy: number;
  failed: number;
  durationMs: number;
  pairsProcessed: number;
  totalPairs: number;
  /**
   * Sources skipped because an exclusion marker names them. Present only when
   * some pair has an exclude prefix configured.
   */
  excluded?: number;
}

/**
 * Runs all configured bucket pairs sequentially, sharing the runtime budget.
 * Each pair acquires its own global lock on its destination bucket; lock
 * collisions skip that pair's run, not subsequent pairs.
 */
export async function runOnce(opts: OrchestratorOptions): Promise<RunSummary> {
  const { config, logger } = opts;
  const startedAt = Date.now();
  for (const warning of config.warnings ?? []) {
    logger.warn("configuration warning", { warning });
  }

  const lockTtl = computeLockTtlSeconds(config.maxRuntimeSeconds, config.lockTtlMultiplier);
  const budget = computeBudgetSeconds(config.maxRuntimeSeconds, config.budgetMultiplier);
  const budgetEndsAt = startedAt + budget * 1000;

  let processed = 0;
  let cached = 0;
  let deduped = 0;
  let busy = 0;
  let failed = 0;
  let excluded = 0;
  let pairsProcessed = 0;

  for (let i = 0; i < config.pairs.length; i++) {
    const pair = config.pairs[i]!;
    if (Date.now() > budgetEndsAt) {
      logger.info("budget exhausted before processing remaining pairs", {
        completedPairs: i,
        totalPairs: config.pairs.length,
      });
      break;
    }

    const sourceClient = createS3Client(pair.source);
    const destClient = createS3Client(pair.dest);

    try {
      const result = await runPair({
        pair,
        config,
        logger,
        sourceClient,
        destClient,
        lockTtlSeconds: lockTtl,
        budgetEndsAt,
        pairIndex: i,
      });
      processed += result.processed;
      cached += result.cached;
      deduped += result.deduped;
      busy += result.busy;
      failed += result.failed;
      excluded += result.excluded;
      if (result.acquiredLock) pairsProcessed++;
    } catch (err) {
      failed++;
      logger.error("pair processing failed", {
        pairIndex: i,
        sourceBucket: pair.source.bucket,
        destBucket: pair.dest.bucket,
        error: err instanceof Error ? err.message : String(err),
      });
    } finally {
      sourceClient.destroy();
      destClient.destroy();
    }
  }

  const summary: RunSummary = {
    processed,
    cached,
    deduped,
    busy,
    failed,
    durationMs: Date.now() - startedAt,
    pairsProcessed,
    totalPairs: config.pairs.length,
    ...(config.pairs.some((p) => p.source.excludePrefix) ? { excluded } : {}),
  };
  logger.info("run complete", { ...summary });
  return summary;
}

interface PairResult {
  processed: number;
  cached: number;
  deduped: number;
  busy: number;
  failed: number;
  excluded: number;
  acquiredLock: boolean;
}

async function runPair(args: {
  pair: BucketPair;
  config: Config;
  logger: Logger;
  sourceClient: S3Client;
  destClient: S3Client;
  lockTtlSeconds: number;
  budgetEndsAt: number;
  pairIndex: number;
}): Promise<PairResult> {
  const {
    pair,
    config,
    logger,
    sourceClient,
    destClient,
    lockTtlSeconds,
    budgetEndsAt,
    pairIndex,
  } = args;

  const lock = await acquireLock({
    client: destClient,
    bucket: pair.dest.bucket,
    platform: config.platform,
    maxRuntimeSeconds: config.maxRuntimeSeconds,
    lockTtlSeconds,
    logger,
  });
  if (!lock) {
    return {
      processed: 0,
      cached: 0,
      deduped: 0,
      busy: 0,
      failed: 0,
      excluded: 0,
      acquiredLock: false,
    };
  }

  let processed = 0;
  let cached = 0;
  let deduped = 0;
  let busy = 0;
  let failed = 0;
  let excluded = 0;

  try {
    logger.info("starting pair", {
      pairIndex,
      sourceBucket: pair.source.bucket,
      destBucket: pair.dest.bucket,
      ...(pair.source.prefix ? { sourcePrefix: pair.source.prefix } : {}),
    });

    // Exclusion markers are listed in full once per pass. A pair whose markers
    // cannot be read is neither processed nor cleaned up: guessing "nothing
    // excluded" would re-encode a withdrawn source, or count it as live and
    // keep its output.
    let excludedSources: Set<string> | undefined;
    const excludePrefix = pair.source.excludePrefix;
    if (excludePrefix) {
      try {
        excludedSources = await listExcludedSources(
          sourceClient,
          pair.source.bucket,
          excludePrefix,
        );
      } catch (err) {
        logger.error("failed to list source exclusion markers; skipping pair this pass", {
          pairIndex,
          excludePrefix,
          error: err instanceof Error ? err.message : String(err),
        });
        return { processed, cached, deduped, busy, failed: 1, excluded, acquiredLock: true };
      }
      logger.info("source exclusion markers listed", {
        pairIndex,
        excludePrefix,
        excluded: excludedSources.size,
      });
    }

    const scanOpts: ScanOptions = {};
    if (pair.source.prefix) scanOpts.prefix = pair.source.prefix;

    for await (const source of scanSource(sourceClient, pair.source.bucket, scanOpts)) {
      if (Date.now() > budgetEndsAt) {
        logger.info("budget exhausted in pair", {
          pairIndex,
          processed,
          cached,
          deduped,
          busy,
          failed,
        });
        break;
      }
      if (excludedSources?.has(source.key)) {
        // Withdrawn by the app: no download, mapping or fingerprint.
        excluded++;
        logger.debug("skipping excluded source", { sourceKey: source.key });
        continue;
      }
      try {
        const result = await processSource({
          source,
          pair,
          config,
          sourceClient,
          destClient,
          logger,
          budgetEndsAt,
        });
        if (result === "transcoded") processed++;
        else if (result === "deduped") deduped++;
        else if (result === "cached") cached++;
        else if (result === "lease-busy") busy++;
      } catch (err) {
        failed++;
        logger.error("source processing failed", {
          pairIndex,
          sourceKey: source.key,
          error: err instanceof Error ? err.message : String(err),
          stack: err instanceof Error ? err.stack : undefined,
        });
      }
    }

    // Cleanup pass (refcount-aware orphan GC) — runs after transcoding so
    // any new mappings just written are already counted in refs. Best-effort:
    // failures are logged but don't fail the pair.
    if (config.cleanupDeletedSources && Date.now() < budgetEndsAt) {
      try {
        await runCleanupPass({
          sourceClient,
          destClient,
          sourceBucket: pair.source.bucket,
          sourceEndpoint: pair.source.endpoint,
          destBucket: pair.dest.bucket,
          ...(pair.source.prefix ? { sourcePrefix: pair.source.prefix } : {}),
          ...(excludedSources ? { excludedSources } : {}),
          logger,
          dryRun: config.cleanupDryRun,
        });
      } catch (err) {
        logger.error("cleanup pass failed", {
          pairIndex,
          error: err instanceof Error ? err.message : String(err),
        });
      }
    }
  } finally {
    await lock.release();
  }

  return { processed, cached, deduped, busy, failed, excluded, acquiredLock: true };
}

type ProcessResult = "transcoded" | "deduped" | "cached" | "lease-busy";

async function processSource(args: {
  source: SourceObject;
  pair: BucketPair;
  config: Config;
  sourceClient: S3Client;
  destClient: S3Client;
  logger: Logger;
  budgetEndsAt: number;
}): Promise<ProcessResult> {
  const { source, pair, config, sourceClient, destClient, logger, budgetEndsAt } = args;

  // 1. Mapping cache check.
  const existing = await readMapping(destClient, pair.dest.bucket, source.key);
  if (isCachedMapping(existing, { etag: source.etag, size: source.size })) {
    logger.debug("mapping cache hit", { sourceKey: source.key });
    return "cached";
  }

  if (source.size > config.maxSourceSizeBytes) {
    throw new Error(
      `Source object exceeds max size (${source.size} > ${config.maxSourceSizeBytes} bytes)`,
    );
  }

  const tempDir = await mkdtemp(path.join(tmpdir(), "transcoder-"));
  try {
    const localSource = path.join(tempDir, "source");

    // 2. Download + hash.
    logger.info("downloading", { sourceKey: source.key, sizeBytes: source.size });
    const { sha256, bytes } = await downloadAndHash(
      sourceClient,
      pair.source.bucket,
      source.key,
      localSource,
      { maxBytes: config.maxSourceSizeBytes },
    );
    if (bytes !== source.size) {
      logger.warn("downloaded size differs from listing", {
        sourceKey: source.key,
        listed: source.size,
        downloaded: bytes,
      });
    }
    const contentId = formatContentId("sha256", sha256);

    // 3. Byte-hash dedup.
    if (await transcodedOutputExists(destClient, pair.dest.bucket, contentId)) {
      logger.info("byte-hash dedup hit", { sourceKey: source.key, contentId });
      await writeMappingWithRefs({
        client: destClient,
        bucket: pair.dest.bucket,
        mapping: buildMapping(source, pair, contentId),
        previous: existing,
        contentPreexisting: true,
        logger,
      });
      return "deduped";
    }

    // 4. Per-video lease.
    const lease = await acquireLease({
      client: destClient,
      bucket: pair.dest.bucket,
      contentId,
      platform: config.platform,
      maxRuntimeSeconds: config.maxRuntimeSeconds,
      lockTtlSeconds: computeLockTtlSeconds(config.maxRuntimeSeconds, config.lockTtlMultiplier),
      logger,
    });
    if (!lease) {
      logger.info("per-video lease busy; skipping", { sourceKey: source.key, contentId });
      return "lease-busy";
    }

    try {
      // 5. Probe.
      const probe = await probeSource(
        localSource,
        remainingBudgetMs(budgetEndsAt, "probing source"),
      );
      logger.info("probed source", {
        sourceKey: source.key,
        width: probe.width,
        height: probe.height,
        durationSeconds: Math.round(probe.durationSeconds),
        hasAudio: probe.hasAudio,
      });

      if (probe.durationSeconds > config.maxVideoDurationSeconds) {
        throw new Error(
          `Source duration exceeds max (${probe.durationSeconds} > ${config.maxVideoDurationSeconds} seconds)`,
        );
      }
      ensureBudgetRemaining(budgetEndsAt, "probing source");

      // 6. Effective ladder.
      const effectiveLadder = computeEffectiveLadder(
        config.ladder,
        probe.width,
        probe.height,
        probe.bitrateKbps,
        probe.videoCodec,
      );
      logger.info("effective ladder", { rungs: effectiveLadder.map((r) => r.name) });

      // 7. Perceptual fingerprint.
      const fingerprint = await fingerprintVideo(localSource, {
        maxFrames: Math.ceil(config.maxVideoDurationSeconds / 2),
        timeoutMs: remainingBudgetMs(budgetEndsAt, "fingerprinting source"),
      });
      ensureBudgetRemaining(budgetEndsAt, "fingerprinting source");

      // 8. Perceptual matches (advisory only): logged and recorded in
      // metadata.json for an ownership-aware consumer, never acted on here.
      const matches = await findPerceptualMatches(
        destClient,
        pair.dest.bucket,
        contentId,
        fingerprint,
        config.perceptualThreshold,
      );
      const match = matches[0];
      if (match) {
        logger.info("perceptual match", {
          sourceKey: source.key,
          matchedContentId: match.contentId,
          similarity: Number(match.similarity.toFixed(3)),
          stored: {
            width: match.entry.width,
            height: match.entry.height,
            videoBitrateKbps: match.entry.videoBitrateKbps,
          },
          incoming: { width: probe.width, height: probe.height, bitrateKbps: probe.bitrateKbps },
          incomingHigherQuality: isHigherQuality(probe, match.entry),
          matchCount: matches.length,
          actedUpon: false,
          reason: "perceptual matches are advisory unless source ownership can be proven",
          dryRun: config.perceptualDryRun,
        });
      }

      // 9. Transcode.
      const outputDir = path.join(tempDir, "hls");
      logger.info("transcoding", { sourceKey: source.key });
      await transcodeToHls({
        input: localSource,
        outputDir,
        ladder: effectiveLadder,
        hasAudio: probe.hasAudio,
        timeoutMs: remainingBudgetMs(budgetEndsAt, "transcoding source"),
      });
      ensureBudgetRemaining(budgetEndsAt, "transcoding source");

      // 10. Upload HLS tree.
      logger.info("uploading HLS tree", { contentId });
      await uploadDirectory({
        client: destClient,
        bucket: pair.dest.bucket,
        keyPrefix: byIdPrefix(contentId),
        localDir: outputDir,
      });

      // 11. Fingerprint + index.
      await uploadFingerprint(
        destClient,
        pair.dest.bucket,
        contentId,
        serializeFingerprint(fingerprint),
      );
      const indexEntry: FingerprintIndexEntry = {
        contentId,
        intervalSeconds: fingerprint.intervalSeconds,
        hashCount: fingerprint.hashes.length,
        width: probe.width,
        height: probe.height,
        encodedAt: new Date().toISOString(),
      };
      if (probe.bitrateKbps !== undefined) indexEntry.videoBitrateKbps = probe.bitrateKbps;
      await upsertIndexEntry(destClient, pair.dest.bucket, indexEntry);

      // 12. Metadata + mapping.
      const metadata: OutputMetadata = {
        contentId,
        encoderVersion: VERSION,
        encodedAt: new Date().toISOString(),
        source: {
          width: probe.width,
          height: probe.height,
          durationSeconds: probe.durationSeconds,
        },
        ladder: effectiveLadder,
        perceptualMatches: metadataMatches(matches),
      };
      if (probe.bitrateKbps !== undefined) metadata.source.bitrateKbps = probe.bitrateKbps;
      await writeMetadata(destClient, pair.dest.bucket, metadata);
      await writeMappingWithRefs({
        client: destClient,
        bucket: pair.dest.bucket,
        mapping: buildMapping(source, pair, contentId),
        previous: existing,
        contentPreexisting: false,
        logger,
      });

      logger.info("transcode complete", { sourceKey: source.key, contentId });

      return "transcoded";
    } finally {
      await lease.release();
    }
  } finally {
    await rm(tempDir, { recursive: true, force: true });
  }
}

/**
 * Writes a mapping and keeps the reverse index in step. The new reference is
 * added before the mapping is written and a superseded one dropped after, so
 * the index only ever over-reports: a failure in between can leave a stale
 * entry (cleanup prunes it) but never lose a live one, which would let cleanup
 * GC content a mapping still points at.
 */
async function writeMappingWithRefs(args: {
  client: S3Client;
  bucket: string;
  mapping: SourceMapping;
  previous: SourceMapping | null;
  /**
   * Whether the content was already in the bucket before this write (a dedup
   * hit), which decides whether a missing index is seeded from a scan — see
   * {@link addRef}.
   */
  contentPreexisting: boolean;
  logger: Logger;
}): Promise<void> {
  const { client, bucket, mapping, previous, contentPreexisting, logger } = args;
  await addRef(client, bucket, mapping.contentId, mapping.sourceKey, contentPreexisting);
  await writeMapping(client, bucket, mapping);
  if (previous && previous.contentId && previous.contentId !== mapping.contentId) {
    // The source bytes changed: this key no longer references the old content.
    // Best-effort — the mapping is already written, so a failure here must not
    // fail the source; the stale entry is pruned by cleanup.
    try {
      await removeRef(client, bucket, previous.contentId, mapping.sourceKey);
    } catch (err) {
      logger.warn("failed to drop superseded reverse-index entry", {
        sourceKey: mapping.sourceKey,
        contentId: previous.contentId,
        error: err instanceof Error ? err.message : String(err),
      });
    }
  }
}

function remainingBudgetMs(budgetEndsAt: number, activity: string): number {
  const remaining = budgetEndsAt - Date.now();
  if (remaining <= 0) throw new Error(`Runtime budget exhausted before ${activity}`);
  return remaining;
}

function ensureBudgetRemaining(budgetEndsAt: number, activity: string): void {
  remainingBudgetMs(budgetEndsAt, activity);
}

function buildMapping(source: SourceObject, pair: BucketPair, contentId: string): SourceMapping {
  return {
    sourceKey: source.key,
    sourceBucket: pair.source.bucket,
    sourceEndpoint: pair.source.endpoint,
    sourceEtag: source.etag,
    sourceSize: source.size,
    sourceLastModified: source.lastModified.toISOString(),
    contentId,
    hlsRoot: masterPlaylistKey(contentId),
    encodedAt: new Date().toISOString(),
    encoderVersion: VERSION,
  };
}

function isHigherQuality(probe: ProbeResult, stored: FingerprintIndexEntry): boolean {
  const incomingPixels = probe.width * probe.height;
  const storedPixels = stored.width * stored.height;
  if (incomingPixels !== storedPixels) return incomingPixels > storedPixels;
  if (probe.bitrateKbps !== undefined && stored.videoBitrateKbps !== undefined) {
    return probe.bitrateKbps > stored.videoBitrateKbps;
  }
  return false;
}
