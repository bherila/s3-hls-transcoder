# PLAN.md

## Goal

Self-hosted video transcoder. Scans an S3-compatible source bucket and produces HLS streaming output in a destination bucket. Runs as a container or plain binary on any host, as a cron one-shot, a poll loop, or woken by Redis or HTTP. Avoids per-minute pricing of hosted services like Cloudflare Stream or AWS MediaConvert.

## Architecture

A Go library (`core/`) plus thin worker entrypoints (`cmd/transcoder`, `cmd/cloudencoder`, `cmd/framegrabber`, `cmd/imagehasher`). A TypeScript implementation for AWS Lambda and Cloudflare Containers existed until 2026-12-07 and was removed because only the Go workers ran in production.

```
.
├── core/               # All the real work: config, locks, scan, mappings, ffmpeg and image pipelines
├── cmd/                # Worker entrypoints
├── Dockerfile          # transcoder + cloudencoder + framegrabber image
├── deploy/             # runbook and infrastructure for cloud encoding
├── Dockerfile.imagehasher
├── PLAN.md  SPEC.md  TESTING.md  FUTURE.md  README.md
└── docs/
```

## Tech choices

- **Go 1.27+**, one static binary per worker.
- **Native ffmpeg binary** (not ffmpeg.wasm — see Decision log), spawned directly; ImageMagick and the PDQ hasher for images.
- **AWS SDK for Go v2** — works uniformly against R2, S3, MinIO, etc.
- **HLS with fMP4/CMAF segments** — universal device support; DASH-compatible later if needed.
- Standard `testing` package for tests.

## Default ABR ladder

H.264 (Main profile) + AAC, four rungs. A rung is named for its **short edge** and keeps the
source's aspect ratio and orientation — a portrait 1080×1920 phone video gets a 360×640 360p,
never a 640×360 frame with the picture pillarboxed inside it. Rungs whose short edge exceeds
the source's are skipped (no upscaling); a source smaller than the lowest rung gets that rung at
its own size. Each rung's video bitrate is capped at 1.25× the source bitrate (floor 200 kbps),
since spending more only re-encodes the source's artifacts.

| Rung  | Short edge | 16:9 landscape | 9:16 portrait | Video bitrate | Audio bitrate |
| ----- | ---------- | -------------- | ------------- | ------------- | ------------- |
| 360p  | 360        | 640×360        | 360×640       | 800 kbps      | 96 kbps       |
| 480p  | 480        | 854×480        | 480×854       | 1400 kbps     | 128 kbps      |
| 720p  | 720        | 1280×720       | 720×1280      | 2800 kbps     | 128 kbps      |
| 1080p | 1080       | 1920×1080      | 1080×1920     | 5000 kbps     | 192 kbps      |

Resolution is the **display** size: ffprobe's rotation (Display Matrix side data, or the legacy
`rotate` tag) is applied first, as phones store portrait video as rotated landscape frames.

Configurable via `HLS_LADDER` env var (JSON array).

### Re-encoding outputs from older encoders

Encoders before 0.2.0 fit every source into the ladder's landscape boxes, so portrait, square,
4:3 and rotated phone video came out letterboxed or pillarboxed. Set
`REENCODE_BELOW_VERSION=0.2.0` on a worker to fix existing outputs: a mapping written by an
older encoder is no longer a cache hit. The source is downloaded to a temporary file and probed
there (ffmpeg and ffprobe never read a URL); if its display aspect matches the ladder's, the old output was
already right and the mapping and metadata are just restamped. Otherwise it is re-encoded over
the same `by-id/<contentId>/` tree. Content another key already re-encoded is restamped too, so
each output is checked once. Unset the variable once a full sweep reports no re-encodes.

0.3.0 tone-maps HDR sources (HLG, PQ) to SDR BT.709 (see below). With
`REENCODE_BELOW_VERSION=0.3.0`, an older output is re-encoded when its source probes as HDR
and its metadata lacks `toneMapped`, and restamped otherwise, so an SDR library costs one
download and probe per video, not a re-encode. The layout check above still applies to outputs from before
0.2.0.

