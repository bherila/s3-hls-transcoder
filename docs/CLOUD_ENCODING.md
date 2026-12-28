# Cloud encoding

A transcoder can send each new video to an encoder in the cloud instead of
encoding it on its own host. It is off by default. This document says how it
works and what the two sides expect of each other.
[deploy/README.md](../deploy/README.md) is the runbook for Cloudflare Containers,
AWS Lambda, AWS Batch (Fargate Spot) and Azure Spot machines.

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
   destination bucket and asks the provider to start it. The job carries the
   host's encode settings and an expiry time.
2. The encoder claims the job (`claim.json`, the same renewed lock the host uses,
   so a job that is delivered twice runs once), takes the per-video lease and
   encodes.
3. It writes `result.json`. With `HOST_WAKE_URL` set it also wakes the host.
4. The host's next pass publishes the result and deletes the job. A cron run
   stays for this, up to its budget.

`cloud-jobs/` holds source keys. Like `mappings/`, never serve it to players.

**One attempt per source version.** The host logs an error and encodes the source
itself when:

- the provider refuses the job, or no encoder takes it within 30 minutes
- the encode fails, or reaches the provider's time limit
- the encoder shows no sign of life for 10 minutes. Until then the provider may
  start the job again, as AWS Batch and Azure Batch do when they lose a Spot
  machine. The second encoder starts over
- the job expires

Only failures on the host count toward a tombstone. A 429 from the provider is
not a failure: the source waits for a later pass.

**A host that can't encode** sets `CLOUD_ENCODE_FALLBACK=none`. A failed encode
then counts toward the tombstone and is sent to the cloud again, up to
`TOMBSTONE_MAX_ATTEMPTS` times. A provider that refuses jobs or has no machine
does not count against the video, which waits. Re-encodes and backfills are
refused at startup, because they run on the host.

**The host does not encode new videos while the cloud is busy.** At
`CLOUD_ENCODE_MAX_JOBS` further videos wait (`pending` in the run summary).

If the host can't read its jobs, it skips that pair for the pass, so no video is
encoded twice.

## Host settings

| Variable | Default | |
| --- | --- | --- |
| `CLOUD_ENCODE_TARGET` | — | Where jobs go. Setting it turns cloud encoding on. Its form says what the provider is (below) |
| `CLOUD_ENCODE_MAX_JOBS` | `2` | Most unfinished jobs per destination bucket. This is the spending limit |
| `CLOUD_ENCODE_TIMEOUT_SECONDS` | `7200` | How long a job may take from its dispatch, 300 to 86400 |
| `CLOUD_ENCODE_MAX_SOURCE_BYTES` | — | Larger sources are encoded on the host. Set it below the encoder's disk or time limit, so a video that can't work is not tried |
| `CLOUD_ENCODE_FALLBACK` | `host` | `none` for a host that can't encode |

| `CLOUD_ENCODE_TARGET` | Provider | Credentials |
| --- | --- | --- |
| `https://…` (or `http` on a loopback address) | Any endpoint that takes the request below, such as the Cloudflare Worker | `CLOUD_ENCODE_TOKEN` |
| `arn:aws:lambda:<region>:<account>:function:<name>` | AWS Lambda, called directly | `CLOUD_ENCODE_ACCESS_KEY_ID`, `CLOUD_ENCODE_SECRET_ACCESS_KEY` |
| `arn:aws:batch:<region>:<account>:job-queue/<name>` | AWS Batch, called directly | The same two, and `CLOUD_ENCODE_JOB_DEFINITION` for the job definition's name |
| `https://<account>.<region>.batch.azure.com/jobs/<job>` | Azure Batch, called directly | `CLOUD_ENCODE_TENANT_ID`, `CLOUD_ENCODE_CLIENT_ID`, `CLOUD_ENCODE_CLIENT_SECRET`, and `CLOUD_ENCODE_IMAGE` for the image to run |

To turn it off, set `CLOUD_ENCODE_MAX_JOBS=0`, wait until the run summary reports
`pending: 0`, then remove `CLOUD_ENCODE_TARGET`. Jobs that are still open when it
is removed are left in the bucket.

## The dispatch request

Every provider gets the same two values. Lambda receives them as its event, AWS
Batch and Azure Batch as the container's environment, and an `https` endpoint as
this request:

```
POST <CLOUD_ENCODE_TARGET>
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
from another encoder version is refused. One program serves every provider:

- **One job** (`ENCODE_PAIR` and `ENCODE_JOB` set): encodes it and exits.
  Cloudflare Containers, AWS Batch and Azure Batch start one container per job.
- **AWS Lambda** (detected): each event is a job.
- **Server** (otherwise): `POST /encode` with the body above and
  `ENCODE_HTTP_TOKEN` as the bearer token; `GET /healthz`. One job at a time, 429
  while busy. This turns any other machine into an encoder:

  ```sh
  docker run --rm -p 8080:8080 --env-file encoder.env \
    <image> /usr/local/bin/cloudencoder
  ```

  Without `Prefer: respond-async` the response comes when the encode has ended,
  which keeps a container alive that stops with its request.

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

Stopping an encoder with SIGTERM is safe. On AWS Batch and Azure Batch it leaves the
job open and exits with status 75, so that the provider starts it again.
Elsewhere it records the interruption and the host takes over.

## Adding a provider

A provider that can be reached with one authenticated HTTP call needs a
`cloudTarget` in `core/clouddispatch.go`, which builds that call. One that can't
needs an endpoint in between that takes the dispatch request, as
`deploy/cloudflare/worker.js` does. The job, the encoder, the fallback and the
limits stay the same.
