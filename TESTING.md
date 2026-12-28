# TESTING.md

Testing guide for `s3-hls-transcoder`. See [AGENTS.md](./AGENTS.md) for project conventions, [SPEC.md](./SPEC.md) for the behavioral contract being tested.

## Running tests

```bash
gofmt -l .                       # must print nothing
go vet ./...
go build ./...
REQUIRE_FFMPEG=1 REQUIRE_IMAGEMAGICK=1 go test ./... -race
```

A single package or test: `go test ./core -run TestScheduler -race`.

Some tests need external binaries and skip when they are missing, unless the matching `REQUIRE_*` variable is set (CI sets both so a missing binary is a failure, not a silent skip):

| Tests                                               | Binary        | Variable              |
| --------------------------------------------------- | ------------- | --------------------- |
| `core/ffmpeg_test.go`, frame/scene tests            | `ffmpeg`      | `REQUIRE_FFMPEG`      |
| `core/imageborder_test.go` (with a fake PDQ hasher) | `ImageMagick` | `REQUIRE_IMAGEMAGICK` |
| `core/pdq_test.go` (uses a fake hasher on PATH)     | none          |                       |

The Laravel package has its own tests, which need PHP 8.5 and Composer:

```bash
composer update
composer validate --strict --no-check-lock
composer lint
composer test
```

## What is covered

All tests live in `core/` next to the code. No live buckets are used: S3 behaviour runs against a local S3 HTTP fake.

- **Configuration**: parsing, credential cascade, same-bucket / overlapping-prefix rejection (`config_test.go`).
- **Locks**: conditional-PUT acquisition, stale takeover, renewal and loss, release, per-video lease ownership (`lock_test.go`).
- **Scheduling** (`scheduler_test.go`): round-robin order, independent tenant credentials and bucket routing, the shared budget, a source that outlasts it, the per-source timeout and what it counts against (`sourcelimits_test.go`), a lock lost mid-encode, fresh-cron tenant rotation, durable progress beyond cached or interrupted sources, deleted cursor keys, wrap/ETag changes, cancellation retries, lock and scan failure isolation, and stalled coordinator reads or progress writes.
- **Worker status** (`workerstatus_test.go`): the current source in its own tenant's file only, renewal during a long encode, idle after a run or an interruption, a lost pair left alone, and a failed write that fails nothing.
- **Scanning, mappings, content IDs, exclusion markers, cleanup/refcounting, reference index**: `scanner_test.go`, `contentid_test.go`, `exclude_test.go`, `cleanup_test.go`, `refs_test.go`.
- **ffmpeg pipeline**: real one- and multi-rendition transcodes validated against the published tree, ladder selection, fingerprints, scene analysis, frame grabbing (`ffmpeg_test.go`, `ladder_test.go`, `hlstree_test.go`, `fingerprint*_test.go`, `scenes_test.go`, `framegrabber_test.go`).
- **Source limits** (`sourcelimits_test.go`): length checks on stated, missing and understated durations, the encode's own stop, the output frame rate bound, unchanged frame timing for ordinary clips, refused manifests, and backfill checks on a local copy. All clips are generated; none are committed.
- **Images**: PDQ hashing, border detection and the hash of the picture inside a border, and autocrop, including images that carry comments (`image_test.go`, `pdq_test.go`, `imageborder_test.go`, `autocrop*_test.go`).
- **Cloud encoding** (`cloudjob_test.go`): dispatch, encode and publish end to end, clear and encrypted; every fallback to the host; the job limit and draining; withdrawn sources; identical bytes in two jobs; a crash between publishing steps; result validation; a job restarted after its machine was taken, with and without a warning; a host that can't encode; cron runs that publish their own encodes; the encoder's HTTP server and Lambda handler.
- **Starting cloud jobs** (`clouddispatch_test.go`): the calls to AWS Lambda, AWS Batch and Azure Batch, against local servers.
- **`deploy/`**: `terraform test` in `aws-lambda`, `aws-batch` and `azure-batch` with made-up provider answers, and `node --test deploy/cloudflare/worker.test.mjs`. None needs a cloud account, and none proves that a provider accepts the result.
- **Records the Laravel package reads** (`laravelfixtures_test.go`): the files in `laravel/tests/fixtures` are what the worker writes. After an intended change, run it with `UPDATE_FIXTURES=1` and then the package's tests.
- **`laravel/`** (`laravel/tests`): the rules on those records, reading and refusing storage, one read for many pages, retries and wakes.
- **Trigger loop**: one-shot, poll, and wake modes (`serve_test.go`).

## Adding new tests

- Put tests in `core/` beside the code, in the standard `testing` package.
- Needs a real binary → skip when it is absent and honour its `REQUIRE_*` variable.
- Always test the error paths, not just the happy path — the lock/lease design assumes retries are safe, so test the race conditions (412 → stale check → re-PUT, etc.).

## CI

`ci.yml` runs on every push to `main` and pull request. Pull requests that only change Markdown, `docs/` or `LICENSE` skip the Go job.

| Job     | Runs                                                                                                  |
| ------- | ----------------------------------------------------------------------------------------------------- |
| `build` | `gofmt`, `go vet`, `go build`, installs ffmpeg and ImageMagick, `go test ./... -race` with both `REQUIRE_*` set |
| `images` | builds both Docker images (nothing is pushed) and runs the `core` tests with the transcoder image's own ffmpeg |

Container images are published by `docker-publish.yml` (transcoder and frame grabber) and `docker-publish-imagehasher.yml`.

## HLS interoperability

Run `HLS_FIXTURE_DIR=/path/to/empty/scratch go test ./core -run '^TestEncryptedFixture$' -count=1`
to export the synthetic two-rendition fixture. In Vora run
`HLS_FIXTURE_DIR=/path/to/empty/scratch vendor/bin/phpunit tests/Interop/GoHlsOutputTest.php`.
This calls the application's read-only verifier on real Go-encrypted output.
No bucket access or deployment keys are needed.
