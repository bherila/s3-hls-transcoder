# One Go worker, multiple tenants

The Go transcoder image can serve independent applications from one container.
Each tenant keeps its own source bucket, output bucket and credentials. Existing
`SOURCE_*` / `DEST_*` single-pair configuration still works.

`BUCKETS_CONFIG_FILE` (preferred for secrets) or `BUCKETS_CONFIG` accepts an array
of bucket pairs. The Go worker now visits one source per pair per round, rather
than draining the first bucket before visiting the next. Source processing is
serial across the whole runner: only one download/hash/fingerprint/transcode
pipeline is active at a time. A tenant with a large backlog therefore cannot
start a second ffmpeg encode alongside another tenant's encode.

Fairness is per source, not per CPU second. One long video can delay another
tenant until it finishes or reaches `ENCODE_TIMEOUT_SECONDS`. In daemon mode the
next sweep starts with the tenant following the last attempted source, so a
long encode or stalled S3 request cannot always take the first turn.
The next tenant is also saved in the first configured output bucket under
`.scheduler/`, keyed by a hash of the ordered bucket identities. Fresh cron
processes therefore rotate tenants too. This object contains only a version and
tenant index, with no credentials or source keys. Failed coordinator reads or
writes are reported; the worker falls back to its in-memory tenant order, so
other output buckets remain usable. Durable fairness across fresh processes
requires this coordinator bucket to be readable and writable. Its hint read uses
at most two seconds and one tenth of the shared processing budget, preserving
time for healthy tenants when it is unavailable.

Each output bucket also holds one `.transcoder.cursor.json` (or
`.imagehasher.cursor.json`) with the source identity and last source key. These
private bookkeeping objects must not be exposed through a public media proxy.
After the shared budget expires, the next scan resumes after the attempted key,
including keys that failed and cached prefixes. Reaching EOF clears the source
cursor: the following scan wraps, retrying failed sources and discovering new or changed keys behind the cursor. A parent cancellation or
SIGTERM saves the last completed key instead, retrying its interrupted source.
Changing source bucket, endpoint or prefix resets its source cursor. Credential
rotation does not reset progress.

Source listings must support ordered S3 `ListObjectsV2` with `StartAfter`,
including a boundary key that was deleted. General-purpose S3 buckets and the
usual R2/MinIO compatible API provide this contract; S3 directory buckets do not.
One listing page per active tenant and one cursor per output bound scheduler
memory/state; the worker does not retain the whole object list.

## Example: Vora and Kath

Save a real JSON array as `/etc/transcoder/buckets.json`. All credentials and
endpoints below are placeholders; substitute bucket-scoped tokens. The two
sides may use different endpoints or accounts.

```json
[
  {
    "name": "vora",
    "source": {
      "bucket": "vora-input",
      "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com",
      "prefix": "media/reviewed/",
      "accessKeyId": "VORA_SOURCE_KEY",
      "secretAccessKey": "VORA_SOURCE_SECRET"
    },
    "dest": {
      "bucket": "vora-encoded",
      "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com",
      "accessKeyId": "VORA_OUTPUT_KEY",
      "secretAccessKey": "VORA_OUTPUT_SECRET"
    }
  },
  {
    "name": "kath",
    "source": {
      "bucket": "kath-wedding",
      "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com",
      "prefix": "videos/",
      "accessKeyId": "KATH_SOURCE_KEY",
      "secretAccessKey": "KATH_SOURCE_SECRET"
    },
    "dest": {
      "bucket": "kath-wedding-hls",
      "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com",
      "accessKeyId": "KATH_OUTPUT_KEY",
      "secretAccessKey": "KATH_OUTPUT_SECRET"
    }
  }
]
```

Use Vora's actual reviewed-object prefix from its existing worker configuration;
the example prefix is illustrative. Source prefix filtering is literal. Do not
broaden it to include uploads that the app has not approved.

`name` is an optional unique label for structured logs. Unnamed pairs use
`pair-0`, `pair-1`, etc. It changes no object keys or app integration contracts.
Credential resolution stays bucket → pair → side-specific environment fallback.
Use explicit per-bucket credentials for independent tenants to avoid accidental
fallback to another tenant's token. Grant source reads only and the required
output reads/writes/deletes. Keep the JSON file out of git and mount it read-only.

Only the trusted application may write markers. Restrict uploaders to disjoint prefixes across all pairs sharing a bucket. Whole-bucket scans cannot share a bucket with markers.

