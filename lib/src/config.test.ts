import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { bucketsOverlap, loadConfig, type BucketConfig } from "./config.js";

const ORIGINAL_ENV = process.env;

beforeEach(() => {
  process.env = { ...ORIGINAL_ENV };
});

afterEach(() => {
  process.env = ORIGINAL_ENV;
});

const base: BucketConfig = {
  bucket: "videos",
  endpoint: "https://r2.example.com",
  accessKeyId: "ak",
  secretAccessKey: "sk",
  region: "auto",
};

describe("bucketsOverlap", () => {
  it("different endpoint → not overlap", () => {
    expect(bucketsOverlap(base, { ...base, endpoint: "https://other.example" })).toBe(false);
  });

  it("different bucket name → not overlap", () => {
    expect(bucketsOverlap(base, { ...base, bucket: "other" })).toBe(false);
  });

  it("same bucket, no prefixes → overlap", () => {
    expect(bucketsOverlap(base, base)).toBe(true);
  });

  it("one prefix subsumes the other → overlap (both directions)", () => {
    const a: BucketConfig = { ...base, prefix: "uploads/" };
    const b: BucketConfig = { ...base, prefix: "uploads/transcoded/" };
    expect(bucketsOverlap(a, b)).toBe(true);
    expect(bucketsOverlap(b, a)).toBe(true);
  });

  it("disjoint prefixes still share bucket-global output", () => {
    const a: BucketConfig = { ...base, prefix: "uploads/" };
    const b: BucketConfig = { ...base, prefix: "transcoded/" };
    expect(bucketsOverlap(a, b)).toBe(true);
  });

  it("empty prefix subsumes any other prefix → overlap", () => {
    const a: BucketConfig = { ...base }; // no prefix
    const b: BucketConfig = { ...base, prefix: "anything/" };
    expect(bucketsOverlap(a, b)).toBe(true);
  });

  it("normalizes endpoint case", () => {
    const a: BucketConfig = { ...base, endpoint: "https://R2.Example.Com" };
    const b: BucketConfig = { ...base, endpoint: "https://r2.example.com" };
    expect(bucketsOverlap(a, b)).toBe(true);
  });

  it("normalizes endpoint with trailing path", () => {
    const a: BucketConfig = { ...base, endpoint: "https://r2.example.com/" };
    const b: BucketConfig = { ...base, endpoint: "https://r2.example.com" };
    expect(bucketsOverlap(a, b)).toBe(true);
  });
});

describe("loadConfig destination validation", () => {
  it.each([false, true])(
    "rejects same-bucket source/output even with disjoint prefixes (cross-pair=%s)",
    (crossPair) => {
      const source = { bucket: "shared", endpoint: "https://r2.example.com", prefix: "by-id/" };
      const dest = { bucket: "shared", endpoint: "https://R2.Example.com/", prefix: "encoded/" };
      const credentials = { accessKeyId: "ak", secretAccessKey: "sk" };
      process.env.BUCKETS_CONFIG_FILE = "";
      process.env.BUCKETS_CONFIG = JSON.stringify(
        crossPair
          ? [
              { source, dest: { ...dest, bucket: "output-a" }, ...credentials },
              { source: { ...source, bucket: "source-b" }, dest, ...credentials },
            ]
          : [{ source, dest, ...credentials }],
      );

      expect(() => loadConfig("local")).toThrow(/Source and destination must be disjoint/);
    },
  );

  it("rejects multiple pairs that share the same destination bucket namespace", () => {
    process.env.BUCKETS_CONFIG = JSON.stringify([
      {
        source: { bucket: "src-a", endpoint: "https://r2.example.com" },
        dest: { bucket: "shared-dest", endpoint: "https://R2.Example.com/path" },
        accessKeyId: "ak",
        secretAccessKey: "sk",
      },
      {
        source: { bucket: "src-b", endpoint: "https://r2.example.com" },
        dest: { bucket: "shared-dest", endpoint: "https://r2.example.com" },
        accessKeyId: "ak",
        secretAccessKey: "sk",
      },
    ]);

    expect(() => loadConfig("local")).toThrow(/Destination buckets must be unique/);
  });

  it("allows multiple pairs with different destination buckets", () => {
    process.env.BUCKETS_CONFIG = JSON.stringify([
      {
        source: { bucket: "src-a", endpoint: "https://r2.example.com" },
        dest: { bucket: "dest-a", endpoint: "https://r2.example.com" },
        accessKeyId: "ak",
        secretAccessKey: "sk",
      },
      {
        source: { bucket: "src-b", endpoint: "https://r2.example.com" },
        dest: { bucket: "dest-b", endpoint: "https://r2.example.com" },
        accessKeyId: "ak",
        secretAccessKey: "sk",
      },
    ]);

    expect(loadConfig("local").pairs).toHaveLength(2);
  });
});

