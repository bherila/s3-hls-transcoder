# Cloud encoding

A transcoder can send each new video to an encoder in the cloud instead of
encoding it on its own host. It is off by default. Nothing in this repository
deploys anything: this document says what the two sides expect of each other,
so that any provider that can run the container image can be used.

## How the work is split

| The host (`cmd/transcoder`) | The encoder (`cmd/cloudencoder`) |
| --- | --- |
| Scans the source bucket, holds the lock | Encodes the one source it is told to |
| Decides what is sent to the cloud | Uploads segments, playlists, previews, scene analysis and the fingerprint |
| Publishes: `master.m3u8`, `metadata.json`, the fingerprint index, references, the mapping | Never writes any of those |
| Tombstones, cleanup, re-encodes and backfills | |

An encoder's upload is invisible until the host writes `master.m3u8` and the
mapping. The host checks first that the source still exists, unchanged and not
excluded, and that every uploaded file is still there.

Re-encodes (`REENCODE_BELOW_VERSION`, `AUTO_CROP_BACKFILL`) and backfills always
run on the host.

## A job

1. A pass finds a new source, writes `cloud-jobs/<id>/job.json` to the
   destination bucket and calls the dispatch URL. The job carries the host's
   encode settings and an expiry time.
2. The encoder claims the job (`claim.json`, a conditional write, so a job that
   is delivered twice runs once), takes the per-video lease and encodes.
3. It writes `result.json`. With `HOST_WAKE_URL` set it also wakes the host.
4. The host's next pass publishes the result and deletes the job.

`cloud-jobs/` holds source keys. Like `mappings/`, never serve it to players.

**One attempt per source version.** If the dispatch is refused, the encode fails,
the encoder is killed or the job expires, the host logs an error and encodes the
source itself. Only failures on the host count toward a tombstone. A dispatch
answered with 429 is not a failure: the source waits for a later pass.

**The host does not encode new videos while the cloud is busy.** At
`CLOUD_ENCODE_MAX_JOBS` further videos wait (`pending` in the run summary).

If the host can't read its jobs, it skips that pair for the pass, so no video is
encoded twice.

## Host settings

| Variable | Default | |
| --- | --- | --- |
| `CLOUD_ENCODE_URL` | — | Dispatch URL. Setting it turns cloud encoding on. `https`, or `http` on a loopback address |
| `CLOUD_ENCODE_TOKEN` | — | Required. Sent as `Authorization: Bearer` |
| `CLOUD_ENCODE_MAX_JOBS` | `2` | Most unfinished jobs per destination bucket. This is the spending limit |
| `CLOUD_ENCODE_TIMEOUT_SECONDS` | `7200` | How long a job may take from its dispatch, 300 to 86400. Keep it within the provider's own limit |

Run the host as a daemon (`POLL_FALLBACK_SECONDS`, and a wake source if it can
be reached). A finished job is published by the next pass, so a cron host adds up
to one interval to every video.

To turn it off, set `CLOUD_ENCODE_MAX_JOBS=0`, wait until the run summary reports
`pending: 0`, then remove `CLOUD_ENCODE_URL`. Jobs that are still open when the
URL is removed are left in the bucket.

## The dispatch request

```
POST <CLOUD_ENCODE_URL>
Authorization: Bearer <CLOUD_ENCODE_TOKEN>
Prefer: respond-async

{"pair": "my-app", "job": "0123456789abcdef0123456789abcdef"}
```

Answer 2xx within 30 seconds, once the job is accepted. Any other answer sends
the video to the host, except 429. Redirects are not followed. The request names
no bucket and carries no storage credential.

`pair` is the pair's `name`, or `pair-0`, `pair-1` and so on. The encoder looks
the pair up in its own configuration, so give pairs names if the two
configurations list them in a different order.

## The encoder

It is in the transcoder image. Run the same image version on both sides: a job
from another encoder version is refused.

```sh
docker run --rm -p 8080:8080 --env-file encoder.env \
  --entrypoint /sbin/tini <image> -- /usr/local/bin/cloudencoder
```

- **Server** (no arguments): `POST /encode` with the body above and
  `ENCODE_HTTP_TOKEN` as the bearer token; `GET /healthz`. One job at a time, 429
  while busy. The response comes when the encode has ended, which keeps a
  container or function alive that stops with its request. With
  `Prefer: respond-async` it answers 202 at once.
- **Task** (`--pair NAME --job ID`): encodes one job and exits, for providers that
  start a container per task.

| Variable | Default | |
| --- | --- | --- |
| Buckets | — | The host's `BUCKETS_CONFIG` or `SOURCE_*` / `DEST_*`, and `HLS_ENCRYPTION`, `HLS_KEK_ID`, `HLS_KEK` if it encrypts |
| `ENCODE_HTTP_ADDR` | `:8080` | |
| `ENCODE_HTTP_TOKEN` | — | Required by the server |
| `HOST_WAKE_URL`, `HOST_WAKE_TOKEN` | — | Optional: the host's `POST /wake` and its `WAKE_HTTP_TOKEN` |

All other encode settings come with the job. If the encoder's source bucket or
encryption key differs from the host's, it refuses the job.

Give it its own credentials: read on the source bucket, read, write and delete on
the destination bucket. Its disk must hold the source plus its output.

A provider needs a small front between the two: it receives the dispatch request,
answers at once, starts an encoder and forwards the body to `POST /encode`
without the `Prefer` header (or passes the two values to a task). Stopping an
encoder with SIGTERM is safe. It records the interruption and the host takes over.
