# s3-hls-transcoder

Self-hosted video transcoder. Watches an S3-compatible source bucket and produces HLS streaming output in a destination bucket. Designed to run on **AWS Lambda**, **Cloudflare Containers**, or any **local / VPS / AWS Lightsail** host on a cron schedule. No per-minute pricing.

## Structure

- [`lib/`](./lib) — shared transcoding logic (the real work)
- [`aws/`](./aws) — AWS Lambda entrypoint
- [`cloudflare/`](./cloudflare) — Cloudflare Containers entrypoint
- [`local/`](./local) — local / VPS / AWS Lightsail cron entrypoint

### Workers

The Go core (`core/`) backs two entrypoints under `cmd/`, sharing the same
configuration, dest-bucket locking, source scanning, per-source mapping cache,
error tombstones, runtime budget, and trigger modes (cron one-shot / poll /
wake on Redis or an HTTP endpoint — see `core.Serve` and
[PLAN.md](./PLAN.md#trigger-modes)):

- **`cmd/transcoder`** — video → HLS (shells out to ffmpeg). Writes
  `mappings/<key>.json` → content-addressed `by-id/<id>/`.
- **`cmd/framegrabber`** — exact frame on request: the app writes
  `frame-requests/<contentId>/<ms>.json` to its source bucket and the worker
  writes `by-id/<contentId>/frames/<ms>.jpg` (plus a thumbnail) from the
  published HLS output. Its own lock, so requests never wait behind a
  transcode. Built into the transcoder's Docker image. See
  [docs/INTEGRATION.md §7](./docs/INTEGRATION.md#7-scene-analysis-and-frame-extraction).
- **`cmd/imagehasher`** — image → PDQ perceptual hash (shells out to the C++
  `pdq-photo-hasher` tool, exactly as the transcoder shells out to ffmpeg).
  Point `SOURCE_*` at an image bucket and `DEST_*` at a results bucket; it
  writes `image-mappings/<key>.json` whose `pdqHash` field a consuming app reads
  for near-duplicate detection. The worker computes hashes only — all duplicate
  decisioning stays in the consuming app. Requires the `pdq-photo-hasher` binary
  on `PATH` (or `PDQ_HASHER_PATH`); see [`Dockerfile.imagehasher`](./Dockerfile.imagehasher).
  With `IMAGE_BORDER_DETECTION=true` it also records each image's flat-colour
  border (`border`), decoded with ImageMagick (in the image); see
  [docs/INTEGRATION.md §6](./docs/INTEGRATION.md#6-images-cmdimagehasher).

For a single resource-limited Go worker serving independent bucket pairs, see
[Multi-tenant operation](./docs/MULTI_TENANT.md).

Each package has its own README with platform-specific setup. Configuration is via environment variables; see [`local/.env.sample`](./local/.env.sample) for the canonical list.

## Prerequisites

- **Node.js 22+**
- **pnpm 12.11.2** (`npm install -g pnpm@12.11.2`, or via Corepack)
- **ffmpeg** on `PATH` (only needed for the `local` entrypoint; the `aws` and `cloudflare` Dockerfiles vendor it)
- An **S3-compatible source bucket** (R2, S3, MinIO, …) with at least one video, and a **separate** destination bucket. Startup rejects source/destination sharing the same endpoint + bucket name, even with disjoint configured prefixes, because output paths are bucket-global.

## First-time setup

```sh
git clone <repo> s3-hls-transcoder
cd s3-hls-transcoder
pnpm install
pnpm build
pnpm test          # 53 unit tests
```

## Quickstart — first transcode (local)

The fastest path from zero to a playable HLS manifest:

```sh
cp local/.env.sample local/.env
# edit local/.env: fill SOURCE_* and DEST_* (bucket, endpoint, keys)
pnpm --filter @s3-hls-transcoder/local dev
```

This runs one transcoding pass against the buckets in `.env` and exits. After it finishes, find your output at:

```
<DEST_BUCKET>/mappings/<your-source-path>.json     ← contains hlsRoot
<DEST_BUCKET>/by-id/sha256:<hash>/master.m3u8      ← play this
```

Test with hls.js, Safari (native HLS), or `ffplay` against a presigned/public URL of the master playlist.

For ongoing operation, see the per-platform deploy guides below.

## Quick reference

| Want to                                         | Go to                                          |
| ----------------------------------------------- | ---------------------------------------------- |
| Integrate an app that uploads videos            | [docs/INTEGRATION.md](./docs/INTEGRATION.md)   |
| Understand the architecture                     | [PLAN.md](./PLAN.md)                           |
| Read the behavioral specification               | [SPEC.md](./SPEC.md)                           |
| See deferred features                           | [FUTURE.md](./FUTURE.md)                       |
| Run the transcoder on Lambda                    | [aws/README.md](./aws/README.md)               |
| Run the transcoder on Cloudflare                | [cloudflare/README.md](./cloudflare/README.md) |
| Run the transcoder locally / on VPS / Lightsail | [local/README.md](./local/README.md)           |
| Develop or test the shared lib                  | [lib/README.md](./lib/README.md)               |
