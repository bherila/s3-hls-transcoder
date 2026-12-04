import {
  DeleteObjectCommand,
  DeleteObjectsCommand,
  GetObjectCommand,
  HeadObjectCommand,
  ListObjectsV2Command,
  PutObjectCommand,
  S3Client,
  S3ServiceException,
  type DeleteObjectCommandInput,
  type DeleteObjectsCommandInput,
  type GetObjectCommandInput,
  type HeadObjectCommandInput,
  type ListObjectsV2CommandInput,
  type PutObjectCommandInput,
} from "@aws-sdk/client-s3";
import { sdkStreamMixin } from "@smithy/util-stream";
import { mockClient } from "aws-sdk-client-mock";
import { createHash } from "node:crypto";
import { Readable } from "node:stream";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import type { Config } from "./config.js";
import { formatContentId, masterPlaylistKey } from "./contentId.js";
import { exclusionMarkerKey, listExcludedSources } from "./exclusion.js";
import { fingerprintKey } from "./fingerprintIndex.js";
import { GLOBAL_LOCK_KEY } from "./lock.js";
import { mappingKey, type SourceMapping } from "./mapping.js";
import { runOnce } from "./orchestrator.js";
import { refsKey, type ContentRefs } from "./refs.js";

const s3Mock = mockClient(S3Client);

const silentLogger = {
  debug: () => {},
  info: () => {},
  warn: () => {},
  error: () => {},
};

const SOURCE_BUCKET = "source-a";
const SOURCE_ENDPOINT = "https://source-a.example.com";
const DEST_BUCKET = "dest";
const EXCLUDE_PREFIX = "excluded/";

/**
 * In-memory stand-in for every S3 call a `runOnce` pass makes. Objects are
 * keyed by "<bucket>/<key>"; reads, listings and deletes are recorded so tests
 * can assert that an excluded source is never downloaded.
 */
class FakeS3 {
  readonly objects = new Map<string, Buffer>();
  readonly gets: string[] = [];
  readonly lists: string[] = [];
  readonly deletes: string[] = [];
  failListPrefix: string | undefined;

  put(bucket: string, key: string, value: unknown): void {
    const body = typeof value === "string" ? value : JSON.stringify(value);
    this.objects.set(`${bucket}/${key}`, Buffer.from(body));
  }

  has(bucket: string, key: string): boolean {
    return this.objects.has(`${bucket}/${key}`);
  }

  json<T>(bucket: string, key: string): T {
    const body = this.objects.get(`${bucket}/${key}`);
    if (body === undefined) throw new Error(`missing object ${bucket}/${key}`);
    return JSON.parse(body.toString()) as T;
  }

  /** Puts a source object and returns the mapping an earlier pass wrote for it. */
  source(key: string, contentId: string): SourceMapping {
    this.put(SOURCE_BUCKET, key, `video bytes of ${key}`);
    const body = this.objects.get(`${SOURCE_BUCKET}/${key}`)!;
    return {
      sourceKey: key,
      sourceBucket: SOURCE_BUCKET,
      sourceEndpoint: SOURCE_ENDPOINT,
      sourceEtag: etag(body),
      sourceSize: body.length,
      sourceLastModified: new Date(0).toISOString(),
      contentId,
      hlsRoot: masterPlaylistKey(contentId),
      encodedAt: "2026-01-01T00:00:00Z",
      encoderVersion: "0.1.0",
    };
  }

  /** Puts a source object together with its cached mapping, reverse index and output. */
  encoded(key: string, contentId: string): void {
    this.put(DEST_BUCKET, mappingKey(key), this.source(key, contentId));
    this.put(DEST_BUCKET, masterPlaylistKey(contentId), "#EXTM3U");
    this.put(DEST_BUCKET, fingerprintKey(contentId), "fp");
  }