### HDR sources

An HDR source (transfer `arib-std-b67` or `smpte2084`) is converted once, after any AUTO_CROP
crop and before the ladder split, with
`zscale (linearize, BT.2020, npl=100) → tonemap=mobius → zscale (BT.709, tv range) → yuv420p`. The first
zscale also resizes to the largest rung, so the float conversion of a 4K source runs at 1080p
cost. Renditions are tagged BT.709 (`-color_primaries/-color_trc/-colorspace bt709`). Scene
thumbnails apply the same chain. SDR sources get byte-identical arguments to 0.2.0. Dolby
Vision profile 5 is detected and left as before (logged). Fingerprints are still computed
from the untouched source, so they do not change on re-encode. This needs an ffmpeg with
`zscale` (libzimg); the Alpine and Debian packages have it.


## Bucket layout

Source bucket (read-only — we never modify or delete):

```
videos_source/
  ...arbitrary tree of source video files...
```

Destination bucket:

```
videos_hls/
  .transcoder.lock                  ← global single-runner lock
  by-id/
    sha256:<hash>/                  ← v1 byte-hash content IDs
      master.m3u8
      360p/index.m3u8, seg_00001.m4s, ...
      480p/...
      720p/...
      1080p/...
      metadata.json
      trickplay/thumbnails.vtt, sprite-0.jpg, ...  ← optional seek previews
      .processing                   ← per-video lease (deleted on success)
  mappings/
    <full-source-path>.json         ← preserves source dir structure
  fingerprints/
    <id>.bin                        ← MPEG-7 video signatures
    index.json                      ← lookup index for similarity search
  refs/
    <id>.json                       ← reverse index: source keys pointing at <id>
  cloud-jobs/
    <id>/job.json, claim.json, upload.json, result.json  ← open cloud encodes (docs/CLOUD_ENCODING.md)
  status/
    transcoder.json, imagehasher.json  ← what the worker is doing, for an admin view
```

The `by-id/` directory + `<scheme>:<id>` content IDs leave room for future identifier types (e.g., `psig:` for stronger perceptual matches) without schema migration.

## Mapping file format

```json
{
  "sourceKey": "marketing/intro-2024.mp4",
  "sourceEtag": "...",
  "sourceSize": 12345678,
  "sourceLastModified": "2024-01-15T10:30:00Z",
  "contentId": "sha256:f7c3bcc0...",
  "hlsRoot": "by-id/sha256:f7c3bcc0.../master.m3u8",
  "encodedAt": "2026-04-25T...",
  "encoderVersion": "0.1.0"
}
```

Client lookup: `GET <bucket>/mappings/<source-path>.json` → read `hlsRoot` → fetch `master.m3u8` → play.

## Reverse index

`mappings/` answers "what output does this source key have?". `refs/<id>.json` answers the reverse — "which source keys point at this content?" — which is what refcounted cleanup needs:

```json
{
  "version": 1,
  "contentId": "sha256:f7c3bcc0...",
  "sourceKeys": ["marketing/intro-2024.mp4", "archive/intro-copy.mp4"],
  "updatedAt": "2026-06-14T..."
}
```

Without it, deciding whether one content ID is still referenced costs a GET of every mapping in the bucket. A complete index costs one GET. Indexes retain at most 1,000 unique keys; more highly shared content uses `version: 2` and `overflow: true`, whose sampled keys are never authoritative. Readers scan the full `mappings/` tree for overflowed indexes instead. Small complete indexes keep `version: 1`. Older v1-only workers reject overflowed v2 indexes and fail closed; upgrade all workers before processing a destination containing v2 indexes, including during rollback.

Maintenance rules, which keep the index safe to trust:

