# s3-hls-transcoder

Self-hosted video transcoder. Watches an S3-compatible source bucket and produces HLS streaming output in a destination bucket. Written in Go; runs as a container (or a plain binary) on any host, as a cron one-shot, a poll loop, or woken by Redis or HTTP. No per-minute pricing.

## Structure

- [`core/`](./core) — shared logic: configuration, locking, scanning, mappings, ffmpeg and image pipelines
- [`cmd/`](./cmd) — the three worker entrypoints

## Workers

The Go core (`core/`) backs three entrypoints under `cmd/`, sharing the same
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
  It also records each image's flat-colour border (`border`), decoded with
  ImageMagick (in the image), with a second PDQ hash of the picture inside it
  (`border.pdqHash`); `IMAGE_BORDER_DETECTION=false` turns that off. See
  [docs/INTEGRATION.md §6](./docs/INTEGRATION.md#6-images-cmdimagehasher).

For a single resource-limited Go worker serving independent bucket pairs, see
[Multi-tenant operation](./docs/MULTI_TENANT.md).

Configuration is via environment variables; see [`.env.sample`](./.env.sample) for the canonical list.

Videos longer than six hours are refused unless `MAX_SOURCE_DURATION_SECONDS` is raised
(`0` removes the limit); see [SPEC.md §4.3](./SPEC.md#43-source-limits).

## Prerequisites

- **Go 1.27+**
- **ffmpeg** on `PATH` for the transcoder and frame grabber (the Docker images include it)
- Temporary disk for the largest original and its output
- An **S3-compatible source bucket** (R2, S3, MinIO, …) with at least one video, and a **separate** destination bucket. Startup rejects source/destination sharing the same endpoint + bucket name, even with disjoint configured prefixes, because output paths are bucket-global.

## Build and test

```sh
go build ./...
go test ./... -race
```

Some tests transcode real files and need `ffmpeg` (and `imagemagick` for the image-border tests); set `REQUIRE_FFMPEG=1` / `REQUIRE_IMAGEMAGICK=1` to fail instead of skip when they are missing. See [TESTING.md](./TESTING.md).

## Quickstart — first transcode

```sh
cp .env.sample .env
# edit .env: fill SOURCE_* and DEST_* (bucket, endpoint, keys)
set -a; . ./.env; set +a
go run ./cmd/transcoder
```

With no wake source and no poll interval this runs one pass and exits. After it finishes, find your output at:

```
<DEST_BUCKET>/mappings/<your-source-path>.json     ← contains hlsRoot
<DEST_BUCKET>/by-id/sha256:<hash>/master.m3u8      ← play this
```

Test with hls.js, Safari (native HLS), or `ffplay` against a presigned/public URL of the master playlist.

For ongoing operation, run the published Docker image ([`Dockerfile`](./Dockerfile), [`Dockerfile.imagehasher`](./Dockerfile.imagehasher)) under your own supervisor (systemd, Docker restart policy, cron).

## Setting it up with an agent

[AGENTS.md](./AGENTS.md) points a coding agent to the [configure-transcoder skill](./.claude/skills/configure-transcoder/SKILL.md): the choices to make, the order, and how to check the result without printing keys.

## Quick reference

| Want to                                         | Go to                                          |
| ----------------------------------------------- | ---------------------------------------------- |
| Integrate an app that uploads videos            | [docs/INTEGRATION.md](./docs/INTEGRATION.md)   |
| Understand the architecture                     | [PLAN.md](./PLAN.md)                           |
| Read the behavioral specification               | [SPEC.md](./SPEC.md)                           |
| See deferred features                           | [FUTURE.md](./FUTURE.md)                       |
| Run one worker for several independent apps     | [docs/MULTI_TENANT.md](./docs/MULTI_TENANT.md) |
| Test and CI                                     | [TESTING.md](./TESTING.md)                     |
