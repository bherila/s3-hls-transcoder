import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import { sdkStreamMixin } from "@smithy/util-stream";
import { mockClient } from "aws-sdk-client-mock";
import { Readable } from "node:stream";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { serializeFingerprint } from "./fingerprint.js";
import {
  findPerceptualMatches,
  fingerprintKey,
  MAX_RECORDED_PERCEPTUAL_MATCHES,
  metadataMatches,
  type FingerprintIndexEntry,
} from "./fingerprintIndex.js";

const s3Mock = mockClient(S3Client);

function body(bytes: Buffer) {
  return sdkStreamMixin(Readable.from([bytes]));
}

/** Serve an index and one fingerprint blob per content ID. */
function seed(fingerprints: Record<string, bigint[]>): void {
  const entries: FingerprintIndexEntry[] = Object.entries(fingerprints).map(
    ([contentId, hashes]) => ({
      contentId,
      intervalSeconds: 2,
      hashCount: hashes.length,
      width: 1280,
      height: 720,
      encodedAt: "2026-01-01T00:00:00Z",
    }),
  );
  s3Mock.on(GetObjectCommand, { Key: "fingerprints/index.json" }).resolves({
    Body: body(Buffer.from(JSON.stringify({ version: 1, entries }))),
  } as never);
  for (const [contentId, hashes] of Object.entries(fingerprints)) {
    s3Mock.on(GetObjectCommand, { Key: fingerprintKey(contentId) }).resolves({
      Body: body(serializeFingerprint({ hashes, intervalSeconds: 2 })),
    } as never);
  }
}

describe("findPerceptualMatches", () => {
  beforeEach(() => s3Mock.reset());
  afterEach(() => s3Mock.reset());

  const same = [0n, 0n, 0n, 0n];
  const close = [0n, 0n, 0n, 0xffn]; // 8 of 256 bits differ
  const far = [
    ~0n & 0xffffffffffffffffn,
    ~0n & 0xffffffffffffffffn,
    ~0n & 0xffffffffffffffffn,
    ~0n & 0xffffffffffffffffn,
  ];

  it("returns every match best first, ties by content ID, skipping self", async () => {
    seed({
      "sha256:self": same,
      "sha256:close": close,
      "sha256:same-b": same,
      "sha256:same-a": same,
      "sha256:far": far,
      "sha256:too-short": [0n],
    });

    const matches = await findPerceptualMatches(
      new S3Client({}),
      "dest",
      "sha256:self",
      { hashes: same, intervalSeconds: 2 },
      0.9,
    );

    expect(metadataMatches(matches)).toEqual([
      { contentId: "sha256:same-a", similarity: 1 },
      { contentId: "sha256:same-b", similarity: 1 },
      { contentId: "sha256:close", similarity: 0.969 },
    ]);
  });

  it("caps the list", async () => {
    const copies: Record<string, bigint[]> = {};
    for (let i = 0; i < MAX_RECORDED_PERCEPTUAL_MATCHES + 5; i++) {
      copies[`sha256:copy-${String(i).padStart(2, "0")}`] = [1n, 2n, 3n];
    }
    seed(copies);

    const matches = await findPerceptualMatches(
      new S3Client({}),
      "dest",
      "sha256:new",
      { hashes: [1n, 2n, 3n], intervalSeconds: 2 },
      0.9,
    );

    expect(matches).toHaveLength(MAX_RECORDED_PERCEPTUAL_MATCHES);
  });

  it("records checked-none as an empty list", () => {
    expect(metadataMatches([])).toEqual([]);
  });
});
