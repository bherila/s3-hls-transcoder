# Integrating an app with s3-hls-transcoder

The contract between an application that uploads videos and the transcoder that
turns them into HLS. If you are deploying the transcoder, start with
[PLAN.md](../PLAN.md) and the per-platform READMEs; this document is for the
application on the other side of the buckets.

[SPEC.md](../SPEC.md) is the normative version of everything here.

## The shape of the arrangement

```
        your app ──uploads──▶  source bucket  ──read-only──▶  transcoder
                                                                  │
        your app ◀──reads────  destination bucket  ◀──writes──────┘
                                       │
                              players ─┘ (public URL or CDN)
```

Three rules follow from that picture, and everything else is detail:

1. **The source bucket is yours.** The transcoder only lists and reads it. It
   never writes, moves, or deletes anything there — so upload, replace, and
   delete objects however you like.
2. **The destination bucket is the transcoder's.** Read it freely; do not write
   to it. Its layout is content-addressed and reference-counted, and hand-edits
   break the bookkeeping.
3. **The two must be disjoint.** Same endpoint + bucket name with overlapping
   prefixes is rejected at startup.

## 1. Uploading a source object

Put the file anywhere in the source bucket (or under the configured
`SOURCE_PREFIX`, if the deployment restricts the scan to a subtree; see §1a).
Directory structure is up to you; it is preserved in the mapping path.

**The key must end in a recognized video extension**, matched case-insensitively
on the basename:

```
mp4  mov  mkv  webm  avi  m4v  mpg  mpeg  wmv  flv  ogv  3gp  ts  m2ts
```

Anything else is skipped silently — an extensionless key or a `.MP4.tmp`
part-file is never picked up. Upload atomically (or to a staging prefix outside
`SOURCE_PREFIX` and copy into place) so the transcoder never sees a partial
object.

A source key is used verbatim in the destination bucket's mapping path, so keys
must be unique across every source pair that shares a destination bucket. That
is the reason destination buckets have to be unique per run.

**Replacing a file:** upload over the same key. The transcoder detects the new
ETag and size and re-transcodes, then repoints the mapping. Until it does, the
mapping still resolves to the old output — see §3 for detecting that window.

## 1a. Scanning part of the bucket (`SOURCE_PREFIX`)

A deployment can limit a pair to one subtree of the source bucket with
`SOURCE_PREFIX` (single pair) or `source.prefix` (per pair in
`BUCKETS_CONFIG`). Keys outside it are never listed, read or transcoded, and
the cleanup pass ignores their mappings (§4).

**End it with a slash.** The value is matched as a plain string prefix, with no
normalization: `uploads/reviewed` also matches `uploads/reviewed-thumbnails/…`
and `uploads/reviewed-old/…`. Write `uploads/reviewed/`.

**Transcoding only vetted copies.** An app that reviews uploads before
publishing them can keep raw uploads out of the transcoder entirely. Upload
anywhere outside the prefix; once a file may be processed (accepted for review,
say), the app copies it to a key under the prefix and never changes that copy.
Set the prefix to that subtree. Then:

- An upload is never transcoded until the app copies it in, however long it
  sits in the bucket.
- The mapping is keyed by the **copy's** key (`mappings/<copy-key>.json`), so the
  app looks up that key, not the upload's.
- Withdrawing the video is deleting the copy (§4), or writing an exclusion
  marker for the copy's key (§4a) if the copy must stay.
- A copy is a new object, so it costs storage. It does not cost a second
  transcode when the same bytes were already transcoded under another key: both
  keys resolve to the same `contentId` and share one HLS tree (§2).

**Changing the prefix.** Pick the prefix before the first run if you can.
Changing it later has three effects:

1. **The scan starts over.** The saved scan position belongs to the old prefix,
   so the next pass scans the new prefix from the start. Keys whose mapping is
   still current are only checked, not transcoded again.
2. **Old mappings outside the new prefix are left behind.** Cleanup only
   considers mappings under the configured prefix. A mapping outside it is never
   removed, even if its source is deleted or excluded later.
3. **Those mappings keep their output alive.** Cleanup keeps a `by-id/` tree while
   any mapping still points at it, wherever that mapping is. If a mapping left
   outside the new prefix shares content with a copy inside it, deleting the
   copy no longer removes the output. It also stays reachable by anyone who
   already has its `hlsRoot` URL.

To narrow the prefix without leaving mappings behind, retire them first, while
the old, wider prefix is still configured and `CLEANUP_DELETED_SOURCES=true`.
Write an exclusion marker (§4a) for, or delete, every source outside the new
prefix that has a mapping, then let one cleanup pass run. A pass with
`CLEANUP_DRY_RUN=true` first shows what it will delete. Cleanup deletes those
mappings, and deletes their output too unless a mapping under the new prefix
still points at the same content. Only then set the narrower prefix. After
that, the markers for keys outside the prefix are never read again.

The image worker (§6) reads the same configuration, so its prefix and its
cleanup of `image-mappings/` follow the same rules (it keeps no shared output,
so effect 3 does not apply to it).

## 2. Resolving a playable stream

One GET answers "is this video ready, and where do I play it?":

```
GET <destination>/mappings/<source-key>.json
```