  install(): void {
    s3Mock.on(ListObjectsV2Command).callsFake((input: ListObjectsV2CommandInput) => {
      const prefix = input.Prefix ?? "";
      this.lists.push(`${input.Bucket}/${prefix}`);
      if (this.failListPrefix !== undefined && prefix === this.failListPrefix) {
        throw new S3ServiceException({
          name: "AccessDenied",
          $fault: "client",
          $metadata: { httpStatusCode: 403 },
          message: "Access Denied",
        });
      }
      const contents = [...this.objects.entries()]
        .filter(([k]) => k.startsWith(`${input.Bucket}/`))
        .map(([k, body]) => [k.slice(`${input.Bucket}/`.length), body] as const)
        .filter(([k]) => k.startsWith(prefix))
        .sort(([a], [b]) => (a < b ? -1 : 1))
        .map(([k, body]) => ({
          Key: k,
          ETag: `"${etag(body)}"`,
          Size: body.length,
          LastModified: new Date(0),
        }));
      return { Contents: contents };
    });
    s3Mock.on(GetObjectCommand).callsFake((input: GetObjectCommandInput) => {
      const id = `${input.Bucket}/${input.Key}`;
      this.gets.push(id);
      const body = this.objects.get(id);
      if (body === undefined) throw notFound();
      return { Body: sdkStreamMixin(Readable.from([body])) };
    });
    s3Mock.on(HeadObjectCommand).callsFake((input: HeadObjectCommandInput) => {
      const body = this.objects.get(`${input.Bucket}/${input.Key}`);
      if (body === undefined) throw notFound();
      return { ContentLength: body.length, ETag: `"${etag(body)}"` };
    });
    s3Mock.on(PutObjectCommand).callsFake((input: PutObjectCommandInput) => {
      const id = `${input.Bucket}/${input.Key}`;
      if (input.IfNoneMatch === "*" && this.objects.has(id)) {
        throw new S3ServiceException({
          name: "PreconditionFailed",
          $fault: "client",
          $metadata: { httpStatusCode: 412 },
          message: "Precondition Failed",
        });
      }
      this.objects.set(id, Buffer.from(String(input.Body)));
      return {};
    });
    s3Mock.on(DeleteObjectCommand).callsFake((input: DeleteObjectCommandInput) => {
      const id = `${input.Bucket}/${input.Key}`;
      this.objects.delete(id);
      this.deletes.push(id);
      return {};
    });
    s3Mock.on(DeleteObjectsCommand).callsFake((input: DeleteObjectsCommandInput) => {
      for (const obj of input.Delete?.Objects ?? []) {
        const id = `${input.Bucket}/${obj.Key}`;
        this.objects.delete(id);
        this.deletes.push(id);
      }
      return {};
    });
  }
}

function etag(body: Buffer): string {
  return createHash("md5").update(body).digest("hex");
}

function notFound(): S3ServiceException {
  return new S3ServiceException({
    name: "NoSuchKey",
    $fault: "client",
    $metadata: { httpStatusCode: 404 },
    message: "Not Found",
  });
}

/** `excludePrefix: null` leaves the feature off. */
function config(overrides: Partial<Config> = {}, excludePrefix: string | null = EXCLUDE_PREFIX) {
  const credentials = { accessKeyId: "ak", secretAccessKey: "sk", region: "auto" };
  const cfg: Config = {
    pairs: [
      {
        source: {
          bucket: SOURCE_BUCKET,
          endpoint: SOURCE_ENDPOINT,
          prefix: "videos/",
          ...(excludePrefix ? { excludePrefix } : {}),
          ...credentials,
        },
        dest: { bucket: DEST_BUCKET, endpoint: "https://dest.example.com", ...credentials },
      },
    ],
    ladder: [],
    maxRuntimeSeconds: 60,
    lockTtlMultiplier: 1.5,
    budgetMultiplier: 0.75,
    perceptualThreshold: 0.95,
    perceptualDryRun: false,
    cleanupDeletedSources: false,
    cleanupDryRun: false,
    maxConcurrency: 1,
    maxSourceSizeBytes: 1024 * 1024,
    maxVideoDurationSeconds: 60,
    logLevel: "error",
    platform: "local",
    ...overrides,
  };
  return cfg;
}

function run(cfg: Config) {
  return runOnce({ config: cfg, logger: silentLogger });
}

function markExcluded(key: string): void {
  fake.put(SOURCE_BUCKET, exclusionMarkerKey(EXCLUDE_PREFIX, key), {
    reason: "rejected",
    excludedAt: "2026-12-01T00:00:00Z",
  });
}

let fake: FakeS3;

beforeEach(() => {
  s3Mock.reset();
  fake = new FakeS3();
  fake.install();
});
afterEach(() => s3Mock.reset());