describe("loadConfig exclude prefix", () => {
  function singlePair(sourcePrefix: string, excludePrefix: string): void {
    delete process.env.BUCKETS_CONFIG_FILE;
    delete process.env.BUCKETS_CONFIG;
    Object.assign(process.env, {
      SOURCE_BUCKET: "src",
      SOURCE_ENDPOINT: "https://r2.example.com",
      SOURCE_ACCESS_KEY_ID: "ak",
      SOURCE_SECRET_ACCESS_KEY: "sk",
      DEST_BUCKET: "dst",
      DEST_ENDPOINT: "https://r2.example.com",
      DEST_ACCESS_KEY_ID: "ak",
      DEST_SECRET_ACCESS_KEY: "sk",
      SOURCE_PREFIX: sourcePrefix,
      SOURCE_EXCLUDE_PREFIX: excludePrefix,
    });
  }

  function multiPair(source: Record<string, string>, dest: Record<string, string> = {}): void {
    delete process.env.BUCKETS_CONFIG_FILE;
    process.env.BUCKETS_CONFIG = JSON.stringify([
      {
        source: { bucket: "src", endpoint: "https://r2.example.com", ...source },
        dest: { bucket: "dst", endpoint: "https://r2.example.com", ...dest },
        accessKeyId: "ak",
        secretAccessKey: "sk",
      },
    ]);
  }

  it("is off when unset", () => {
    singlePair("", "");
    const config = loadConfig("local");
    expect(config.pairs[0]!.source.excludePrefix).toBeUndefined();
    expect(config.warnings).toBeUndefined();
  });

  it.each(["excluded", "/excluded", "excluded/", "/excluded//"])(
    "normalizes SOURCE_EXCLUDE_PREFIX=%s",
    (raw) => {
      singlePair("videos/", raw);
      const config = loadConfig("local");
      expect(config.pairs[0]!.source.excludePrefix).toBe("excluded/");
      expect(config.warnings).toBeUndefined();
    },
  );

  it.each(["", "videos/"])("warns when it lies inside the scan prefix '%s'", (sourcePrefix) => {
    singlePair(sourcePrefix, "videos/excluded");
    expect(loadConfig("local").warnings).toEqual([
      expect.stringContaining("inside the scanned source prefix"),
    ]);
  });

  it.each(["videos/", "videos", "/videos/"])("rejects %s, equal to the source prefix", (raw) => {
    singlePair("videos/", raw);
    expect(() => loadConfig("local")).toThrow(/equals the source prefix/);
  });

  it("rejects a value made only of slashes", () => {
    singlePair("", "/");
    expect(() => loadConfig("local")).toThrow(/SOURCE_EXCLUDE_PREFIX must name a prefix/);
  });

  it("reads source.excludePrefix from multi-pair config", () => {
    multiPair({ prefix: "videos/", excludePrefix: "/excluded" });
    const config = loadConfig("local");
    expect(config.pairs[0]!.source.excludePrefix).toBe("excluded/");
    expect(config.pairs[0]!.dest.excludePrefix).toBeUndefined();

    multiPair({ prefix: "videos/", excludePrefix: "videos" });
    expect(() => loadConfig("local")).toThrow(/equals the source prefix/);
  });

  it("rejects dest.excludePrefix", () => {
    multiPair({}, { excludePrefix: "excluded/" });
    expect(() => loadConfig("local")).toThrow(/dest\.excludePrefix is not supported/);
  });
});