- A reference is added **before** its mapping is written, and a superseded one removed **after**. A complete index therefore only ever over-reports. Once the 1,000-key cap is exceeded, its overflow marker requires a full mapping scan; the stored sample may omit live references and must never be trusted for GC.
- Cleanup confirms each remaining reference against the mapping it names (one GET per reference) and rewrites the index without the stale ones, so an interrupted run cannot pin content forever.
- Content with no `refs/<id>.json` — written before the index existed, or with the index deleted out of band — falls back to a full `mappings/` scan. The result is backfilled within the cap. An overflowed index continues to require a scan until a later complete scan fits within the cap.
- `refs/<id>.json` lives outside `by-id/`, which is the prefix served to players: the index names source keys, which are private and span every source that deduped onto the content. Keeping it out also leaves `by-id/` genuinely immutable for caching. Cleanup deletes it explicitly when the content is GC'd.

Read-modify-write on `refs/<id>.json` is unsynchronized, which is safe because a destination bucket is written by exactly one runner at a time (global lock) and destination buckets must be unique per run.

## Transcoding pipeline

For each cron invocation:

1. **Acquire global lock** at `videos_hls/.transcoder.lock` (atomic conditional PUT). If held by a live worker, exit. If stale, claim it.
2. List `videos_source/` (paginated).
3. For each source key, in order, while runtime budget remains:
   1. **HEAD source** → ETag, size, last-modified.
   2. **Mapping cache check**: if `mappings/<source-path>.json` exists with matching ETag+size, **skip** (already processed, fast path).
   3. **Stream source once**, computing in parallel: SHA-256 of bytes, MPEG-7 video signature.
   4. **Byte-hash dedup**: if `by-id/sha256:<hash>/master.m3u8` exists, write mapping pointing at it. Done.
   5. **Perceptual match**: load fingerprint index, compare against existing signatures within `PERCEPTUAL_THRESHOLD`:
      - No match → step 6.
      - Matches found → log the best candidate and quality comparison, and record every match (≤ 20, best first) as `perceptualMatches` in `metadata.json` for ownership-aware consumers; never reuse, repoint, or delete existing content.
   6. **Acquire per-video lease** at `by-id/<id>/.processing`.
   7. **Transcode** to ABR ladder via ffmpeg. Output fMP4 segments + per-resolution playlists + master playlist.
   8. **Write** `metadata.json` + fingerprint file + mapping file. **Release per-video lease.**
4. **Release global lock**, exit.

## Locking

Two layers.

### Global single-runner lock

Object key: `videos_hls/.transcoder.lock`.

Acquisition uses S3 conditional PUT with `If-None-Match: *` (atomic; supported by R2 and modern S3 since Nov 2024).

Lock contents:

```json
{
  "workerId": "<uuid>",
  "platform": "local",
  "hostname": "...",
  "startedAt": "2026-04-25T10:00:00Z",
  "expectedEndBy": "2026-04-25T10:15:00Z",
  "lockTtlSeconds": 1350
}
```

Three time values, distinct on purpose:

| Value                 | Default              | Purpose                                                                          |
| --------------------- | -------------------- | -------------------------------------------------------------------------------- |
| `MAX_RUNTIME_SECONDS` | 3600                 | Planned length of a run. Default 3600.                                           |
| Self-imposed budget   | `MAX_RUNTIME × 0.75` | Checked before each video. If exceeded, finish in-flight, release lock, exit.    |
| Lock TTL              | `MAX_RUNTIME × 1.5`  | Stale-lock cutoff for crash recovery, renewed while the lock is held. |

**Startup flow**:

1. Conditional PUT new lock. Success → start work.
2. Failure (lock exists) → GET lock, check `(now - startedAt)` against its `lockTtlSeconds`.
3. Within TTL → exit immediately (no-op cron run).
4. Past TTL → DELETE then conditional PUT (atomic; if a third worker beat us, our PUT fails, we exit).

**Shutdown flow**:

- Graceful (budget elapsed): DELETE lock, exit.
- Crash: lock left to expire one TTL after its last renewal.