`source.excludePrefix` is optional and set per pair. It names the prefix in that
pair's source bucket where its app writes exclusion markers
(`<excludePrefix><sourceKey>.json`) for uploads that must stay in the bucket but
stop being served; see
[docs/INTEGRATION.md §4a](./INTEGRATION.md#4a-excluding-a-source-rejected-or-withdrawn-uploads).
Leave it out for pairs that do not use markers. `SOURCE_EXCLUDE_PREFIX` applies
only to the single-pair `SOURCE_*` configuration, not to structured pairs.

```json
{
  "source": {
    "bucket": "app-uploads",
    "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com",
    "prefix": "videos/",
    "excludePrefix": "excluded/"
  },
  "dest": { "bucket": "app-hls", "endpoint": "https://ACCOUNT.r2.cloudflarestorage.com" }
}
```

For example, run the image built from this change with a shared CPU/memory cap:

```sh
docker run -d --name shared-hls --restart unless-stopped \
  --cpus=2 --memory=4g \
  --mount type=bind,src=/etc/transcoder/buckets.json,dst=/run/secrets/buckets.json,readonly \
  -e BUCKETS_CONFIG_FILE=/run/secrets/buckets.json \
  -e POLL_FALLBACK_SECONDS=300 \
  -e MAX_RUNTIME_SECONDS=3600 \
  -e CLEANUP_DELETED_SOURCES=true \
  ghcr.io/bherila/s3-hls-transcoder:YOUR_TESTED_TAG
```

Choose CPU, memory and temporary disk capacity for your largest video. Serial
source scheduling prevents concurrent encodes within this worker; Docker's
resource limits bound its total host usage. `MAX_CONCURRENCY` remains reserved
in the Go configuration and does not enable parallel jobs. This is not a
host-wide semaphore: separate worker containers, the imagehasher, or other
ffmpeg processes still consume resources independently.

## Isolation and triggering

- Every output bucket must be distinct, even when destination prefixes differ.
  Mappings, content hashes, reverse references, fingerprints, tombstones and
  locks all remain inside that bucket. There is no cross-tenant deduplication.
- No output bucket may share endpoint + bucket name with any source bucket.
  Disjoint configured prefixes do not make this safe: actual output paths are
  bucket-global, and startup rejects this configuration.
- Each pair holds its existing `.transcoder.lock` while its scan is suspended
  between turns. A busy lock, lock error or scan error skips only that pair.
- Cleanup runs for a pair after its resumed source scan reaches EOF. It performs
  a separate full-prefix source scan using that pair's credentials and output
  bucket; processing cursors never narrow the live-reference cleanup check.
- The runtime budget (`MAX_RUNTIME_SECONDS × BUDGET_MULTIPLIER`) is shared by
  every pair. No source starts after it, but a source already being processed is
  finished. Every held lock is renewed until then, so no other worker can take a
  pair in the meantime. A source may take up to `ENCODE_TIMEOUT_SECONDS`
  (default 21600); reaching it cancels its downloads, S3 calls and subprocesses
  and counts as a failed attempt, so the video is given up after
  `TOMBSTONE_MAX_ATTEMPTS`. Set it above the longest expected single
  encode on the host, and remember that it is also how long one video can hold
  up the other tenants. SIGTERM interrupts the source at once; it is retried on
  a later sweep without a failure tombstone. Lock release uses separate bounded
  contexts. Scheduler finalization allocates up to five seconds
  to progress writes and reserves up to five more for individual lock-release
  attempts, so an unavailable destination does not consume every release's
  context. A failed release safely leaves its lock to expire. Scheduler
  finalization can add up to ten seconds beyond the last source, and a
  per-video lease release separately permits up to ten seconds. Allow these
  margins where the platform limits how long a run may last.
- Polling and a single Redis wake queue or HTTP `/wake` endpoint wake a full
  sweep of all pairs. Wake requests are coalesced signals, not tenant jobs.
  Tenant-specific queues, wake tokens and per-tenant encode policies are not
  introduced here. One shared HTTP token should be kept within trusted callers.
- Ladder, cleanup, re-encode, tombstone and source length options apply to every configured pair.
  Use a separate worker when those policies must differ. Black-bar removal is
  set per pair: `AUTO_CROP` is the default, and a pair's root-level `autoCrop`
  (`off`, `detect` or `on`) overrides it. `AUTO_CROP_BACKFILL` applies to every
  pair whose mode is not `off`. Exclusion markers are also an exception:
  `source.excludePrefix` is per pair, its markers are listed with
  that pair's source credentials once per pass, and a failed listing skips only
  that pair (processing and cleanup) for the pass.

Daemon and one-shot cron workers both resume durable tenant/source progress.
Destination locks protect media/index changes; the tenant cursor is a scheduling
hint with last-writer-wins updates if identical workers overlap. Run only one
worker to enforce the shared CPU/memory budget. Deleting cursor objects safely
restarts listing from the beginning but temporarily loses scheduling progress.

## Moving from separate workers

1. Prepare the JSON file from the existing worker settings, retaining the exact
   source prefixes, endpoints and bucket-scoped credentials. Build/test the new
   image and retain the old image references and configurations for rollback.
2. Stop the old video workers and any cron jobs for those pairs. Wait for their
   processes to exit before starting the shared worker. Existing bucket locks
   protect storage if runs overlap, but overlap defeats the shared resource cap.
3. Start one shared worker. Watch the `tenant`, `sourceBucket` and `destBucket`
   log fields; confirm both tenants receive turns and existing objects are
   reported as cached. Upload one new video through each app and verify its HLS
   mapping and playback in its own output bucket.
4. Verify CPU/memory use and cleanup with a disposable upload before retiring
   the old configurations. To roll back, stop the shared worker first, then
   restore the old workers with their original settings.

No bucket moves, mapping migrations, app code changes or deployment operations
are required by the code change itself.

## Separate HLS wrapping keys

For each of `hlsEncryption`, `hlsKekId`, `hlsKek` and `hlsKeks`, the first
nonempty value wins. Set it on the destination first, then the pair, then
use the environment fallback (`HLS_ENCRYPTION`, `HLS_KEK_ID`, `HLS_KEK`,
`HLS_KEKS`). Use distinct key sets for independent applications. Keep
pair JSON containing KEKs in a read-only secret mount. Give both the
transcoder and frame worker the current key and additional unwrap set.
The consuming app needs the complete unwrap set, including the current key.

`hlskeys --pair` selection uses the pair name or `pair-<zero-based index>`
for an unnamed pair. Put the command name before flags. See the
[maintenance runbook](HLS_ENCRYPTION.md).