```json
{
  "sourceKey": "uploads/2026/clip.mp4",
  "sourceBucket": "my-uploads",
  "sourceEndpoint": "https://<account>.r2.cloudflarestorage.com",
  "sourceEtag": "d41d8cd98f00b204e9800998ecf8427e",
  "sourceSize": 12345678,
  "sourceLastModified": "2026-06-01T10:30:00Z",
  "contentId": "sha256:f7c3bcc0...",
  "hlsRoot": "by-id/sha256:f7c3bcc0.../master.m3u8",
  "encodedAt": "2026-06-01T10:41:02.123Z",
  "encoderVersion": "0.1.0"
}
```

Resolve the upload from the caller's authorized records first. Supply the
trusted source endpoint, bucket, exact key, unquoted ETag and byte size from
that record. Use a trusted destination base URL without a trailing slash.
This example assumes a public destination. For private playback, perform
the same checks on the server before issuing any signed access.

```js
async function playback(base, source) {
  function objectPath(key) {
    return key.split("/").map(part => {
      // URL parsers normalize dot segments even when percent-encoded.
      if (!part || part === "." || part === "..") throw new Error("Unsafe key");
      return encodeURIComponent(part);
    }).join("/");
  }

  const path = objectPath(source.key);
  const res = await fetch(`${base}/mappings/${path}.json`, { redirect: "error" });
  if (res.status === 404) return { state: "processing" };
  if (!res.ok) throw new Error("Mapping lookup failed");
  const mapping = await res.json();
  if (mapping.sourceKey !== source.key ||
      mapping.sourceBucket !== source.bucket ||
      mapping.sourceEndpoint !== source.endpoint) {
    throw new Error("Unexpected mapping");
  }
  if (!source.etag || !Number.isSafeInteger(source.size) ||
      mapping.sourceEtag !== source.etag || mapping.sourceSize !== source.size) {
    return { state: "processing" };
  }
  return { state: "ready", playbackUrl: `${base}/${objectPath(mapping.hlsRoot)}` };
}
```

Reject empty and dot segments at upload time when using this URL scheme.
For legacy keys outside that policy, use an object store client that preserves
literal key bytes and apply the same identity and version checks.

Feed `playbackUrl` to hls.js, or to a `<video src>` directly on Safari and iOS,
which play HLS natively.

**Use `hlsRoot`. Do not build the path yourself.** `by-id/<contentId>/...` is an
internal layout that leaves room for future identifier schemes; `hlsRoot` is the
part that is promised. Everything else under the destination bucket —
`fingerprints/`, `refs/`, `.transcoder.lock`, `.processing` — is transcoder
bookkeeping, not API, apart from the `errors/` and `status/` files described
below.

Two things to know about the output tree:

- The master playlist references its variants relatively (`360p/index.m3u8`), so
  the whole `by-id/<contentId>/` directory must be served from one origin.
- Content types are set on upload (`application/vnd.apple.mpegurl` for `.m3u8`,
  `video/iso.segment` for `.m4s`), so a bucket served as a static origin needs
  no extra configuration for players to accept them.

### Optional: `metadata.json`

`by-id/<contentId>/metadata.json` carries the probe result and the ladder
actually used — source width, height, duration, bitrate, and the rungs that
survived the "no upscaling" filter, each with its actual output size. Rungs keep the
source's orientation, so a portrait video's renditions are portrait. Useful for a player poster aspect ratio or a
duration badge without touching the source file. Read it through `hlsRoot`'s
directory rather than assembling the key from `contentId`.

### Optional: HDR sources (`source.hdr`, `toneMapped`)

Phones record HDR video by default (HLG, including Dolby Vision 8.4, or PQ/HDR10).
The ladder is 8-bit SDR H.264, so the transcoder tone-maps an HDR source to
BT.709 once, before the rungs are scaled, and tags every rendition BT.709. Scene
thumbnails and frames show the same tone-mapped picture. The source file itself
is untouched. `metadata.json` records what was found:

```json
"source": {
  "width": 2160, "height": 3840, "frameRate": "60/1",
  "colorTransfer": "arib-std-b67", "colorPrimaries": "bt2020",
  "hdr": true, "dolbyVisionProfile": 8
},
"toneMapped": true
```

- `source.hdr` says the original is HDR: an app can show an "HDR" badge for the
  original download. `toneMapped` says the renditions were converted to SDR.
- Dolby Vision profile 5 (no compatible base layer) is HDR but is **not**
  tone-mapped: it has `source.hdr` without `toneMapped`, and plays as before.
- The fields are absent for SDR sources and for content encoded before 0.3.0.
  `REENCODE_BELOW_VERSION=0.3.0` re-encodes only the HDR ones (PLAN.md).
- `source.width`/`height` are the original's display size and `source.frameRate`
  its rate, so "4K" (short edge ≥ 2160) and high-frame-rate badges for the
  original can be read from here, whatever the top rendition is.

### Optional: black bars removed (`autoCrop`)

With `AUTO_CROP=on` (Go worker), a video whose picture has black bars baked in
(a letterboxed film, 4:3 inside 16:9, a phone clip saved in a landscape frame)
is encoded without them. With `AUTO_CROP=detect` the bars are only measured. A
measured video's `metadata.json` says what was found:

```json
"autoCrop": {
  "mode": "on",
  "detectorVersion": 1,
  "frameWidth": 1920,
  "frameHeight": 1080,
  "samples": 240,
  "crop": { "x": 0, "y": 138, "width": 1920, "height": 804 },
  "applied": true
}
```

- `crop` is in the source's upright, decoded frame (`frameWidth`×`frameHeight`),
  or `null` when there were no bars worth removing. `applied` says whether the
  stream was encoded from it.
- **Absent** means the video was never measured (`AUTO_CROP=off`, encoded
  earlier, or the measurement failed).
- When `applied` is true, the stream's aspect ratio is the picture's, not the
  source's. `ladder` holds the real output sizes; `source.width`/`height` still
  describe the uploaded frame. Size a player or poster from `ladder`, or simply
  let the player follow the stream.
- **Images made from the source still show the bars.** A poster or thumbnail an
  app cut from the source file itself keeps them; the transcoder's own frames
  (scene thumbnails, `frames/`) come from the cropped picture. An app that wants
  matching posters can apply `crop` (scaled from `frameWidth`×`frameHeight` to
  its image) or take its poster from a `frames/` request.
- With `AUTO_CROP_BACKFILL=true`, earlier videos are checked too, and under
  `on` the ones with bars are re-encoded in place: same `contentId` and
  `hlsRoot`, new playlists and segments (see [Caching](#caching)). Mappings
  record the check as `autoCropCheck`, which apps can ignore.

### Optional: near-duplicate videos (`perceptualMatches`)

Every encode records which earlier content in the same destination looked the
same, so an app can flag a re-upload or a re-encode of a video it already has:

```json
"perceptualMatches": [
  { "contentId": "sha256:9b1f…", "similarity": 0.982 },
  { "contentId": "sha256:04ac…", "similarity": 0.951 }
]
```

- Each entry is another content ID whose MPEG-7 video signature was at least
  `PERCEPTUAL_THRESHOLD` similar at encode time (`similarity` is 0–1, three
  decimals), highest first, at most 20. The content itself is never listed.
- **Absent** means the content was encoded before the field existed (unknown).
  **`[]`** means it was checked and nothing matched. A later scene-analysis
  rewrite of `metadata.json` keeps the list.
- It only names content encoded **earlier**: an older video's list never names a
  newer one. To catch every pair, store the list with the video and check both
  directions: does this video's list name one you hold, and does any stored
  list name this video's content ID?
- **Advisory, and not scoped to an owner.** The fingerprint index spans the
  whole destination bucket, so a list can name content uploaded by anyone whose
  sources feed that bucket. Relate a match only to videos the same owner (or
  whatever your app's isolation boundary is) already holds, and never reveal
  that someone else has a similar video. The transcoder itself never reuses,
  repoints or deletes content because of a match.
- Byte-identical sources are a different, exact signal: they resolve to the
  same `contentId` (and share one HLS tree), so compare content IDs for those.

## 3. Processing, ready, and failed

The transcoder has no callback and no queue you can inspect. State is derived
from objects in the destination bucket. A Laravel application can use
[`bherila/hls-transcoder-laravel`](../laravel/README.md), which reads them:

| State          | How to detect it                                                                                                            |
| -------------- | --------------------------------------------------------------------------------------------------------------------------- |
| **processing** | `mappings/<key>.json` returns 404                                                                                           |
| **ready**      | The mapping exists and its `sourceEtag` + `sourceSize` match the source object                                              |
| **stale**      | The mapping exists but those fields differ — the file was replaced; the old output still plays until the next pass finishes |
| **failed**     | `errors/<key>.json` exists (see below)                                                                                      |

If you do not track the source ETag, treat mapping-exists as ready; you will
serve the previous rendition for one cycle after a replacement, which is
usually the desired behavior anyway.

### Failures

When the Go worker runs with error tombstones enabled (`ERROR_TOMBSTONES`,
default on), a source that fails to transcode gets:

```
GET <destination>/errors/<source-key>.json
```

```json
{
  "sourceKey": "uploads/2026/broken.mp4",
  "sourceEtag": "...",
  "sourceSize": 4096,
  "error": "ffmpeg exited with code 1: ...",
  "failedAt": "2026-06-01T10:41:02.123Z",
  "attempts": 3,
  "encoderVersion": "0.1.0"
}
```

After `TOMBSTONE_MAX_ATTEMPTS` (default 3) the file stops being retried, so a
deterministically broken upload cannot consume every run. `error` is an
operator-facing string — surface it in an admin view, not to end users, and do
not parse it. Re-uploading a fixed file under the same key changes the ETag,
which clears the block automatically.

Two limits produce such a failure for a file that is not broken. A video longer
than the deployment's `MAX_SOURCE_DURATION_SECONDS` (default six hours) is never
encoded: check the length when accepting an upload if yours can be longer. A
video that cannot be encoded within `ENCODE_TIMEOUT_SECONDS` (default six hours of
work) is given up after the same number of attempts. After raising either limit, an operator deletes
`errors/<source-key>.json` to have the file tried again.

An app can offer the same: delete the record and wake the worker, or wait for its
next pass. This needs delete permission on `errors/` only.

### Is the worker running?

The worker writes one small file about itself, for an admin view:

```
GET <destination>/status/transcoder.json     (status/imagehasher.json for the image worker)
```

```json
{
  "version": 1,
  "state": "running",
  "encoderVersion": "0.3.0",
  "updatedAt": "2026-06-01T10:41:02.123Z",
  "passStartedAt": "2026-06-01T10:38:40.004Z",
  "sweepSeconds": 900,
  "maxAttempts": 3,
  "current": {
    "sourceKey": "uploads/2026/wedding.mp4",
    "startedAt": "2026-06-01T10:38:52.310Z"
  }
}
```

- `state` is `running` during a pass and `idle` after it. While it is `running`,
  `updatedAt` moves at least once a minute; if it stops, the worker was killed.
- `sweepSeconds` is the longest wait between two passes of a long-running
  worker. An `idle` file older than that, with a few minutes to spare, means the
  worker is not running. The field is absent under cron: compare with your own
  schedule instead.
- `maxAttempts` is `TOMBSTONE_MAX_ATTEMPTS`: a failure record with that many
  `attempts` and this `encoderVersion` is not tried again. An older version's
  failure is, once.
- `current` is the source being encoded on this host, or absent. It never names a
  source encoding in the cloud, and with several bucket pairs it never names
  another pair's source.

The file is a hint and never holds up a pass: decide **ready** and **failed** from
the table above, not from it.

### How long "processing" lasts

That is a deployment property, not a contract. A cron-driven deployment
processes new uploads on its next tick — commonly 15 minutes — plus transcode
time. Deployments that need lower latency can run the worker long-lived with a
wake source, so a pass starts within seconds of an upload: either a Redis queue
the app `LPUSH`es (`REDIS_URL`), or an HTTP endpoint the app or a bucket event
notification `POST`s (`WAKE_HTTP_ADDR`), with `POLL_FALLBACK_SECONDS` as the
safety net under both. A wake is only a hint about timing — the pass that
follows is a full scan — so your app never has to guarantee delivery. See
[trigger modes](../PLAN.md#trigger-modes). Either way, plan the UI around a
"processing" state: an upload is never ready synchronously.

## 4. Deleting a video

**Delete the source object. That is the whole API.** Never delete anything in
the destination bucket by hand — outputs are shared between sources by
content-hash dedup, so deleting a `by-id/` tree can break an unrelated video
that happens to have identical bytes.

What happens next depends on the deployment:

- `CLEANUP_DELETED_SOURCES=false` (the default): nothing is removed. The mapping
  and its output stay, and continue to play if someone holds the URL.
- `CLEANUP_DELETED_SOURCES=true`: the next pass deletes the orphaned mapping, so
  your app sees a 404 and can treat the video as gone. The `by-id/` output is
  garbage-collected only when **no other mapping references it** — if two
  uploads had identical bytes, removing one leaves the output in place for the
  other.

So: after deleting the source, the mapping disappearing is the signal that
cleanup has happened, and it may lag by one cron cycle. If your app needs the
video to look gone immediately, stop serving it on your side; do not wait for
the bucket.

## 4a. Excluding a source (rejected or withdrawn uploads)

Sometimes a video has to stop being served while its upload stays in the
source bucket: a moderation workflow rejects it, say, and retention rules
forbid deleting the original. Deleting the source (§4) is not an option, so the
app writes an **exclusion marker** next to it instead. The deployment enables
this by setting `SOURCE_EXCLUDE_PREFIX` (single pair) or `source.excludePrefix`
(per pair in `BUCKETS_CONFIG`); with neither set, markers mean nothing.

**The marker.** With an exclude prefix of `excluded/`, the source
`uploads/2026/clip.mp4` is excluded by this object in the **source** bucket:

```
excluded/uploads/2026/clip.mp4.json
{ "reason": "rejected by moderation", "excludedAt": "2026-12-01T10:41:02Z" }
```

The key is what counts: `<excludePrefix><sourceKey>.json`, with the source key
verbatim. The body is ignored, so record whatever your app finds useful. The
prefix is normalized to one trailing slash, so `excluded`, `/excluded` and
`excluded/` all mean `excluded/`. The transcoder only lists markers; it never
writes or deletes them, so the app needs write access to the source bucket
only, which it already has (rule 1). It never needs to write to the
destination bucket.

**Timing.** Markers are read once at the start of each pass. A marker takes
effect on the next pass, not on one already running: a pass that has already
started may still transcode the source. If the video must look gone at once,
stop serving it on your side as well.

**What happens.** From that pass on, the source is skipped entirely: no
download, no transcode, no mapping, no error tombstone. Beyond that it depends
on cleanup, exactly as for a deleted source:

- `CLEANUP_DELETED_SOURCES=false`: the existing mapping and output stay where
  they are, and keep playing for anyone who has the URL. The source is just
  never processed again, even if it is replaced.
- `CLEANUP_DELETED_SOURCES=true`: the pass treats the source as deleted. Its
  mapping is removed (your app sees a 404), and its `by-id/` output is
  garbage-collected only if **no other live source** maps to the same content.
  If another upload had identical bytes, that upload keeps playing. With
  `CLEANUP_DRY_RUN=true` the pass only logs what it would delete.

**Undoing it.** Delete the marker. On the next pass the source is an ordinary
upload again: it keeps its mapping if cleanup never removed it, or is
reprocessed (sharing existing output when its bytes match, otherwise
transcoded) if cleanup did.

**Fail closed.** If the transcoder cannot list the exclude prefix (a permission
or network error), it skips that pair for the pass: nothing is processed and
nothing is cleaned up, so a withdrawn video is never re-encoded or counted as
live by mistake. The error appears in the worker's logs, and the next pass
tries again. Grant the transcoder's source credentials list access to the
exclude prefix as well as to the scanned prefix.

**Protect the marker prefix.** Give only the trusted moderation application
permission to create or delete markers. Limit uploader credentials and signed
uploads to a separate prefix such as `videos/`. The worker cannot verify IAM
policies. Startup rejects any overlap with a scanned prefix on the same bucket,
including whole-bucket scans and other pairs. S3 compares raw key prefixes.

Before migrating, pause cleanup, verify existing markers against trusted
moderation records, and inventory the affected source keys and mappings.
Move uploads under a dedicated prefix if necessary. Update marker keys and
verify retained outputs before enabling cleanup again.

## 5. Serving the destination bucket

### CORS

Browser playback with hls.js (Chrome, Firefox, Edge) requires CORS on the
destination bucket or its CDN. Safari's native HLS does not, but the same
configuration is harmless. Both fetch byte ranges, so `Range` must be allowed
and the range response headers exposed:

```json
[
  {
    "AllowedOrigins": ["https://app.example.com"],
    "AllowedMethods": ["GET", "HEAD"],
    "AllowedHeaders": ["Range", "If-None-Match", "If-Modified-Since"],
    "ExposeHeaders": ["Content-Length", "Content-Range", "Content-Type", "ETag", "Accept-Ranges"],
    "MaxAgeSeconds": 3600
  }
]
```

Apply with `aws s3api put-bucket-cors --bucket <dest> --cors-configuration file://cors.json`,
or in the R2 dashboard under the bucket's CORS policy. List every origin that
embeds the player, including preview deployments; `"*"` works for fully public
content.

### Caching

The two prefixes want opposite policies:

| Keys                                   | Cache                                                                                                                                                                        |
| -------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `by-id/` media (`*.m4s`, `init_*.mp4`) | Long and immutable. Names are unique to each encode (encoder version + random generation), so the bytes at a key never change.                                               |
| `by-id/` `*.m3u8`, `metadata.json`     | Short, or revalidated. Rewritten when an output is re-encoded in place (`REENCODE_BELOW_VERSION`, `AUTO_CROP_BACKFILL`); new media is uploaded first and `master.m3u8` last. |
| `mappings/`                            | Short, or revalidated. A mapping is rewritten when a source is replaced or re-transcoded.                                                                                    |

Don't serve anything else. `cloud-jobs/` ([cloud encoding](./CLOUD_ENCODING.md))
and `status/` name source keys, and the lock and failure records are the
transcoder's own.

A CDN in front of `by-id/` is worth having: segment requests dominate, and they
are perfectly cacheable. A re-encode in place never overwrites media, so a client
holding an old playlist keeps playing the old segments, which stay in the tree.

### Access

Nothing in the output is access-controlled — v1 assumes a destination bucket
that is public, or private and fronted by something of yours that issues signed
URLs. If you sign them, sign the whole `by-id/<contentId>/` prefix, not just the
master playlist, or the variant playlists and segments will 403.

## Encrypted output (optional)

**Deploy the consuming app first.** [Vora #397](https://github.com/bherila/vora/issues/397)
adds key delivery to its existing HLS proxies. Keep encryption off for a
pair until every player has key support. Plain playlists stay unchanged.

A rendition declares its key before the init map. The IV covers the init
section and each whole media object in that rendition.

```m3u8
#EXT-X-KEY:METHOD=AES-128,URI="keys/<dkId>.key",IV=0x<32 hex digits>
#EXT-X-MAP:URI="init_<tag>.mp4"
```

Rewrite the relative URI through the same authenticated proxy as the
manifest. `<dkId>` is exactly 16 lowercase hex characters. The `.key`
path is virtual. For each authorized request, read the private envelope
`by-id/<contentId>/keys/<dkId>.json` relative to the content root.

```json
{"v":1,"alg":"A256GCM","kek":"<id>","nonce":"<base64>","ct":"<base64>"}
```

Use the named 32-byte KEK and AES-256-GCM with the decoded 12-byte nonce.
The decoded `ct` contains the encrypted 16-byte data key followed by its
16-byte tag. The associated data is the UTF-8 encoding of
`<contentId>|<dkId>`, including the `sha256:` scheme. Reject unknown keys,
bad tags and malformed inputs. Never serve or presign envelope JSON.
Return the 16 unwrapped bytes as `application/octet-stream` with
`Cache-Control: private, no-store`. Keep key material out of logs and
cache only wrapped data. Recheck permissions on every key request.

Bucket readers can still see playlists, metadata, stills, scene images and
fingerprints. Source files remain unchanged. Authorized viewers can save
video. A compromised worker or application host can decrypt output.
See [rollout, rotation and recovery](HLS_ENCRYPTION.md).

## 6. Images (`cmd/imagehasher`)

The sibling worker follows the same shape for images: point it at an image
bucket and it writes `image-mappings/<source-key>.json` with a `pdqHash` field
for near-duplicate detection. It computes hashes only — every duplicate decision
stays in your app. See the [repository README](../README.md#workers).

### Optional: solid borders (`border`)

The worker also measures a flat-colour border around the picture (a screen capture of a letterboxed video, a photo
matted in white, a picture pasted onto a canvas) and records it in the mapping.
This is on by default; `IMAGE_BORDER_DETECTION=false` turns it off. It needs
ImageMagick, which `Dockerfile.imagehasher` installs: without it, the default
turns itself off with a warning at startup, and an explicit
`IMAGE_BORDER_DETECTION=true` stops the worker instead.

```json
"border": {
  "detectorVersion": 1,
  "width": 1920,
  "height": 1080,
  "crop": { "x": 0, "y": 138, "width": 1920, "height": 804 },
  "pdqHash": "f8f8f0f0e0e0c0c08080000011112222333344445555666677778888999900aa",
  "quality": 100
}
```

- `width`×`height` is the image **upright**, with its EXIF orientation applied,
  as a browser shows it. `crop` is the picture inside the border in those
  pixels, or `null` when there is no border worth removing.
- The worker never changes an image. To crop, show the image inside a box with
  the crop's aspect ratio and offset it by `x`,`y` (scaled from
  `width`×`height` to the size you draw it at), or crop when you make a
  thumbnail. Keep the original for downloads.
- `pdqHash` and `quality` (inside `border`) are the PDQ hash of the picture
  inside the border, the `crop`, hashed exactly as the top-level `pdqHash` is
  (in the orientation the file stores, as the PDQ tool decodes it). A
  letterboxed screen capture hashes differently from the same picture without
  its bars; compare this hash too to find it. Present only when `crop` is set
  (a `crop` without either field is from an earlier version, not yet reached
  again by the sweep). `pdqError` instead means the cropped picture could not be hashed; the
  image's own hash is unaffected.
- **Absent** means the image was not measured (detection off, or hashed before
  it was turned on and not yet reached). `error` (with `crop: null`) means it
  could not be decoded for measuring; its hash is unaffected.
- Detection is conservative. A border must be one flat colour, on two opposite
  sides (top and bottom, or left and right) in the same colour, and must end
  at a sharp edge. So a sky, a wall or a subject on a plain backdrop is left
  alone, and one-sided margins are not removed.
- Turning it on (or upgrading to a version where it is on by default) also
  measures images hashed earlier, as the sweep meets them:
  each is downloaded once more and its mapping rewritten with `border` added;
  `pdqHash` and `hashedAt` are kept. Likewise, upgrading to a version that
  hashes the picture inside a border downloads once more only the images
  already measured with a `crop`, to add `border.pdqHash`. Mappings are
  rewritten again only when the source changes or `detectorVersion` is raised;
  a recorded `error` or `pdqError` is not retried before then.

## 7. Scene analysis and frame extraction

> **Status: implemented in the Go workers.** Scene analysis runs in
> `cmd/transcoder` ([SPEC.md §6a](../SPEC.md#6a-scene-analysis-scene_analysis-scene_backfill))
> and frame extraction in `cmd/framegrabber`
> ([SPEC.md §6b](../SPEC.md#6b-frame-extraction-cmdframegrabber)). Both are opt-in: a
> deployment that does not enable them sees no change in behavior or output,
> apart from `metadata.json` gaining `source.frameRate`. The first consumer's
> design is vora's `docs/media/video-annotations.md`.

Two additions help an app annotate long videos: **scene analysis**, which
suggests chapter starts, and **frame extraction**, which produces an exact still
of one frame on request. Both write into the content's own `by-id/<contentId>/`
directory, so the cleanup pass removes them with the rest of the output and
identical sources share them.

Find both through `hlsRoot`'s directory, as with `metadata.json`. The paths
below are relative to that directory.

**Times.** Both features name a frame by `ms`, the floor of its **playback
time** in milliseconds. A frame's playback time is its presentation time minus
the stream's first decode time: exactly what hls.js reports as the
`requestVideoFrameCallback` `mediaTime` (checked in Chromium). With x264's
B-frame delay, the first frame shows at about 0.067 s, not 0. To show the frame
named `ms`, seek to `ms + 1` milliseconds; seeking to `ms` itself can land just
before the frame starts.

### Scene analysis (`cmd/transcoder`)

Enabled with `SCENE_ANALYSIS=true`. After fingerprinting, the transcoder makes
one extra decode pass over the local source at 180 px short edge, running
ffmpeg's `scdet` (hard cuts) and `blackdetect` (black gaps) filters. On
camcorder tapes, every recording stop and start is a hard cut.

It writes, in this order:

1. `scenes/<ms>.jpg`: a 180 px short-edge JPEG (about 8 KB) of the first frame
   after each cut scoring at least `SCENE_THUMBNAIL_THRESHOLD`, and of the first
   frame after each black segment;
2. `scenes.json`;
3. `metadata.json`, last, with a pointer to the analysis. The pointer is the
   commit marker: if it is present, everything it names exists.

```json
{
  "schema": 1,
  "contentId": "sha256:f7c3bcc0...",
  "detector": {
    "name": "ffmpeg-scdet",
    "version": 2,
    "threshold": 8,
    "thumbnailThreshold": 12,
    "analysisShortEdge": 180
  },
  "generatedAt": "2026-12-01T10:41:02.123Z",
  "durationMs": 3712400,
  "cuts": [{ "ms": 754287, "score": 41.2, "thumbnail": "scenes/754287.jpg" }],
  "blackSegments": [{ "startMs": 1203100, "endMs": 1205000, "thumbnail": "scenes/1205000.jpg" }],
  "truncated": false
}
```

- `cuts` holds every cut scoring at least `threshold` (0–100), sorted by `ms`.
  Cuts less than 500 ms apart merge into the strongest one, because tape noise
  produces bursts. Choosing which cuts to show, and how far apart, is the app's
  job; the low threshold leaves room to tune that without re-analysis.
- `thumbnail` is present only for cuts that got one.
- Bounds: at most 5,000 cuts and 500 thumbnails per content. `truncated` is
  true if the cuts limit was hit; the strongest are kept.
- Times are on the playback timeline above: the worker measures the published
  stream's lead (first presentation minus first decode time, on the top
  rendition) and adds it to the source times it detects. A cut's `ms` names
  the first frame of the new shot.

`metadata.json` gains:

```json
{
  "source": { "frameRate": "30000/1001" },
  "analysis": { "scenes": { "key": "scenes.json", "detectorVersion": 2 } }
}
```

`source.frameRate` is the probed average frame rate as a rational. It is written
for every new encode, with or without scene analysis, so players can step one
frame at a time.

**Backfill.** Content transcoded before analysis was enabled is a mapping-cache
hit and would never be revisited. With `SCENE_BACKFILL=true`, a cache hit whose
`metadata.json` lacks `analysis.scenes`, or has an older `detectorVersion`, is
analysed in place:

- under the per-video lease, so it never races a re-encode;
- from a fresh download of the source, whose SHA-256 must still match the
  content ID (a replaced source is skipped; the next sweep transcodes it);
- at most `SCENE_BACKFILL_MAX_PER_RUN` contents per run (default 5), after every
  pair's sweep, so it uses only budget left after new and changed sources;
- once per content ID, however many sources map to it.

Content without a `metadata.json` (encoded before it existed) is never
backfilled. Re-encoding content with analysis enabled regenerates its scene
files. Analysis runs after the video is published: if it fails, the failure is
logged, the video stays playable without suggestions, and a backfill can retry
it later. Once runs log `scenesBackfilled: 0`, turn the backfill off: while it
is on, every run reads each cached content's `metadata.json`.

| Variable                     | Default | Meaning                                |
| ---------------------------- | ------- | -------------------------------------- |
| `SCENE_ANALYSIS`             | `false` | Analyse scenes for new encodes         |
| `SCENE_THRESHOLD`            | `8`     | Lowest `scdet` score recorded as a cut |
| `SCENE_THUMBNAIL_THRESHOLD`  | `12`    | Lowest score that gets a thumbnail     |
| `SCENE_BACKFILL`             | `false` | Analyse previously encoded content     |
| `SCENE_BACKFILL_MAX_PER_RUN` | `5`     | Backfill contents per run              |

### Seek previews

With `TRICKPLAY=true`, look for this optional field in `metadata.json`.
Without it, use the normal controls and skip all preview requests.

```json
{
  "trickplay": {
    "vtt": "trickplay/thumbnails.vtt",
    "interval": 2,
    "tileWidth": 160,
    "tileHeight": 90
  }
}
```

Resolve the VTT relative to `by-id/<contentId>/`. The track covers the
rendition from zero to its final millisecond with at most 1,000 cues.
Each payload names a JPEG relative to the VTT and a rectangle in pixels.
For example, the second cue of a landscape clip might be

```text
00:00:02.000 --> 00:00:04.000
sprite-0.jpg#xywh=160,0,160,90
```

Sheets start at index 0 and contain 10 columns by 10 rows, filled left
to right. Tiles fit within 160 × 320 pixels with even dimensions. The
metadata interval is in seconds. The last cue may be shorter.

Treat both track and sprites as private media. Like scene thumbnails,
they are **unencrypted even on AES-128 outputs**. Apply the same access
checks as playback. Resolve rewritten sprite links through your playback
proxy and keep the `#xywh` fragment. Revalidate preview files on re-encode.
Existing videos can get previews without a re-encode by also setting
`TRICKPLAY_BACKFILL=true`. Check `trickplayBackfilled` and errors in
worker logs, then disable the backfill when complete to avoid extra reads.

### Frame extraction (`cmd/framegrabber`)

A sibling worker, set up like `cmd/imagehasher`, that extracts one exact frame
on request. It holds its own lock (`.framegrabber.lock`), not the transcoder's,
so a request never waits behind a long transcode.

**Request.** The app writes an object to its **source** bucket, which it owns
(rule 1):

```
frame-requests/<contentId>/<ms>.json
{ "contentId": "sha256:f7c3bcc0...", "ms": 754287, "requestedAt": "2026-12-01T10:41:02Z" }
```

The key is authoritative; the body is informational. The prefix is
`FRAME_REQUEST_PREFIX` (default `frame-requests/`). The transcoder ignores these
objects, because they do not have a video extension. Wake the worker with
`POST /wake` on `FRAMEGRABBER_WAKE_HTTP_ADDR` (authenticated by
`WAKE_HTTP_TOKEN`), or let it poll.

Give only the trusted application write access to the request prefix. Authorize
the content and enforce per-user quotas before writing a request. The worker
cannot identify users from the source listing. The application owns cleanup of
answered requests and retention rules for generated images and errors.

Each run considers up to 64 source entries per pair, including malformed names
and cached answers. The private destination object `.framegrabber.cursor.json`
tracks the last attempted key under the worker lock. The next listing uses S3
`StartAfter`. At the end of a sweep the cursor resets, so earlier additions and
deferred work are eligible again. Schedule recurring runs to drain a backlog.
Keep the cursor outside any public access policy.

**Processing.** For each request whose frame does not exist yet, the worker:

1. reads the master playlist (missing content is reported as an error, not
   retried) and picks the highest-resolution variant;
2. fetches the init segment, the first segment (for the first decode time),
   and the segments around `ms`;
3. writes the first frame whose presentation time is at least the first decode
   time plus `ms`, which is the frame a player shows at `ms + 1` milliseconds.

The worker needs ffmpeg 5.1 or later (`-fps_mode`), as the Docker image ships.

It reads only the HLS output, never the source, so the frame is exactly what
players showed. It writes, in this order:

- `frames/<ms>_thumb.jpg`: 240 px short edge;
- `frames/<ms>.jpg`: full rendition resolution; its existence marks completion.

When the request cannot succeed (no such content, a time past the end, no
frame decoded) it writes `frames/<ms>.error.json` (`{ "error", "failedAt" }`).
Other failures are retried on the next run. Requests are idempotent: an
existing `frames/<ms>.jpg` makes one a no-op, and so does an error marker newer
than the request. To retry after an error, write the request again.

**The app's side.** Poll for `frames/<ms>.jpg` or `frames/<ms>.error.json`.
An error marker older than your current request belongs to an earlier attempt:
ignore it (the worker deletes it when it retries). After seeing a frame or a
current error, delete the request object; the worker never modifies the
source bucket. A lifecycle rule on the request prefix is a sensible backstop.

**Re-encodes.** Treat a published `frames/<ms>.jpg` as permanent. Re-encoding
content (`REENCODE_BELOW_VERSION`) keeps its frames: one cut from the earlier
encode still shows that moment and keeps being served. The worker never cuts a
frame from output that is being rewritten. It waits until the transcode
finishes, and discards a result if the output changed while it was being cut,
so a request can take longer while its content is re-encoded, but never yields
a frame from a half-written tree. Scene analysis is redone by a re-encode when
it is enabled; otherwise `metadata.json` loses its `analysis` pointer until a
backfill adds it again.
Content can be cleaned up while a frame is being extracted; the stray frame
objects that leaves behind are caught by the defensive sweep planned in
[FUTURE.md](../FUTURE.md#garbage-collection-of-unreferenced-by-id-directories).

### Access

Frames and scene files sit inside `by-id/<contentId>/`. If your app signs that
whole prefix for players (§5), every viewer can also fetch them. Serve them
through your own access checks instead, and restrict player signing to
playlists and media segments, if frames must follow per-item visibility.

### Acceptance checks

The Go tests transcode generated 29.97 fps clips with the production encoder
settings:

- a clip whose luma encodes each frame's number, to check that a request for
  a frame's `ms` returns that frame, including on both sides of a segment
  boundary and the very last frame;
- a clip with hard cuts and a black gap at known frames, to check that each
  cut is found and that requesting a cut's `ms` returns the first frame of the
  new shot (and one frame earlier, the old shot).

The timing rule itself was checked in Chromium with hls.js: frames shown at the
`mediaTime` reported for 24 seeks, across segment boundaries and for a source
with a 1.5 s start offset, matched the frames the worker returned for those
times. Native Safari HLS has not been checked yet.

## Checklist

- [ ] Source keys end in a supported video extension, and uploads are atomic.
- [ ] Source keys are unique across all pairs sharing a destination bucket.
- [ ] The app reads `mappings/<source-key>.json` and plays `hlsRoot`; it never
      builds `by-id/` paths itself.
- [ ] The UI has a "processing" state, and does not expect a synchronous result.
- [ ] Replacement is detected via `sourceEtag`/`sourceSize` if serving the
      previous rendition for a cycle is not acceptable.
- [ ] Deletion is done by deleting the source object, never destination objects.
- [ ] A video that must stay in the source bucket but stop being served gets an
      exclusion marker (`<excludePrefix><sourceKey>.json`), if the deployment
      sets an exclude prefix.
- [ ] A `SOURCE_PREFIX` ends in `/`. If it is ever narrowed, the mappings
      outside the new prefix are retired first (§1a).
- [ ] `errors/<source-key>.json` is surfaced somewhere an operator will see it.
- [ ] The destination bucket has CORS for the player origins, and cache headers
      that distinguish `by-id/` from `mappings/`.