**Renewal**: a held lock is rewritten four times per TTL (`If-Match`), extending `lockTtlSeconds` from the unchanged `startedAt`. A worker that finds its lock taken, or cannot renew it in time, stops its work.

### Per-video lease

Object key: `by-id/<id>/.processing`. Same conditional-PUT pattern.

Redundant under the v1 single-runner global lock, but kept because it lets us safely raise `MAX_CONCURRENCY` later without changing data structures.

## Runtime limit

`MAX_RUNTIME_SECONDS` defaults to 3600 and is configurable: budget = 0.75 × max, lock TTL = 1.5 × max. Under a supervisor that restarts the daemon, the runtime cap only bounds a single pass.

The budget stops new work; it does not interrupt an encode. A video that takes longer than the budget would otherwise be encoded from the start by every run and never finish. `ENCODE_TIMEOUT_SECONDS` (default six hours) bounds one source instead, and a source that reaches it is a failed attempt, so `TOMBSTONE_MAX_ATTEMPTS` ends the retries.

## Configuration (env vars)

Bucket pairs are configured one of three ways, in priority order:

1. `BUCKETS_CONFIG_FILE` — path to a JSON file with an array of pairs.
2. `BUCKETS_CONFIG` — JSON literal with an array of pairs.
3. `SOURCE_*` / `DEST_*` env vars — convenient single-pair fallback.

The Go workers schedule one source per pair per round with one active pipeline
across all pairs. Durable tenant rotation and per-destination source checkpoints
retain progress across daemon sweeps and fresh cron processes. See
[multi-tenant operation](./docs/MULTI_TENANT.md) for isolation, shared deadlines
and migration from separate containers.

Each pair JSON object:

```jsonc
{
  "name": "my-app", // optional unique Go worker log label
  "source": {
    "bucket": "videos_source",
    "endpoint": "https://<account>.r2.cloudflarestorage.com",
    "prefix": "uploads/", // optional
    "excludePrefix": "excluded/", // optional: exclusion markers (SPEC §1.1a)
    "accessKeyId": "...", // bucket-level credentials (optional)
    "secretAccessKey": "...",
    "region": "auto", // optional
  },
  "dest": { "bucket": "videos_hsts", "endpoint": "..." },
  "accessKeyId": "...", // pair-level credentials (optional)
  "secretAccessKey": "...",
  "region": "auto",
}
```

**Credential cascade per bucket:** `bucket.accessKeyId` → `pair.accessKeyId` → env var (`SOURCE_ACCESS_KEY_ID` for source side, `DEST_ACCESS_KEY_ID` for dest side). Same for `secretAccessKey` and `region`.

**Overlap validation:** startup refuses to run if any source bucket shares endpoint + bucket name with any destination bucket, regardless of configured prefixes: output paths are bucket-global. Different endpoints with the same bucket name are _not_ overlap. Source-vs-source sharing is allowed. Destination buckets must be unique per run because mappings are stored under the destination bucket's global `mappings/` namespace.