describe("listExcludedSources", () => {
  it("maps every marker under the prefix to its source key and ignores other objects", async () => {
    fake.put(SOURCE_BUCKET, "excluded/videos/a.mp4.json", {});
    fake.put(SOURCE_BUCKET, "excluded/videos/nested/b c.mov.json", {});
    fake.put(SOURCE_BUCKET, "excluded/videos/readme.txt", "x");
    fake.put(SOURCE_BUCKET, "excluded/.json", {});
    fake.put(SOURCE_BUCKET, "videos/a.mp4", "x");

    const excluded = await listExcludedSources(new S3Client({}), SOURCE_BUCKET, "excluded/");

    expect([...excluded].sort()).toEqual(["videos/a.mp4", "videos/nested/b c.mov"]);
    expect(exclusionMarkerKey("excluded/", "videos/a.mp4")).toBe("excluded/videos/a.mp4.json");
  });
});

describe("runOnce with exclusion markers", () => {
  it("is unchanged when no exclude prefix is configured", async () => {
    fake.encoded("videos/a.mp4", "sha256:a");
    fake.encoded("videos/b.mp4", "sha256:b");
    markExcluded("videos/b.mp4"); // just another object while the feature is off

    const summary = await run(config({}, null));

    expect(summary).toMatchObject({ cached: 2, failed: 0 });
    expect(summary).not.toHaveProperty("excluded");
    expect(fake.lists).toEqual([`${SOURCE_BUCKET}/videos/`]);
  });

  it("skips an excluded source without downloading, mapping or fingerprinting it", async () => {
    fake.encoded("videos/keep.mp4", "sha256:keep");
    fake.source("videos/rejected.mp4", "unused");
    markExcluded("videos/rejected.mp4");

    const summary = await run(config());

    expect(summary).toMatchObject({ cached: 1, excluded: 1, failed: 0, processed: 0, deduped: 0 });
    expect(fake.gets).not.toContain(`${SOURCE_BUCKET}/videos/rejected.mp4`);
    expect(fake.has(DEST_BUCKET, mappingKey("videos/rejected.mp4"))).toBe(false);
    expect(fake.has(SOURCE_BUCKET, exclusionMarkerKey(EXCLUDE_PREFIX, "videos/rejected.mp4"))).toBe(
      true,
    );
    expect(fake.has(DEST_BUCKET, GLOBAL_LOCK_KEY)).toBe(false);
  });

  it("never treats a marker inside the scan prefix as a source", async () => {
    const prefix = "videos/excluded/";
    fake.encoded("videos/a.mp4", "sha256:a");
    fake.source("videos/rejected.mp4", "unused");
    const marker = exclusionMarkerKey(prefix, "videos/rejected.mp4");
    fake.put(SOURCE_BUCKET, marker, { reason: "rejected" });

    const summary = await run(config({}, prefix));

    expect(summary).toMatchObject({ cached: 1, excluded: 1, failed: 0, processed: 0 });
    expect(fake.gets).not.toContain(`${SOURCE_BUCKET}/${marker}`);
    expect(fake.has(DEST_BUCKET, mappingKey(marker))).toBe(false);
  });

  it("fails closed when the markers cannot be listed: no processing and no cleanup", async () => {
    fake.source("videos/new.mp4", "unused");
    // An orphan this pair's cleanup would otherwise delete.
    fake.put(
      DEST_BUCKET,
      mappingKey("videos/deleted.mp4"),
      fake.source("videos/deleted.mp4", "sha256:gone"),
    );
    fake.objects.delete(`${SOURCE_BUCKET}/videos/deleted.mp4`); // deleted from the source bucket
    fake.put(DEST_BUCKET, masterPlaylistKey("sha256:gone"), "#EXTM3U");
    fake.failListPrefix = EXCLUDE_PREFIX;

    const summary = await run(config({ cleanupDeletedSources: true }));

    expect(summary).toMatchObject({ failed: 1, processed: 0, cached: 0, excluded: 0 });
    expect(fake.lists).toEqual([`${SOURCE_BUCKET}/${EXCLUDE_PREFIX}`]);
    expect(fake.gets).not.toContain(`${SOURCE_BUCKET}/videos/new.mp4`);
    expect(fake.has(DEST_BUCKET, mappingKey("videos/deleted.mp4"))).toBe(true);
    expect(fake.deletes).toEqual([`${DEST_BUCKET}/${GLOBAL_LOCK_KEY}`]);
  });

  it("keeps the mapping and output of an excluded source when cleanup is off", async () => {
    fake.encoded("videos/rejected.mp4", "sha256:alone");
    markExcluded("videos/rejected.mp4");

    const summary = await run(config());

    expect(summary).toMatchObject({ excluded: 1, cached: 0, failed: 0 });
    expect(fake.has(DEST_BUCKET, mappingKey("videos/rejected.mp4"))).toBe(true);
    expect(fake.has(DEST_BUCKET, masterPlaylistKey("sha256:alone"))).toBe(true);
  });

  it("cleans up an excluded source, GC-ing unshared output and keeping shared output", async () => {
    const shared = "sha256:shared";
    const alone = "sha256:alone";
    fake.encoded("videos/live.mp4", shared);
    fake.encoded("videos/rejected-a.mp4", shared);
    fake.encoded("videos/rejected-b.mp4", alone);
    const refs = (contentId: string, sourceKeys: string[]): ContentRefs => ({
      version: 1,
      contentId,
      sourceKeys,
      updatedAt: "2026-01-01T00:00:00Z",
    });
    fake.put(
      DEST_BUCKET,
      refsKey(shared),
      refs(shared, ["videos/live.mp4", "videos/rejected-a.mp4"]),
    );
    fake.put(DEST_BUCKET, refsKey(alone), refs(alone, ["videos/rejected-b.mp4"]));
    markExcluded("videos/rejected-a.mp4");
    markExcluded("videos/rejected-b.mp4");

    const summary = await run(config({ cleanupDeletedSources: true }));

    expect(summary).toMatchObject({ cached: 1, excluded: 2, failed: 0 });
    for (const key of [
      mappingKey("videos/rejected-a.mp4"),
      mappingKey("videos/rejected-b.mp4"),
      masterPlaylistKey(alone),
      fingerprintKey(alone),
      refsKey(alone),
    ]) {
      expect(fake.has(DEST_BUCKET, key), key).toBe(false);
    }
    for (const key of [
      mappingKey("videos/live.mp4"),
      masterPlaylistKey(shared),
      fingerprintKey(shared),
    ]) {
      expect(fake.has(DEST_BUCKET, key), key).toBe(true);
    }
    expect(fake.json<ContentRefs>(DEST_BUCKET, refsKey(shared)).sourceKeys).toEqual([
      "videos/live.mp4",
    ]);
    // The source bucket is never written to: sources and markers stay.
    expect(fake.has(SOURCE_BUCKET, "videos/rejected-a.mp4")).toBe(true);
    expect(
      fake.has(SOURCE_BUCKET, exclusionMarkerKey(EXCLUDE_PREFIX, "videos/rejected-b.mp4")),
    ).toBe(true);
  });

  it("deletes nothing in cleanup dry-run mode", async () => {
    fake.encoded("videos/rejected.mp4", "sha256:alone");
    markExcluded("videos/rejected.mp4");

    const summary = await run(config({ cleanupDeletedSources: true, cleanupDryRun: true }));

    expect(summary).toMatchObject({ excluded: 1, failed: 0 });
    expect(fake.deletes).toEqual([`${DEST_BUCKET}/${GLOBAL_LOCK_KEY}`]);
    expect(fake.has(DEST_BUCKET, mappingKey("videos/rejected.mp4"))).toBe(true);
    expect(fake.has(DEST_BUCKET, masterPlaylistKey("sha256:alone"))).toBe(true);
  });

  it("processes the source again once the marker is removed", async () => {
    fake.source("videos/rejected.mp4", "unused");
    // Identical bytes were already encoded, so processing dedups without ffmpeg.
    const body = fake.objects.get(`${SOURCE_BUCKET}/videos/rejected.mp4`)!;
    const contentId = formatContentId("sha256", createHash("sha256").update(body).digest("hex"));
    fake.put(DEST_BUCKET, masterPlaylistKey(contentId), "#EXTM3U");
    markExcluded("videos/rejected.mp4");

    expect(await run(config())).toMatchObject({ excluded: 1, deduped: 0 });
    expect(fake.has(DEST_BUCKET, mappingKey("videos/rejected.mp4"))).toBe(false);

    fake.objects.delete(
      `${SOURCE_BUCKET}/${exclusionMarkerKey(EXCLUDE_PREFIX, "videos/rejected.mp4")}`,
    );
    expect(await run(config())).toMatchObject({ excluded: 0, deduped: 1, failed: 0 });
    expect(fake.json<SourceMapping>(DEST_BUCKET, mappingKey("videos/rejected.mp4")).contentId).toBe(
      contentId,
    );
  });
});
