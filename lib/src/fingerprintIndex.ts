import {
  DeleteObjectCommand,
  GetObjectCommand,
  PutObjectCommand,
  type S3Client,
} from "@aws-sdk/client-s3";
import {
  deserializeFingerprint,
  fingerprintSimilarity,
  type VideoFingerprint,
} from "./fingerprint.js";
import type { MetadataPerceptualMatch } from "./metadata.js";
import { isNotFound } from "./s3.js";

const INDEX_KEY = "fingerprints/index.json";

export interface FingerprintIndexEntry {
  contentId: string;
  intervalSeconds: number;
  hashCount: number;
  width: number;
  height: number;
  videoBitrateKbps?: number;
  encodedAt: string;
}

export interface FingerprintIndex {
  version: 1;
  entries: FingerprintIndexEntry[];
}

export function fingerprintKey(contentId: string): string {
  return `fingerprints/${contentId}.bin`;
}

export async function readIndex(client: S3Client, bucket: string): Promise<FingerprintIndex> {
  try {
    const res = await client.send(new GetObjectCommand({ Bucket: bucket, Key: INDEX_KEY }));
    if (!res.Body) return emptyIndex();
    const parsed = JSON.parse(await res.Body.transformToString()) as FingerprintIndex;
    if (parsed.version !== 1) {
      throw new Error(`Unsupported fingerprint index version: ${parsed.version}`);
    }
    return parsed;
  } catch (err) {
    if (isNotFound(err)) return emptyIndex();
    throw err;
  }
}

function emptyIndex(): FingerprintIndex {
  return { version: 1, entries: [] };
}

export async function writeIndex(
  client: S3Client,
  bucket: string,
  index: FingerprintIndex,
): Promise<void> {
  await client.send(
    new PutObjectCommand({
      Bucket: bucket,
      Key: INDEX_KEY,
      Body: JSON.stringify(index, null, 2),
      ContentType: "application/json",
    }),
  );
}

/** Inserts or replaces an index entry by contentId, then writes back. */
export async function upsertIndexEntry(
  client: S3Client,
  bucket: string,
  entry: FingerprintIndexEntry,
): Promise<void> {
  const index = await readIndex(client, bucket);
  const filtered = index.entries.filter((e) => e.contentId !== entry.contentId);
  filtered.push(entry);
  await writeIndex(client, bucket, { version: 1, entries: filtered });
}

/** Removes an index entry by contentId. No-op if not present. */
export async function removeIndexEntry(
  client: S3Client,
  bucket: string,
  contentId: string,
): Promise<void> {
  const index = await readIndex(client, bucket);
  const filtered = index.entries.filter((e) => e.contentId !== contentId);
  if (filtered.length === index.entries.length) return;
  await writeIndex(client, bucket, { version: 1, entries: filtered });
}

export async function deleteFingerprint(
  client: S3Client,
  bucket: string,
  contentId: string,
): Promise<void> {
  try {
    await client.send(new DeleteObjectCommand({ Bucket: bucket, Key: fingerprintKey(contentId) }));
  } catch (err) {
    if (isNotFound(err)) return;
    throw err;
  }
}

export async function uploadFingerprint(
  client: S3Client,
  bucket: string,
  contentId: string,
  blob: Buffer,
): Promise<void> {
  await client.send(
    new PutObjectCommand({
      Bucket: bucket,
      Key: fingerprintKey(contentId),
      Body: blob,
      ContentType: "application/octet-stream",
    }),
  );
}

export async function readFingerprint(
  client: S3Client,
  bucket: string,
  contentId: string,
): Promise<VideoFingerprint | null> {
  try {
    const res = await client.send(
      new GetObjectCommand({ Bucket: bucket, Key: fingerprintKey(contentId) }),
    );
    if (!res.Body) return null;
    const arr = await res.Body.transformToByteArray();
    return deserializeFingerprint(Buffer.from(arr));
  } catch (err) {
    if (isNotFound(err)) return null;
    throw err;
  }
}

export interface PerceptualMatch {
  contentId: string;
  similarity: number;
  entry: FingerprintIndexEntry;
}

/** Caps how many matches an encode records in its metadata.json. */
export const MAX_RECORDED_PERCEPTUAL_MATCHES = 20;

/**
 * Linear scan of the fingerprint index. Pre-filters by frame-count ratio
 * (cheap) before downloading + comparing each blob (expensive). Returns every
 * match at or above threshold, highest similarity first (ties by content ID),
 * capped at MAX_RECORDED_PERCEPTUAL_MATCHES. The content being encoded (`self`)
 * is skipped, so a re-encode never matches its own earlier fingerprint.
 *
 * O(N) for now; sufficient for hundreds of videos. For larger libraries,
 * a vector index (e.g., LSH) would be the natural extension.
 */
export async function findPerceptualMatches(
  client: S3Client,
  bucket: string,
  self: string,
  incoming: VideoFingerprint,
  threshold: number,
): Promise<PerceptualMatch[]> {
  const index = await readIndex(client, bucket);
  const matches: PerceptualMatch[] = [];

  for (const entry of index.entries) {
    if (entry.contentId === self) continue;
    const ratio =
      Math.min(entry.hashCount, incoming.hashes.length) /
      Math.max(entry.hashCount, incoming.hashes.length);
    if (ratio < 0.7) continue;

    const stored = await readFingerprint(client, bucket, entry.contentId);
    if (!stored) continue;

    const similarity = fingerprintSimilarity(incoming, stored);
    if (similarity >= threshold) {
      matches.push({ contentId: entry.contentId, similarity, entry });
    }
  }

  matches.sort((a, b) =>
    a.similarity !== b.similarity
      ? b.similarity - a.similarity
      : a.contentId < b.contentId
        ? -1
        : a.contentId > b.contentId
          ? 1
          : 0,
  );
  return matches.slice(0, MAX_RECORDED_PERCEPTUAL_MATCHES);
}

/** The metadata.json form of matches: [] when an encode checked and found none. */
export function metadataMatches(matches: PerceptualMatch[]): MetadataPerceptualMatch[] {
  return matches.map((m) => ({
    contentId: m.contentId,
    similarity: Math.round(m.similarity * 1000) / 1000,
  }));
}
