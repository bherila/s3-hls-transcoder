# AGENTS.md

Claude Code and Codex both read this file; there is no `CLAUDE.md`. The testing guide is in [TESTING.md](./TESTING.md).

Project: HLS video transcoder for S3-compatible buckets. Read **[PLAN.md](./PLAN.md)** for architecture and **[SPEC.md](./SPEC.md)** for the implemented behavioral contract; this file is the short version of conventions you'll need.

## Stack

- Go 1.27+. All logic is in `core/`; `cmd/` holds the thin worker entrypoints (`transcoder`, `cloudencoder`, `framegrabber`, `imagehasher`).
- ffmpeg as a native binary, spawned directly. ImageMagick and the PDQ hasher for images.
- AWS SDK for Go v2 for both source and destination — works against R2, S3, MinIO.
- Standard `testing` package. `gofmt`, `go vet` and `go test ./... -race` must pass.

## Layout

```
core/   ← all real logic (config, locks, scan, mappings, ffmpeg/image pipelines, Serve loop)
cmd/    ← worker entrypoints: transcoder, cloudencoder, framegrabber, imagehasher
deploy/ ← cloud encoding on Cloudflare, AWS and Azure: runbook, Terraform, Worker
laravel/ ← Composer package for applications: reads status, failures and cloud jobs, wakes, retries
```

There was a TypeScript implementation (Lambda / Cloudflare Containers / local cron); it was removed on 2026-12-07 because only the Go workers ran in production. Do not reintroduce a second implementation. Cloud encoding (`cmd/cloudencoder`) runs the same Go code from the same image: it only encodes, and the transcoder on the host remains the only writer of locks, indexes, mappings and tombstones. Providers differ only in how a job is started (`core/clouddispatch.go`) and in `deploy/`; keep it that way. `deploy/cloudflare/worker.js` is the one piece of JavaScript, because Cloudflare starts containers only from a Worker. See `docs/CLOUD_ENCODING.md`.

`laravel/` is not a second implementation: it never encodes, locks or writes anything but the deletion of a failure record. `composer.json` is at the root because Composer installs a repository from there, and its `vendor-dir` is `laravel/vendor` because Go would read a root `vendor/`. Pages, tables and access rules stay in the applications. `core/laravelfixtures_test.go` fails when a record the package reads changes. A new top-level file goes into `.gitattributes` unless the package needs it.

## Bucket conventions

- Configuration supports **multiple source/destination pairs** in a single run. One source per pair is processed per round, with one active pipeline and durable tenant/source progress across runs. Each pair has independent credentials with cascade: bucket-level → pair-level → env-level (`SOURCE_*` / `DEST_*`). See `docs/MULTI_TENANT.md`.
- **Overlap is rejected at startup**: no source bucket may share endpoint + bucket-name with any destination, even with disjoint configured prefixes, because outputs are bucket-global. Source-vs-source is allowed, but destination buckets must be unique per run.
- Source bucket: **read-only**. Never modify, delete, or move source files.
- Destination layout (full tree in PLAN.md):
  - `by-id/<scheme>:<id>/` — content-addressed HLS output (v1 scheme is `sha256`)
  - `mappings/<source-path>.json` — source path → content ID lookup
  - `fingerprints/` — perceptual signatures + index
  - `.transcoder.lock` — single-runner lock at bucket root
  - `status/<worker>.json` — what the worker is doing; apps read it, workers never do
- Always include the scheme prefix (`sha256:`) on content IDs — leaves room for `psig:` (perceptual) IDs later.

## Locking

- Global single-runner lock + per-video lease, both via S3 conditional PUT (`If-None-Match: *`).
- Time values: `MAX_RUNTIME_SECONDS` (planned run length), self-imposed budget (`× 0.75`: no new source starts after it), lock TTL (`× 1.5`, renewed while held), and `ENCODE_TIMEOUT_SECONDS` (limit on one source, which may outlast the budget).
- `MAX_RUNTIME_SECONDS` defaults to 3600s and is configurable.

## Source files

Uploads are untrusted. ffmpeg and ffprobe read them only from a local copy, through `sourceInput` / `restrictedInput` (`core/sourcelimits.go`), and a new step that decodes a source goes through `probeLimitedSource` first. See SPEC §4.3.

## Dedup

Two layers in v1: (1) byte-hash of source bytes (SHA-256), (2) MPEG-7 video signature (via `ffmpeg -vf signature`) for advisory perceptual matching. Audio fingerprinting was rejected because many sources are silent. Perceptual matches are logged for review/tuning but are not used to reuse, repoint, or delete content unless a future ownership-aware design can prove the source is authorized to affect the matched content.

## ABR ladder

H.264 Main + AAC. Default rungs: 360p / 480p / 720p / 1080p, named for their **short edge** and sized to the source's display aspect and orientation (no padding; rotation applied). Skip rungs above the source's short edge. HEVC/AV1 are out of scope (see [FUTURE.md](./FUTURE.md)).

## Conventions

- `.env` for local dev only — never committed. The canonical `.env.sample` is at the repository root.
- Errors fail loud — don't swallow exceptions in pipeline code. The lock+lease design makes retry safe.
- Don't add backwards-compat shims; this is a fresh project. If a design changes, change it.

## Where to look

- Setting up or changing a running worker: follow [.claude/skills/configure-transcoder/SKILL.md](./.claude/skills/configure-transcoder/SKILL.md), whichever agent you are. Update it when a setting is added, renamed or changes scope.
- Architecture, env vars, decisions: [PLAN.md](./PLAN.md)
- Behavioral contract: [SPEC.md](./SPEC.md)
- App-integrator contract (what a consuming app must do): [docs/INTEGRATION.md](./docs/INTEGRATION.md)
- Testing guide (how to run, mock strategy, what's covered): [TESTING.md](./TESTING.md)
- Laravel package: [laravel/README.md](./laravel/README.md)
- Deferred features: [FUTURE.md](./FUTURE.md)
- Running a worker: [README.md](./README.md) and the Dockerfiles