| Var                           | Required | Default              | Description                                                                   |
| ----------------------------- | :------: | -------------------- | ----------------------------------------------------------------------------- |
| `BUCKETS_CONFIG_FILE`         |    no    | —                    | Path to JSON file containing pair array                                       |
| `BUCKETS_CONFIG`              |    no    | —                    | JSON literal containing pair array                                            |
| `SOURCE_BUCKET`               |    †     | —                    | Source bucket name (single-pair fallback)                                     |
| `SOURCE_ENDPOINT`             |    †     | —                    | S3 endpoint URL (R2: `https://<account>.r2.cloudflarestorage.com`)            |
| `SOURCE_ACCESS_KEY_ID`        |    †     | —                    | Also acts as env-level fallback in BUCKETS_CONFIG                             |
| `SOURCE_SECRET_ACCESS_KEY`    |    †     | —                    | Also env-level fallback                                                       |
| `SOURCE_REGION`               |    no    | `auto`               |                                                                               |
| `SOURCE_PREFIX`               |    no    | ``                   | Scan and clean up only this prefix; end it in `/` (INTEGRATION.md §1a)        |
| `SOURCE_EXCLUDE_PREFIX`       |    no    | —                    | Source-bucket prefix of exclusion markers (single-pair only; SPEC §1.1a)      |
| `DEST_BUCKET`                 |    †     | —                    |                                                                               |
| `DEST_ENDPOINT`               |    †     | —                    |                                                                               |
| `DEST_ACCESS_KEY_ID`          |    †     | —                    | Env-level fallback                                                            |
| `DEST_SECRET_ACCESS_KEY`      |    †     | —                    | Env-level fallback                                                            |
| `DEST_REGION`                 |    no    | `auto`               |                                                                               |
| `HLS_LADDER`                  |    no    | (built-in)           | JSON array overriding ABR ladder                                              |
| `REENCODE_BELOW_VERSION`      |    no    | —                    | Re-encode outputs an older encoder got wrong: layout before 0.2.0, HDR before 0.3.0 (see above) |
| `HLS_ENCRYPTION` | no | `off` | `aes-128` encrypts new CMAF encodes. See [operations](docs/HLS_ENCRYPTION.md). |
| `HLS_KEK_ID` | for encryption | — | Active wrapping key id, 1–16 lowercase letters or digits |
| `HLS_KEK` | for encryption | — | Active 32-byte wrapping key in standard base64 |
| `HLS_KEKS` | no | — | Additional unwrap keys, comma-separated `id:base64` pairs |
| `AUTO_CROP`                   |    no    | `off`                | Go worker: `detect` measures black bars, `on` also removes them (SPEC §6c)    |
| `AUTO_CROP_BACKFILL`          |    no    | `false`              | Go worker: check already-encoded content under the current `AUTO_CROP` mode   |
| `IMAGE_BORDER_DETECTION`      |    no    | `true`               | `cmd/imagehasher`: record solid image borders (INTEGRATION.md §6)             |
| `TRICKPLAY`                   |    no    | `false`              | Generate seek previews for new encodes (SPEC §6e) |
| `TRICKPLAY_INTERVAL_SECONDS`  |    no    | `2`                  | Minimum seconds per tile, a whole number from 1 to 86400 |
| `TRICKPLAY_BACKFILL`          |    no    | `false`              | With TRICKPLAY enabled, add missing previews to existing renditions |
| `TRICKPLAY_BACKFILL_MAX_PER_RUN` | no | `5` | Maximum preview backfill attempts per sweep |
| `SCENE_ANALYSIS`              |    no    | `false`              | Go worker: write `scenes.json` + cut thumbnails for new encodes (SPEC §6a)    |
| `SCENE_THRESHOLD`             |    no    | `8`                  | Lowest `scdet` score (0–100) recorded as a cut                                |
| `SCENE_THUMBNAIL_THRESHOLD`   |    no    | `12`                 | Lowest cut score that gets a thumbnail                                        |
| `SCENE_BACKFILL`              |    no    | `false`              | Go worker: also analyse previously encoded content, after each sweep          |
| `SCENE_BACKFILL_MAX_PER_RUN`  |    no    | `5`                  | Most contents backfilled per run                                              |
| `MAX_SOURCE_DURATION_SECONDS` |    no    | `21600`              | Go worker: longest source encoded or analysed; `0` = no limit (SPEC §4.3)     |
| `MAX_RUNTIME_SECONDS`         |    no    | platform default     | Self-imposed runtime budget ceiling                                           |
| `ENCODE_TIMEOUT_SECONDS`      |    no    | `21600`              | Longest one source may take; it may outlast the budget (SPEC §4.1)            |
| `LOCK_TTL_MULTIPLIER`         |    no    | `1.5`                | Lock TTL = `MAX_RUNTIME × this`                                               |
| `BUDGET_MULTIPLIER`           |    no    | `0.75`               | Budget = `MAX_RUNTIME × this`                                                 |
| `CLOUD_ENCODE_TARGET`         |    no    | —                    | Send new videos to a cloud encoder ([docs](docs/CLOUD_ENCODING.md), which lists the credentials each target needs) |
| `CLOUD_ENCODE_MAX_JOBS`       |    no    | `2`                  | Most unfinished cloud jobs per destination bucket                             |
| `CLOUD_ENCODE_TIMEOUT_SECONDS` |   no    | `7200`               | How long a cloud job may take before the host encodes the video itself        |
| `CLOUD_ENCODE_MAX_SOURCE_BYTES` |  no    | —                    | Larger sources are encoded on the host                                        |
| `CLOUD_ENCODE_FALLBACK`       |    no    | `host`               | `none` when the host can't encode: failed cloud encodes are sent again        |
| `PERCEPTUAL_THRESHOLD`        |    no    | `0.95`               | Similarity score required to log an advisory perceptual match                 |
| `PERCEPTUAL_DRY_RUN`          |    no    | `false`              | Retained for compatibility; perceptual matches are always non-destructive     |
| `CLEANUP_DELETED_SOURCES`     |    no    | `false`              | If `true`, run a refcount-aware orphan-mapping GC pass each invocation        |
| `CLEANUP_DRY_RUN`             |    no    | `false`              | If `true`, cleanup pass logs without deleting                                 |
| `MAX_CONCURRENCY`             |    no    | `1`                  | Reserved; Go workers process one source at a time across all pairs            |
| `LOG_LEVEL`                   |    no    | `info`               | `debug` / `info` / `warn` / `error`                                           |
| `POLL_FALLBACK_SECONDS`       |    no    | —                    | Run as a daemon: sweep cadence, and the safety net behind wake sources        |
| `REDIS_URL`                   |    no    | —                    | Wake on `LPUSH` to `TRANSCODE_QUEUE` (see "Trigger modes")                    |
| `TRANSCODE_QUEUE`             |    no    | `transcode:requests` | Redis list the worker blocks on                                               |
| `WAKE_HTTP_ADDR`              |    no    | —                    | Listen address for the transcoder's HTTP wake endpoint, e.g. `:8787`          |
| `IMAGEHASHER_WAKE_HTTP_ADDR`  |    no    | —                    | Same, for `cmd/imagehasher` — separate so both workers can share one env file |
| `FRAMEGRABBER_WAKE_HTTP_ADDR` |    no    | —                    | Same, for `cmd/framegrabber`                                                  |
| `FRAME_QUEUE`                 |    no    | `frame:requests`     | Redis list `cmd/framegrabber` blocks on                                       |
| `FRAME_REQUEST_PREFIX`        |    no    | `frame-requests/`    | Source-bucket prefix `cmd/framegrabber` scans (ignores `SOURCE_PREFIX`)       |
| `WAKE_HTTP_TOKEN`             |    no    | —                    | Shared secret required by `POST /wake` when set                               |

