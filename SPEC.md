# SPEC.md — Behavioral specification

This document describes **what the implemented system does** — the contract a user, operator, or integrator can rely on. It is a companion to [PLAN.md](./PLAN.md) (which covers design intent and rationale): SPEC.md tells you _what happens_, PLAN.md tells you _why we chose it_.

If something here disagrees with the code, the code wins and this doc is wrong — file it as a bug.

Building an app on top of the destination bucket? [docs/INTEGRATION.md](./docs/INTEGRATION.md) is the short version of this document, written for the app side.

---

## 1. Inputs

### 1.1 Source bucket

The source bucket is **read-only**. The system performs `HEAD`, `GET`, and `LIST` operations against it; it never issues `PUT`, `DELETE`, or `COPY`.

A source object is considered a video if its key's basename has one of the following extensions (case-insensitive): `.mp4`, `.mov`, `.mkv`, `.webm`, `.avi`, `.m4v`, `.mpg`, `.mpeg`, `.wmv`, `.flv`, `.ogv`, `.3gp`, `.ts`, `.m2ts`. Non-video keys are silently skipped during scanning.

If `SOURCE_PREFIX` (single-pair) or `source.prefix` (multi-pair) is set, only keys under that prefix are scanned. The value is a plain string prefix, used as configured (no normalization), so it should end in `/`. A pair's scan checkpoint records the prefix: a checkpoint written for another prefix is discarded and the next pass starts from the beginning. Cleanup ignores mappings whose source key is outside the prefix (§6), but they still count as live references to their content (§6 step 5), so narrowing a prefix leaves them, and the output they reference, in place until they are retired under the wider prefix ([INTEGRATION.md §1a](./docs/INTEGRATION.md#1a-scanning-part-of-the-bucket-source_prefix)).

### 1.1a Source exclusion markers

Off unless `SOURCE_EXCLUDE_PREFIX` (single-pair) or `source.excludePrefix` (multi-pair) is set; unset or empty leaves every behavior in this document unchanged. The value is normalized to no leading slash and exactly one trailing slash (`excluded`, `/excluded` and `excluded/` are all `excluded/`); a value made only of slashes is rejected at startup.

- **Marker.** Any object in the **source bucket** at `<excludePrefix><sourceKey>.json` excludes the source key `<sourceKey>`. Its body is ignored (apps write `{"reason": "…", "excludedAt": "…"}`). The transcoder never writes or deletes markers; the source bucket stays read-only.
- **Listing.** Once per pass per pair, after the pair lock is acquired and before its scan, every key under the exclude prefix is listed (paginated `ListObjectsV2`). Keys ending in `.json` become the pass's excluded set; other keys are ignored. A marker written during a pass takes effect on the next pass.
- **Fail closed.** If that listing fails, the pair is skipped for this pass — no source is processed and the cleanup pass does not run — the error is logged and counted as `failed`, and nothing is tombstoned. The pair's lock is released (and, in the Go worker, its source cursor is left where it was).
- **Scan.** An excluded key is skipped before step 4.2.2.1: no mapping read, download, transcode, mapping, reverse-index entry, fingerprint, tombstone or scene analysis. It is counted as `excluded` in the run summary (a field present only when some pair configures an exclude prefix). A wake request (Redis or `POST /wake`) only starts a pass, so it is subject to the same check.
- **Cleanup.** With `CLEANUP_DELETED_SOURCES=true`, excluded keys are removed from the live set (§6 step 1), so their mappings become orphans and go through the normal reference-counted GC. With cleanup off, an excluded source's existing mapping and output stay in place; it is just not processed again.
- **Re-enabling.** Deleting the marker makes the key an ordinary source on the next pass: mapping cache check, then byte-hash dedup or a transcode.
- **Validation.** Startup rejects marker prefixes overlapping any raw source prefix on the same bucket, including whole-bucket scans. Only trusted moderation services may write markers. `dest.excludePrefix` is rejected.
- The image worker (`cmd/imagehasher`) applies the same markers to its image sources and image-mapping cleanup.

### 1.2 Destination bucket

The destination bucket **must not overlap** with any source bucket. Overlap means the same endpoint (URL-normalized: lowercased scheme+host) AND bucket name, regardless of configured prefixes: output paths use the bucket-global namespace. Startup rejects both same-pair and cross-pair overlap.

Source-vs-source and dest-vs-dest sharing _is_ allowed.

---

## 2. Destination bucket layout

