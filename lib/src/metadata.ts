import { GetObjectCommand, PutObjectCommand, type S3Client } from "@aws-sdk/client-s3";
import type { LadderRung } from "./config.js";
import { metadataKey } from "./contentId.js";
import { isNotFound } from "./s3.js";

/**
 * One advisory perceptual match recorded at encode time: another content in the
 * same destination whose video signature was at least PERCEPTUAL_THRESHOLD
 * similar. It proves nothing about ownership.
 */
export interface MetadataPerceptualMatch {
  contentId: string;
  similarity: number;
}

export interface OutputMetadata {
  contentId: string;
  encoderVersion: string;
  encodedAt: string;
  source: {
    width: number;
    height: number;
    durationSeconds: number;
    bitrateKbps?: number;
  };
  ladder: LadderRung[];
  /**
   * Earlier-encoded content that looked the same, highest similarity first.
   * Absent: an encoder that predates the field. []: checked, none found.
   * Advisory only; consumers must filter to content they may relate.
   */
  perceptualMatches?: MetadataPerceptualMatch[];
}

export async function readMetadata(
  client: S3Client,
  bucket: string,
  contentId: string,
): Promise<OutputMetadata | null> {
  try {
    const res = await client.send(
      new GetObjectCommand({ Bucket: bucket, Key: metadataKey(contentId) }),
    );
    if (!res.Body) return null;
    return JSON.parse(await res.Body.transformToString()) as OutputMetadata;
  } catch (err) {
    if (isNotFound(err)) return null;
    throw err;
  }
}

export async function writeMetadata(
  client: S3Client,
  bucket: string,
  metadata: OutputMetadata,
): Promise<void> {
  await client.send(
    new PutObjectCommand({
      Bucket: bucket,
      Key: metadataKey(metadata.contentId),
      Body: JSON.stringify(metadata, null, 2),
      ContentType: "application/json",
    }),
  );
}