† Required when neither `BUCKETS_CONFIG_FILE` nor `BUCKETS_CONFIG` is set.

`.env.sample` (repository root) documents the full set with examples.

## Trigger modes

The Go workers (`cmd/transcoder`, `cmd/imagehasher`, `cmd/framegrabber`) share one trigger loop (`core.Serve`), selected entirely by environment:

| Mode         | Selected by                           | Behavior                                                                       |
| ------------ | ------------------------------------- | ------------------------------------------------------------------------------ |
| **one-shot** | neither wake source, no poll interval | Run a single pass and exit. This is the cron shape. With cloud encoding it waits, within its budget, for the encodes it started. |
| **poll**     | `POLL_FALLBACK_SECONDS`               | Run a pass, sleep, repeat.                                                     |
| **wake**     | `REDIS_URL` and/or `WAKE_HTTP_ADDR`   | Run a pass, then wait for a request or the `POLL_FALLBACK_SECONDS` safety net. |

Wake sources shorten the wait between an upload and its HLS output; they never replace the scan. Every pass is a full source-bucket scan, so a lost, duplicated, or unrelated wake request costs at most one extra pass and can never leave an upload unprocessed. Requests arriving while a pass is running coalesce into a single follow-up pass.

Two wake sources, usable together:

- **Redis** (`REDIS_URL`): the worker `BLPOP`s `TRANSCODE_QUEUE`. Suited to an app that already has Redis and can `LPUSH` after an upload.
- **HTTP** (`WAKE_HTTP_ADDR`, or `IMAGEHASHER_WAKE_HTTP_ADDR` for `cmd/imagehasher` — the two workers need distinct addresses and read distinct variables, so one shared env file cannot make them collide on a port): the worker serves `POST /wake` (202) and `GET /healthz` (200). This is the generic bucket-event path — an S3 notification through SNS/Lambda, an R2 notification through a Queue consumer Worker, or any webhook — because it needs no client for that event source. Request bodies are ignored. Set `WAKE_HTTP_TOKEN` to require it as `Authorization: Bearer <token>` or `X-Wake-Token`; without a token, anyone who can reach the address can trigger a pass, so bind it to a private interface or put it behind a proxy.