```
<dest-bucket>/[<dest-prefix>/]
├── .transcoder.lock                                ← global single-runner lock
├── by-id/
│   └── sha256:<64-hex>/                            ← content-addressed output
│       ├── master.m3u8
│       ├── 360p/index.m3u8 + seg_*.m4s + init.mp4
│       ├── 480p/...
│       ├── 720p/...
│       ├── 1080p/...
│       ├── metadata.json
│       ├── scenes.json                             ← scene analysis (SCENE_ANALYSIS, Go worker)
│       ├── scenes/<ms>.jpg                         ← one thumbnail per strong cut / black end
│       ├── frames/<ms>.jpg + <ms>_thumb.jpg        ← requested frames (cmd/framegrabber)
│       ├── frames/<ms>.error.json                  ← a frame request that cannot succeed
│       └── .processing                             ← per-video lease (transient)
├── mappings/
│   └── <source-key-verbatim>.json                  ← source → contentId pointer
├── fingerprints/
│   ├── index.json                                  ← perceptual lookup index
│   └── <contentId>.bin                             ← raw fingerprint bytes
├── cloud-jobs/<id>/                                ← open cloud encodes (transient, private)
└── status/transcoder.json, imagehasher.json        ← what the worker is doing (advisory, private)
```

Key invariants:

