# s3-hls-transcoder

Self-hosted video transcoder. Watches an S3-compatible source bucket and produces HLS streaming output in a destination bucket. Written in Go; runs as a container (or a plain binary) on any host, as a cron one-shot, a poll loop, or woken by Redis or HTTP. No per-minute pricing.

## Structure

- [`core/`](./core) — shared logic: configuration, locking, scanning, mappings, ffmpeg and image pipelines
- [`cmd/`](./cmd) — the worker entrypoints
- [`deploy/`](./deploy) — runbook and infrastructure for encoding in a cloud
- [`laravel/`](./laravel) — `bherila/hls-transcoder-laravel`, for Laravel applications that show what the transcoder is doing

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

## System requirements

Any Linux host works, including shared hosting that only offers cron. Nothing has to listen on a port, and no database or root access is needed.

| | The host encodes | [A cloud encodes](./docs/CLOUD_ENCODING.md) |
| --- | --- | --- |
| **Program** | The Docker image, or the static `transcoder` binary | The same |
| **ffmpeg and ffprobe** | Required, with `libx264` and the `signature` and `zscale` filters. The image includes them; `FFMPEG_PATH` and `FFPROBE_PATH` point to others | Only as a fallback. Not needed with `CLOUD_ENCODE_FALLBACK=none` |
| **CPU** | Any. More cores finish sooner | Little: it only lists, starts jobs and publishes |
| **Memory** | About 1 GB for one 1080p or 4K encode on four cores; plan for 2 GB | Little |
| **Free disk** (`TMPDIR`) | The largest source plus its output. Three times the source is a safe guess | None |
| **Processes** | Must be allowed to run as long as the longest encode | Up to the run's budget (`MAX_RUNTIME_SECONDS`), which you choose |
| **Network** | Outbound HTTPS to the buckets | The same, plus the provider |
| **Buckets** | Two, S3-compatible, with conditional writes (`If-None-Match`, `If-Match`): R2, S3 and MinIO have them | The same |

Two ways to run it:

| | Always running (recommended) | Cron only |
| --- | --- | --- |
| **How** | `POLL_FALLBACK_SECONDS=900` under systemd, Docker or a similar supervisor, plus `WAKE_HTTP_ADDR` or `REDIS_URL` | No wake or poll setting. Each run does one pass and exits |
| **A new video is found** | Within seconds of a [wake](./PLAN.md#trigger-modes), or at the next poll | At the next cron run |
| **A finished cloud encode is published** | Within seconds with `HOST_WAKE_URL`, or at the next poll | Within 15 seconds: the run waits for the encodes it started, up to 75% of `MAX_RUNTIME_SECONDS` |
| **Runs that overlap** | Safe | Safe. A lock lets one run work and the others exit |

For cron, start with every 5 to 15 minutes. Each run reads one small object per video, so a short interval on a large library costs requests:

```cron
*/5 * * * * cd /home/ACCOUNT/transcoder && set -a && . ./.env && ./transcoder >> transcoder.log 2>&1
```

Build the binary for a host without Docker or Go on any other machine:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o transcoder ./cmd/transcoder
```

On shared hosting, check that the provider allows long, CPU-heavy processes. If it stops them, let a cloud do the encoding and set `CLOUD_ENCODE_FALLBACK=none`.

Videos longer than six hours are refused unless `MAX_SOURCE_DURATION_SECONDS` is raised
(`0` removes the limit); see [SPEC.md §4.3](./SPEC.md#43-source-limits).

## Prerequisites for development

- **Go 1.27+**
- **ffmpeg** on `PATH`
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
| Encode new videos in a cloud (off by default)   | [docs/CLOUD_ENCODING.md](./docs/CLOUD_ENCODING.md) |
| Set that up on Cloudflare, AWS or Azure         | [deploy/README.md](./deploy/README.md)         |
| Test and CI                                     | [TESTING.md](./TESTING.md)                     |