## Testing

Go unit tests in `core/`, run with `go test ./... -race`; see [TESTING.md](./TESTING.md) for required binaries and CI.

## Out of scope (see [FUTURE.md](./FUTURE.md))

- HEVC / AV1 codecs
- DASH manifest generation alongside HLS
- Per-job retry / resume across runs
- Web UI / status page
- Auth on playback URLs
- Subtitles / multi-audio-track passthrough
- Per-video config overrides

## Decision log

- **Native ffmpeg over ffmpeg.wasm.** Wasm builds exceed CF Worker 10 MB bundle limit even when minimized; single-threaded performance is unacceptable; 128 MB memory cap is unworkable for ABR transcoding.
- **HLS-only with CMAF segments in v1.** Universal support via Safari native + hls.js fallback. CMAF segments are DASH-compatible if dual-protocol becomes needed later.
- **H.264 + AAC only in v1.** HEVC/AV1 storage savings don't justify the encoding-CPU cost when egress is free on R2. FUTURE.md tracks for reconsideration.
- **Byte-hash + MPEG-7 video signature dedup in v1.** ETag is unreliable across multipart upload tools. Audio fingerprinting (Chromaprint) ruled out because many sources are silent.
- **`by-id/` directory + `<scheme>:<id>` content IDs.** Forward-compat for adding perceptual identifiers (`psig:...`) without schema migration.
- **Single-runner global lock + per-video lease.** Belt-and-suspenders. Global lock makes v1 simple; per-video lease is forward-compat for raising concurrency later.
- **Conditional PUT (`If-None-Match: *`) for atomic locking.** Supported by R2 and modern S3. Removes the read-then-write race.
- **Source bucket is read-only.** Never modified or deleted from. We only write to the destination bucket.
- **Exclusion markers in the source bucket, not a deny-list in the destination.** An app that must keep a source but withdraw it (a moderation rejection under a retention rule) writes `<excludePrefix><sourceKey>.json` beside its uploads. The app already owns that bucket, so it needs no write access to the transcoder's; the transcoder stays read-only there; and the existing cleanup pass reclaims the output by treating the key as deleted, reusing its reference counting instead of adding a second deletion path. Markers are listed once per pass, and a failed listing skips the pair rather than guessing that nothing is excluded.
- **Cloud encoders encode; the host publishes.** The fingerprint index, reverse references, HLS-encryption publishing and cleanup are read-modify-write and rely on one writer per destination. Splitting at that line lets encodes run in parallel anywhere without a new locking scheme, and a failed cloud attempt falls back to the same code on the host. Every provider is started by one authenticated HTTP call that carries the same two values (`core/clouddispatch.go`), and runs the same encoder.