- **Content IDs are scheme-prefixed.** v1 emits only `sha256:<hex>`. The directory layout reserves room for future schemes (e.g., `psig:`) without migration.
- **Mapping keys preserve the source path verbatim**, with `mappings/` prefix and `.json` suffix. A source key `videos/2024/intro.mp4` maps to `mappings/videos/2024/intro.mp4.json`.
- The system **never deletes from the source bucket**, even when `CLEANUP_DELETED_SOURCES=true`.
- **`status/` is advisory.** Only the holder of the pair lock writes it: at least once a minute during a pass, soon after the source being processed changes, and once more as `idle` before the lock is released. A pair's file names only that pair's sources. No worker reads it, and a failed write is logged and never fails a pass. Fields are in [docs/INTEGRATION.md](./docs/INTEGRATION.md#is-the-worker-running).

---

## 3. Mapping resolution (client contract)

To play HLS for a source key, a client:

1. Fetches `<dest>/mappings/<source-key>.json`.
2. Reads `hlsRoot` from the JSON.
3. Fetches `<dest>/<hlsRoot>` (the master playlist) and plays it via any HLS player.

Mapping JSON:

```json
{
  "sourceKey": "videos/2024/intro.mp4",
  "sourceBucket": "my-source-bucket",
  "sourceEndpoint": "https://<account>.r2.cloudflarestorage.com",
  "sourceEtag": "<etag>",
  "sourceSize": 12345678,
  "sourceLastModified": "2024-01-15T10:30:00Z",
  "contentId": "sha256:f7c3bcc0…",
  "hlsRoot": "by-id/sha256:f7c3bcc0…/master.m3u8",
  "encodedAt": "2026-04-25T12:00:00Z",
  "encoderVersion": "0.1.0"
}
```

`hlsRoot` may point at the same content ID for two source keys whose bytes are identical (byte-hash dedup). Perceptual similarity never causes this: matches are advisory only (§5).

`sourceBucket` and `sourceEndpoint` record which configured pair wrote the mapping. Clients can ignore them; the cleanup pass (§6) uses them so that pairs sharing a destination bucket never delete each other's mappings.

---

## 4. Pipeline (per cron invocation)

Strict sequence. Steps numbered for cross-reference; side effects called out explicitly.

1. **Load + validate config.** Refuses to start on missing required vars or on source/destination overlap (§1.2).

2. **For each bucket pair** (one source per pair per round with one active source pipeline globally). Go daemon runners retain the next tenant between sweeps; bucket locks remain held across turns. See [multi-tenant operation](./docs/MULTI_TENANT.md):
   1. **Acquire global lock** at `<dest>/.transcoder.lock` via conditional PUT (`If-None-Match: *`).
      - Success → proceed.
      - Held by live worker (within `lockTtlSeconds`) → skip this pair cleanly.
      - Held but stale (past TTL) → DELETE and re-PUT atomically; if a third worker beat us, return.
   2. **Scan source bucket** with pagination. If the pair has an exclude prefix, its exclusion markers are listed first (§1.1a); a failure there skips the rest of this pair for the pass, cleanup included. For each video key, in listing order (an excluded key is skipped and counted as `excluded`):
      1. **Mapping cache check.** GET `<dest>/mappings/<source-key>.json`. If it exists with matching `sourceEtag` AND `sourceSize` → skip (counted as `cached`) — unless `REENCODE_BELOW_VERSION` is set and the mapping's `encoderVersion` is older, in which case the source is downloaded to a temporary file, probed, and either restamped (output already correct: layout right, and not an HDR source that lacks tone mapping) or re-encoded (step 3 is then skipped for it). A source whose tombstone (§4.2) has reached the attempt ceiling is not checked again, here or for black bars, and stays `cached`. See PLAN.md "Re-encoding outputs from older encoders". _(Go worker only.)_ With `AUTO_CROP_BACKFILL=true`, a hit whose mapping lacks the current AUTO_CROP stamp is checked for black bars instead (§6c) and re-encoded only if it needs cropping.
      1a. **Cloud encoding** (only with `CLOUD_ENCODE_TARGET`, and not for a re-encode): the source is sent to a cloud encoder (counted as `dispatched`) or waits for one (`pending`), and the steps below do not run on the host. After one failed cloud attempt they do, unless `CLOUD_ENCODE_FALLBACK=none`, which counts the failure toward the tombstone and sends the source again. Finished cloud encodes are published at the start of the pair's next pass, before its scan. See [docs/CLOUD_ENCODING.md](./docs/CLOUD_ENCODING.md).
      2. **Stream-and-hash.** Single GET of source bytes; in parallel compute SHA-256 of bytes and write to a temp file.
      3. **Byte-hash dedup.** If `<dest>/by-id/sha256:<hash>/master.m3u8` exists → write mapping pointing at it (counted as `deduped`); skip transcode.
      4. **Acquire per-video lease** at `<dest>/by-id/sha256:<hash>/.processing` via conditional PUT.
         - Held → counted as `busy`, skip this video.
      5. **Probe.** Run `ffprobe` to extract display resolution (rotation applied), duration, audio presence, bitrate. A source longer than `MAX_SOURCE_DURATION_SECONDS` fails here (§4.3).
      6. **Compute effective ladder.** Keep rungs whose short edge is at or below the source's short edge, sized to the source's aspect ratio and orientation, with video bitrate capped near the source's. No upscaling, no padding. With `AUTO_CROP` set to `detect` or `on`, the black bars are measured first, and under `on` a crop is applied to every rung (§6c). _(Go worker only.)_
      7. **Fingerprint** the source via dHash on keyframes sampled at `fps=1/2`, 9×8 grayscale.
      8. **Perceptual match search.** Read `<dest>/fingerprints/index.json` and compare against entries with comparable frame count (within 0.7 ratio prefilter). Similarity = 1 − meanHammingDist / 64.
         - Best similarity ≥ `PERCEPTUAL_THRESHOLD` (default 0.95): log the candidate match, its quality comparison, and `actedUpon: false`; continue without reusing, repointing, or deleting the matched content.
         - No match → continue.
      9. **Transcode** to HLS using ffmpeg with the effective ladder. Output: per-rung `index.m3u8` + `seg_*.m4s` + `init.mp4`, plus `master.m3u8` referencing all rungs.
      10. **Upload HLS output.** All segments + playlists uploaded under `by-id/<contentId>/`.
      11. **Upload fingerprint** (`fingerprints/<contentId>.bin`) and **upsert** into `fingerprints/index.json`.
      12. **Write metadata.json** (probe results + ladder used + encoder version), **add this source key to `refs/<contentId>.json`**, and **write mapping** for this source key. If the mapping previously pointed at a different content ID, the source key is removed from that content's `refs/<contentId>.json` afterwards.
      13. **Scene analysis** (Go worker, only if `SCENE_ANALYSIS=true`): see §6a. A failure is logged and leaves the output without an analysis; it never fails the source.
      14. **Release per-video lease** (DELETE `.processing`).
      15. Increment `processed` counter.
   3. **Cleanup pass** (only if `CLEANUP_DELETED_SOURCES=true`): see §6.
   4. **Scene backfill** (Go worker, only if `SCENE_BACKFILL=true`), after every pair's sweep and while the pair locks are still held: see §6a.
   5. **Release global lock** (DELETE `.transcoder.lock`).

3. After all pairs complete, return a summary `{ processed, cached, deduped, busy, failed, durationMs }` (plus `excluded` when exclusion markers are configured, and `dispatched` and `pending` with cloud encoding).

### 4.1 Budget exit

The budget is shared across all pairs. It decides when a run stops starting work: no source, listing, cleanup or backfill begins after it, and listings, cleanups and backfills in progress are cancelled. A source already being processed is finished, however long it takes, up to `ENCODE_TIMEOUT_SECONDS`; its locks are renewed meanwhile (§7). Reaching that limit counts as a failed attempt at the source (§4.2), because the next run would end the same way; a check of content whose output already plays (§6c) is not counted. A signal (SIGTERM) or a lost lock interrupts the source instead, without a tombstone. Locks are released and progress is persisted with a separate ten-second bounded context. Durable tenant rotation starts the next daemon sweep or fresh cron process with the pair following the last turn. Per-destination source checkpoints resume using ordered `ListObjectsV2`/`StartAfter`: a run ended by its budget resumes after the last source it attempted, while a run ended by a signal retries the interrupted source. Cleanup always performs its own full-prefix scan. See [multi-tenant operation](./docs/MULTI_TENANT.md) for cursor identity, storage and compatibility.

### 4.2 Failure handling

- A failure on any single source key is logged, increments `failed`, and the loop continues with the next key. The Go worker releases the per-video lease on success, error or cancellation, and uses error tombstones to limit repeated failures on the same source version. The TypeScript worker leaves failed leases to expire after `lockTtlSeconds`.
- A failure to acquire the global lock exits cleanly (return; not throw).
- A failure to list a pair's exclusion markers skips that pair for the pass, cleanup included, and counts one `failed` (§1.1a). Nothing is tombstoned.
- A failure during config load or overlap validation throws and aborts the run.

### 4.3 Source limits

Go worker only.

1. **Length.** `MAX_SOURCE_DURATION_SECONDS` (default 21600; `0` removes it) is checked right after the probe, before crop detection, fingerprinting, scene analysis or encoding. A longer source fails like any other (§4.2), with an error naming the setting.
   - The container's stated duration is compared first. One that is missing, negative, not finite or unreadable is treated as unknown, not as an error: many recorders write none.
   - The first video stream's packet timestamps are then read (demuxing only) and their span compared, with ten seconds of slack, for MP4/MOV, Matroska/WebM, AVI, ASF and FLV. Transport and program streams and Ogg may restart their timestamps midway, so theirs is not compared.
   - Every analysis pass over the whole source also stops reading at the limit (`-t`), and an encode stops 20 seconds after it. An encode that comes out more than ten seconds longer than the limit fails instead of being published cut off, whatever length the source reports.
2. **Repeated frames.** HLS output has a constant frame rate, so ffmpeg repeats frames to fill the gaps of a sparse source such as slides or a still screen. That is normal and never refused. Only the rate is bounded (`-fpsmax`), at the largest of: 60; 240, lowered so that the whole output stays within 1,296,000 frames (six hours at 60); and twice the source's real average rate. Below that bound, ffmpeg's own choice of rate is unchanged.
3. **What ffmpeg may open.** ffmpeg and ffprobe only read local files or a pipe, never a URL, with an explicit protocol whitelist. A source must be one of the containers behind the accepted extensions (MP4/MOV/3GP, Matroska/WebM, AVI, ASF, FLV, MPEG program or transport stream, Ogg) or a bare MPEG, H.264 or HEVC video stream. Playlists and manifests (HLS, DASH, concat) are refused whatever their extension. The worker's own HLS output is read by its own playlist code, and only joined fMP4 fragments reach ffmpeg.
4. **Existing outputs.** Content already encoded from a source longer than the limit stays published. `REENCODE_BELOW_VERSION`, `AUTO_CROP_BACKFILL`, `SCENE_BACKFILL` and `TRICKPLAY_BACKFILL` leave it alone, without downloading it when `metadata.json` records its duration, and pick it up if the limit is raised.

---

## 5. Deduplication behavior

Two layers, applied in order:

| Layer          | Trigger                                                                   | Cost                            | Action                                                                                                 |
| -------------- | ------------------------------------------------------------------------- | ------------------------------- | ------------------------------------------------------------------------------------------------------ |
| **Byte-hash**  | SHA-256 of source bytes matches an existing `by-id/sha256:<hash>/` entry  | Always computed during download | Add a reference and write a mapping pointing at the existing entry. No transcode.                      |
| **Perceptual** | dHash similarity ≥ `PERCEPTUAL_THRESHOLD` against an existing fingerprint | One ffmpeg pass per new video   | Advisory only: log candidate matches and quality comparison; do not reuse, repoint, or delete content. |

Every perceptual match at or above the threshold (not just the best) is recorded in the new content's `metadata.json` as `perceptualMatches` — `[{contentId, similarity}]`, highest similarity first then content ID, at most 20, excluding the content itself; `[]` when none matched; absent for content encoded before the field existed. Only content already in the fingerprint index (encoded earlier) can appear, so consumers check both directions. The list is the hand-off to an ownership-aware consumer (see `docs/INTEGRATION.md`); the transcoder itself never acts on it.

Perceptual matching is intentionally advisory because fingerprints do not prove tenant, owner, source-prefix, ACL, or exact-byte equivalence. A match must not cause mappings to be reused/repointed or existing outputs to be garbage-collected without an ownership-aware authorization design.

`PERCEPTUAL_DRY_RUN=true` is retained as a configuration flag, but perceptual matches are always non-destructive.

---

## 6. Cleanup pass (CLEANUP_DELETED_SOURCES)

Off by default. When enabled, runs once per bucket pair after all source keys have been processed. Algorithm:

1. **Enumerate live source keys** by re-scanning the source bucket (no extension filter — every key counts as live), then remove the keys this pass's exclusion markers name (§1.1a): an excluded source is treated exactly like a deleted one, although its object remains in the source bucket.
2. **Enumerate mapping keys** under `<dest>/mappings/`.
3. **Compute orphans:** mappings whose decoded source key is NOT in the live set AND whose `sourceBucket`/`sourceEndpoint` match the pair being cleaned. Mappings written by another pair — or by a version that predates those fields — are skipped.
4. **Group orphans by `contentId`.**
5. **For each contentId in the orphan set:**
   - Read `refs/<contentId>.json` for the source keys that reference it. The index is capped at 1,000 keys so duplicate uploads cannot cause unbounded read-modify-write amplification. Complete indexes use version 1; overflowed, incomplete indexes use version 2 so older v1-only readers reject them rather than treating a sample as complete. If the object is absent or marked `overflow`, fall back to `findMappingsForContentId(contentId)` (a full `mappings/` scan) and backfill a bounded index from the result.
   - Confirm each referenced key that is not itself an orphan: read `mappings/<key>.json` and keep the reference only if it exists and still names this contentId. This yields `liveCount` and prunes references left behind by interrupted runs.
   - If `liveCount == 0` → delete `by-id/<contentId>/` (recursive), delete `fingerprints/<contentId>.bin`, delete `refs/<contentId>.json`, and remove the index entry.
   - If `liveCount > 0` → leave the transcoded output and fingerprint in place (other live source paths still use it) and rewrite `refs/<contentId>.json` with the surviving references.
6. **Always delete the orphan mapping objects themselves**, regardless of refcount.

The reverse index makes step 5 cost one GET per orphaned content ID plus one per surviving reference, instead of a GET of every mapping in the bucket per orphaned content ID. See "Reverse index" in [PLAN.md](./PLAN.md).

`CLEANUP_DRY_RUN=true` causes the cleanup pass to log every action it would take without performing any deletes, for excluded sources as for deleted ones.

The cleanup pass respects `source.prefix` — it only treats mappings _under_ a pair's source prefix as candidates — and, independently, only considers mappings its own pair wrote (step 3). Either check alone protects shared dest buckets with multiple source pairs; together they also cover pairs whose prefixes overlap.

The image worker's cleanup pass (`image-mappings/`) applies the same ownership check. It needs no refcounting: each image mapping stands alone, so an orphan mapping is simply deleted.

---

## 6a. Scene analysis (SCENE_ANALYSIS, SCENE_BACKFILL)

Go worker only. The app-facing format is in [docs/INTEGRATION.md §7](./docs/INTEGRATION.md#7-scene-analysis-and-frame-extraction).

1. One decode of the local source scaled to a 180 px short edge runs `blackdetect=d=0.25:pix_th=0.10` and `scdet=threshold=SCENE_THRESHOLD`. Cut times are the first frame of the new shot; black segments end at the first non-black frame. Times are then moved onto the **playback timeline** (§6b) by adding the published stream's playback lead (its first presentation time minus its first decode time, measured on the top rendition) and floored to whole milliseconds.
2. Cuts closer than 500 ms merge into the strongest. At most 5,000 cuts are kept (the strongest, in time order; `truncated: true` when the limit applies).
3. Thumbnails (180 px short edge, JPEG) are extracted by input-seeking to each point, frame-exact: every black-segment end before the end of the video, then cuts scoring at least `SCENE_THUMBNAIL_THRESHOLD`, strongest first, at most 500 in all. A point that yields no frame gets no thumbnail.
4. Publish order: `scenes/<ms>.jpg`, then `scenes.json`, then `metadata.json` with `analysis.scenes = {key, detectorVersion}`. The pointer is the commit marker.
5. **Backfill.** Mapping-cache hits are collected during the sweep, one per content ID. Afterwards, while budget remains, at most `SCENE_BACKFILL_MAX_PER_RUN` contents whose `metadata.json` exists but lacks a current `analysis.scenes` are analysed: under the per-video lease (re-checking `metadata.json` once held), from a fresh download whose SHA-256 must still equal the content ID (otherwise skipped: the next sweep transcodes the new bytes). Contents without `metadata.json` are never backfilled, nor are those longer than `MAX_SOURCE_DURATION_SECONDS` (§4.3). Failures are logged and retried on a later run.
6. A re-encode writes a fresh `metadata.json`. With `SCENE_ANALYSIS` on it regenerates the analysis, overwriting `scenes.json` and the thumbnails it names. With it off, the new `metadata.json` has no `analysis` pointer, so apps stop showing the old suggestions, whose times may not match the new encode; a backfill can analyse it again. Thumbnails the new analysis does not name stay until the content is cleaned up.
7. Bumping `SceneDetectorVersion` makes the backfill regenerate older analyses. Version 2 put times on the playback timeline; version 1 analyses used source times and are regenerated by the backfill.

---

## 6b. Frame extraction (cmd/framegrabber)

Go worker only. **Playback timeline:** a frame's playback time is its presentation time minus the stream's first decode time, which is what hls.js reports (`requestVideoFrameCallback` `mediaTime`, verified in Chromium); with x264's B-frame delay the first frame shows at about 0.067 s. Apps name a frame by `ms = floor(playback time × 1000)`, and seek to `ms + 1` ms to show it.

1. Scans `FRAME_REQUEST_PREFIX` (default `frame-requests/`) in each pair's source bucket for `<contentId>/<ms>.json` (`0 ≤ ms ≤ 172800000`, canonical digits). Malformed keys count toward the 64-entry per-pair run limit and are never deleted. The private destination checkpoint `.framegrabber.cursor.json` resumes a partial sweep after the last attempted key and resets at the end of the listing.
2. Holds `.framegrabber.lock` in the destination bucket, never the transcoder's lock, so requests are answered while a transcode runs.
3. A request is answered when `frames/<ms>.jpg` exists, or when `frames/<ms>.error.json` exists and is newer than the request object. Rewriting the request retries it: the worker deletes the stale error marker first, and apps ignore a marker older than their request.
4. Otherwise: read `master.m3u8`, pick the highest-resolution variant (then highest bandwidth), and fetch its init segment, its first segment (for the first decode time), and the segment the playlist places `ms` in plus its neighbours (B-frame delay can put a segment's last frames past the next segment's playlist start; the allowance past the playlist's end is the measured first presentation time minus first decode time, clamped to zero). The concatenation is decoded with `-copyts`, and the first frame whose presentation time is at least first decode time + `ms`/1000 is written as `frames/<ms>_thumb.jpg` (240 px short edge), then `frames/<ms>.jpg` (rendition size), the completion marker.
5. Requests that cannot succeed (no master playlist, a missing object, a time past the end, no frame decoded, a playlist reference escaping the content directory) get `frames/<ms>.error.json` (`{error, failedAt}`). Other failures are logged and retried on the next run.
6. The worker never deletes requests; the app removes each after reading its result.
7. **Re-encodes keep frames.** A re-encode (`REENCODE_BELOW_VERSION`, or the AUTO_CROP backfill of §6c) replaces the HLS tree under the same content ID and leaves `frames/` untouched: a published frame is permanent, and one cut from an earlier encode keeps being served, since it still shows that moment. The worker never commits a result from output that is being rewritten:
   - While a live per-video lease whose `purpose` is `transcode` (or empty, from an older worker) exists, a request is deferred and retried on a later run. A `scene-analysis` lease does not defer it, since the analysis leaves the HLS tree alone.
   - The output's generation (`metadata.json`'s `encoderVersion` and `encodedAt`) and the lease are checked again after extraction. If a transcode began or the generation changed, nothing is written, neither frame nor error marker, and the request is retried.
   - Deferred requests are counted as `deferred` in the run summary log.

---

## 6c. Black-bar removal (AUTO_CROP, AUTO_CROP_BACKFILL)

Go worker only. `AUTO_CROP` is `off` (default), `detect` or `on`; a pair's `autoCrop` overrides it.

1. **Measure.** ffmpeg's `cropdetect` (`limit=0.094`, per frame) runs over the source's keyframes. With fewer than 5 keyframes it runs at 8 fps over the decoded frames instead. Each frame gives the box outside which it is black, in upright decoded-frame pixels (rotation applied, before non-square pixels are stretched).
2. **Decide.** Frames with no picture (fades, black scenes) are ignored; fewer than 5 frames with a picture means no crop. The crop is the **union** of every frame's picture box, so anything that ever appears in the bars (a title, subtitles placed in the letterbox) is kept for the whole video. A side is trimmed only if its bar is at least 2% of that dimension and 8 px. Edges round outward to even pixels. A crop keeping less than 20% (or 32 px) of either dimension is discarded as a misreading.
3. **Encode** (`on` only). The crop is applied before scaling, and each rung keeps the scale it would have had for the full frame: a letterboxed 1920×1080 film becomes a 1920×804 top rung, not a 720p one. Rung names and bitrates are unchanged. Scene thumbnails are cut from the same picture; fingerprints still use the full frame.
4. **Record.** `metadata.json` gains `autoCrop` (`mode`, `detectorVersion`, `frameWidth`, `frameHeight`, `samples`, `crop`, `applied`); `ladder` holds the cropped output sizes and `source` still describes the full frame. The mapping gains `autoCropCheck` (`<mode>/<detectorVersion>`) once its content has been measured under the current mode. A byte-hash dedup mapping gets no stamp, because its content may have been encoded under another mode.
5. **Failure.** A measurement that fails is logged and the source is encoded without a crop, with no stamp, so a later backfill measures it again. It never fails the source.
6. **Backfill** (`AUTO_CROP_BACKFILL=true`). A mapping-cache hit whose `autoCropCheck` differs from the current stamp is checked during the sweep:
   - Content already encoded with a crop is stamped; it is never re-encoded to bring bars back.
   - A current measurement already in `metadata.json` is reused. Otherwise the source is downloaded to a temporary file and its keyframes decoded. A re-encode that follows downloads it again.
   - A new measurement is kept only if a HEAD afterwards still finds the mapping's ETag and size, so a source replaced meanwhile cannot lend its bars to the old content.
   - A check that cannot complete (a failed read or measurement, a replaced source, or a source over the length limit of §4.3) is logged, and the cached output is kept unstamped for a later sweep. It never counts as a failure of the source or adds to its tombstone.
   - Under `on`, content with bars is re-encoded in place under the same content ID, like a `REENCODE_BELOW_VERSION` re-encode, reusing that measurement.
   - Otherwise the measurement is written to `metadata.json` and the mapping is stamped.
   - Switching `detect` to `on` therefore re-encodes only the content `detect` found bars in, without measuring again.
7. Bumping `AutoCropDetectorVersion` makes the backfill measure everything again.

---

## 6d. Optional HLS encryption

`HLS_ENCRYPTION=off` is the default. Setting `aes-128` requires a current
KEK and id at startup. Existing cache hits retain the encryption state of
their original encode. Each new encode uses a random 16-byte data key, a
random 16-hex-character key id and an independent 16-byte IV per rendition.
After ffmpeg runs, Go applies AES-128-CBC with PKCS#7 padding separately to
each init and segment. The data key stays in process memory. Only its
AES-256-GCM envelope is uploaded. See the [wire contract](docs/INTEGRATION.md#encrypted-output-optional).

Publish the envelope before media, then the rendition playlists and the
master last. Write `metadata.json` with `encryption.method` of `NONE` or
`AES-128` and, for encrypted output, `encryption.kek` and `encryption.dk`
holding ids. Older metadata may omit this field. Frame and scene readers
use the key specified in the actual rendition playlist. A missing KEK or
failed unwrap fails the read and leaves a frame request retryable.

The [hlskeys tool](docs/HLS_ENCRYPTION.md) transforms existing media with
freshly tagged filenames under the pair lock and per-content lease. Both
encrypted worker encodes and maintenance conversions stage a pending
publish record identifying the master by SHA-256. A worker recovers pending
records before processing its source cursor, even on a cache hit. A switch
that reached the bucket finishes its metadata change. Otherwise the staged
objects are queued for retirement and a fresh generation can be attempted.
Overlapping retirements for a video keep the latest grace deadline.
The retirement queue holds old objects through that deadline and rechecks the
active tree before removing media followed by envelopes. Normal last-source
cleanup still removes the entire content prefix, including its keys.

## 6e. Seek previews (TRICKPLAY)

With `TRICKPLAY=true`, sample the lowest-resolution published rendition
before encryption. This keeps the crop, rotation and SDR conversion of
the picture the player displays. The interval is the larger of
`TRICKPLAY_INTERVAL_SECONDS` (default 2) and the duration in seconds divided
by 1,000, rounded up. The playback duration is the sum of EXTINF values
rounded to milliseconds. Upload JPEG sheets before the WebVTT track, then
the master playlist. Only a complete track gets a `metadata.json` pointer.
A rendering error is logged and the encode proceeds without previews.
The [player contract](docs/INTEGRATION.md#seek-previews) describes the files.

With `TRICKPLAY_BACKFILL=true` as well, use the scene backfill's deduplicated
mapping hits and the remaining sweep budget. Under the content lease,
recheck that metadata exists and lacks a pointer. Stream the published
rendition through the same reader as frame extraction, including decryption
when needed. Write only the sheets, VTT and updated metadata. Attempt at
most `TRICKPLAY_BACKFILL_MAX_PER_RUN` (default 5) per sweep. Log failures for
retry on a later sweep. A re-encode with previews disabled drops the
pointer. All preview files, including any unused sheets, are covered by
the usual last-reference cleanup of the content prefix.

## 7. Concurrency contract

- **At most one runner per (endpoint, dest bucket) pair** is permitted at a time, enforced by the global lock at `.transcoder.lock`.
- **Per-video leases** at `by-id/<contentId>/.processing` are redundant under the v1 single-runner global lock but are written and respected anyway. This keeps the data layout forward-compatible with a future `MAX_CONCURRENCY > 1`. The lease body's `purpose` is `transcode` (new encodes and re-encodes) or `scene-analysis` / `trickplay` (backfills); the frame worker reads it but never takes the lease (§6b).
- **Cron tick collisions are safe.** A late tick that overlaps an in-progress run sees the global lock and exits cleanly without writing anything.
- **Locks are renewed while they are held.** The transcoder and the image worker rewrite the global lock, and the transcoder its per-video lease, four times per lock TTL with `If-Match`. `startedAt` does not change; `lockTtlSeconds` grows so that the lock ends one TTL after the renewal. An encode can therefore outlast the TTL without another worker taking its lock.
- **A lost lock stops the work.** If another worker holds the lock, or it could not be renewed until a quarter of the TTL was left, the source in progress is cancelled and nothing more is written. It counts as `failed`, gets no tombstone, and is retried on a later run. Losing a pair's global lock ends that pair for the run; other pairs continue.
- **Crash recovery** is bounded by the lock TTL (default `MAX_RUNTIME × 1.5`), measured from the last renewal. After that window, the next tick reclaims the stale lock.

---

## 8. Time budgets

Four values:

| Value                 | Formula                             | Default | Purpose                                               |
| --------------------- | ----------------------------------- | ----------------------------- | ----------------------------------------------------- |
| `MAX_RUNTIME_SECONDS` | fixed default                       | 3600                          | Planned length of a run; the next two derive from it. |
| Self-imposed budget   | `MAX_RUNTIME × BUDGET_MULTIPLIER`   | 2700 (×0.75)                  | No new source is started after it.                    |
| Lock TTL              | `MAX_RUNTIME × LOCK_TTL_MULTIPLIER` | 5400 (×1.5)                   | Stale-lock cutoff for crash recovery by the next run. |
| `ENCODE_TIMEOUT_SECONDS` | fixed default                    | 21600                         | Limit on the work on one source.                      |

All must be greater than 0. A run can last up to budget + `ENCODE_TIMEOUT_SECONDS`. Where the platform stops a run after a fixed time, set both so that their sum fits.

---

## 9. ABR ladder rules

- Default ladder: 360p / 480p / 720p / 1080p, H.264 Main + AAC.
- **Short-edge rungs.** A rung's name is its short edge; its output keeps the source's display aspect ratio and orientation (no letterbox/pillarbox padding). Output sides are rounded to even numbers.
- **No upscaling.** Rungs whose short edge exceeds the source's are dropped; a source smaller than the lowest rung gets that rung at its own size.
- **Bitrate cap.** Each rung's video bitrate is `min(rung, max(200, round(1.25 × source kbps)))` when the source bitrate is known.
- If the source has no audio, audio rungs are omitted from the ffmpeg variant map (the master playlist still lists the variants without `AUDIO`).
- Codec is fixed at v1: H.264 + AAC. HEVC/AV1 are out of scope (see [FUTURE.md](./FUTURE.md)).
- **HDR → SDR.** A source whose transfer is HLG (`arib-std-b67`) or PQ (`smpte2084`) is tone-mapped to 8-bit BT.709 once, before the split, and every rendition is tagged BT.709; scene thumbnails use the same chain. `metadata.json` records `source.hdr`, `source.colorTransfer`, `source.colorPrimaries`, `source.dolbyVisionProfile` and top-level `toneMapped`. Dolby Vision profile 5 is HDR but not tone-mapped. SDR sources are encoded exactly as before.
- **Black bars** (`AUTO_CROP=on`, Go worker): rungs are chosen for the full frame, then each is cropped by the same share (§6c), so output sizes may be narrower or shorter than the rung name suggests.
- Override the ladder via the `HLS_LADDER` env var (JSON array of `{name, width, height, videoBitrateKbps, audioBitrateKbps}`). `width`/`height` are a landscape reference box; only their minimum (the short edge) selects and sizes the rung. `metadata.json`'s `ladder` records the actual output size of each rung.

---

## 10. Configuration contract

### 10.1 Priority

Bucket configuration is loaded in this priority order (first match wins):

1. `BUCKETS_CONFIG_FILE` — path to a JSON file containing an array of pair objects.
2. `BUCKETS_CONFIG` — JSON literal containing an array of pair objects.
3. `SOURCE_*` / `DEST_*` env vars — single-pair fallback.

Per-source options follow the same split: `SOURCE_PREFIX` / `SOURCE_EXCLUDE_PREFIX` in single-pair mode, `source.prefix` / `source.excludePrefix` in each pair object. The single-pair variables are not a fallback for structured pairs. `AUTO_CROP` is the exception: it is the default for every pair, and a pair's root-level `autoCrop` overrides it.

### 10.2 Credential cascade (per bucket within a pair)

1. Bucket-level `accessKeyId` / `secretAccessKey` / `region` (set on `pair.source` or `pair.dest`).
2. Pair-level `accessKeyId` / `secretAccessKey` / `region` (set at the pair root).
3. Env-level — `SOURCE_ACCESS_KEY_ID` / `SOURCE_SECRET_ACCESS_KEY` / `SOURCE_REGION` for any pair's source bucket; `DEST_*` analogously for the dest side.

A bucket with no resolved credentials at any level fails startup.

### 10.3 Overlap rejection

§1.2 rules. Reject-at-startup, no warning-mode override.

---

## 11. Determinism + idempotency

- **Content ID is deterministic** in source bytes: identical bytes → identical `sha256:<hex>` → same `by-id/` path.
- **Re-running over an unchanged source bucket is a no-op** beyond cache-check GETs (every key hits the mapping cache, step 4.2.2.1).
- **Rerunning a partially-complete prior run** is safe: in-flight per-video leases are respected; stale leases expire and are reclaimed; uploaded segments past a crash are overwritten on retry.

---

## 12. Out of scope (v1)

See [FUTURE.md](./FUTURE.md). Notable explicit non-features:

- DASH manifests (CMAF segments are DASH-compatible if added later).
- HEVC / AV1 codecs.
- Per-job retry/resume across runs.
- Web UI / status dashboard.
- Auth on playback URLs.
- Subtitles / multi-audio-track passthrough.
- Per-video config overrides.

### Analysis resource limits

Each scene or crop detection pass accepts up to 32 MiB of FFmpeg metadata.
The image border hash accepts up to 128 MiB of cropped PNM output. These
commands also have an 8 MiB limit on diagnostic output per invocation.
Crossing a limit stops that command and reports an analysis error. Partial
metadata and images are discarded. The HTTP wake server allows ten seconds
for reading a request, including any ignored body.

Video probes accept coded and display dimensions up to 8192 pixels per
side, 8192 × 4320 pixels total, and a long-to-short side ratio up to 6:1.
This includes the effect of non-square pixels. The optional second image
hash is skipped with a recorded error above 32 million source pixels.
Its ImageMagick pixel cache is limited to 256 MiB each for memory and
mapped storage and 512 MiB for disk.
