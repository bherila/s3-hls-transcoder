---
name: configure-transcoder
description: Set up or change a running s3-hls-transcoder worker - choose buckets and keys, add an application to an existing worker, set the prefix, cleanup, polling or wake-up, and check that videos come out. Use when the user asks to install, configure, deploy or troubleshoot the transcoder, or to add HLS streaming to an application that already uploads videos to a bucket. Not for changing the transcoder's code.
---

# Configure an s3-hls-transcoder worker

Paths are relative to this repository's root. `.env.sample` lists the settings, `PLAN.md` has the
table of defaults, and `docs/MULTI_TENANT.md` covers one worker for several applications. This skill
gives the order, the choices to put to the user, and the checks.

## Rules

- **Look for a worker first.** If one runs already, add a bucket pair to it. A second worker is safe
  for the data (buckets are locked) but doubles the CPU, memory and disk used.
- **Ask before changing a live worker**: say what changes, which applications it touches and how to
  undo it. Keep the old configuration and image tag until the new one has been checked.
- **Never read a secret into the conversation.** Do not print the pairs file or the container's
  environment (`docker inspect` shows it). Let the user enter keys. To look at a pairs file safely:

  ```bash
  jq '[.[] | {name, source: .source.bucket, prefix: .source.prefix, dest: .dest.bucket}]' buckets.json
  ```

- Never commit a pairs file, a key, a bucket name or a host. Keep the pairs file at mode 0600 and
  mount it read-only.
- Do not write to or tidy an output bucket by hand. Its files refer to each other.

## 1. Learn what the application needs

Read the application's own guide if it has one; SVC's is `docs/runbooks/request-file-video.md` in
[bherila/svc](https://github.com/bherila/svc). Otherwise read `docs/INTEGRATION.md` and ask:

- the bucket and prefix its videos are under. End the prefix with a slash: `videos` also matches
  `videos-old/`. Settle it before the first run, because changing it later leaves old output behind;
- whether its object keys end in a video extension. Any other key is skipped without a message;
- whether a deleted video must lose its stream. If so, `CLEANUP_DELETED_SOURCES=true`, off by default;
- whether it can serve HLS keys. If not, encryption must be off for it;
- how long a new video may wait.

## 2. Buckets and keys

- The output bucket is separate, private, and used by one pair only. Startup refuses an output bucket
  that is also a source.
- The source key needs list and read. The output key needs list, read, write and delete.
- The application gets its own key that can only read the output bucket.
- A browser that fetches segments from the output bucket needs a CORS policy there for the
  application's address.

## 3. Configuration

One application: `SOURCE_*` and `DEST_*`. More than one, or likely to become so: a JSON file named by
`BUCKETS_CONFIG_FILE`, which wins over both.

```json
[
  {
    "name": "app-one",
    "hlsEncryption": "off",
    "source": {
      "bucket": "app-one-uploads",
      "endpoint": "https://s3.example.test",
      "region": "auto",
      "prefix": "videos/",
      "accessKeyId": "...",
      "secretAccessKey": "..."
    },
    "dest": {
      "bucket": "app-one-hls",
      "endpoint": "https://s3.example.test",
      "region": "auto",
      "accessKeyId": "...",
      "secretAccessKey": "..."
    }
  }
]
```

- Give every bucket its own keys. A missing key falls back to the pair's and then to the
  environment's, which may belong to another application.
- `region`: `auto` on R2. On Garage, its configured `s3_region`.
- **Per pair:** `prefix`, `excludePrefix`, `autoCrop` and the `hls...` encryption settings.
  **For the whole worker:** everything else, `CLEANUP_DELETED_SOURCES`, `HLS_LADDER` and
  `ERROR_TOMBSTONES` included.
- Turning cleanup on for one application turns it on for all of them. On a worker that serves others,
  run once with `CLEANUP_DRY_RUN=true` as well, read what it would delete, and show the user.
- `ERROR_TOMBSTONES` is on by default. Leave it on: applications read those files to say that a
  video cannot be played.

When it runs:

| Wanted | Setting |
| --- | --- |
| One pass, then exit (cron) | none of the settings below |
| Every N seconds | `POLL_FALLBACK_SECONDS=N` |
| Soon after an upload | `WAKE_HTTP_ADDR` with `WAKE_HTTP_TOKEN`, or `REDIS_URL`; polling stays as the backstop |

Bind the wake address to a private interface. `MAX_RUNTIME_SECONDS` × `BUDGET_MULTIPLIER` (3600 ×
0.75 by default) only limits when a run starts another video; one already being encoded is finished.
`ENCODE_TIMEOUT_SECONDS` (21600, six hours) limits one video. It must be longer than the slowest one
takes, or that video is given up after three attempts.

`MAX_SOURCE_DURATION_SECONDS` (21600, six hours) is the longest video accepted, for the whole worker.
Ask the user how long their videos get. Raise it only together with `ENCODE_TIMEOUT_SECONDS`; `0` removes
it, which suits only a bucket where every uploader is trusted. Outputs that already exist are kept.

`REENCODE_BELOW_VERSION` and `AUTO_CROP_BACKFILL` download every older original once to check it, and
again to re-encode it. On a large bucket, tell the user before turning either on.

## 4. Start it

Use the published image at a tag that has been tested, with limits. The worker encodes one video at
a time, and needs free disk for the largest original and its output.

```sh
docker run -d --name transcoder --restart unless-stopped --cpus=2 --memory=4g \
  --mount type=bind,src=/etc/transcoder/buckets.json,dst=/run/secrets/buckets.json,readonly \
  -e BUCKETS_CONFIG_FILE=/run/secrets/buckets.json \
  -e POLL_FALLBACK_SECONDS=300 \
  -e CLEANUP_DELETED_SOURCES=true \
  ghcr.io/bherila/s3-hls-transcoder:YOUR_TESTED_TAG
```

Settings are read at startup only, so restart after a change. Give it time to put its locks back:
`docker stop --time 30`. The first pass visits every video under the prefix, which can take long on
a bucket that is already full: tell the user before starting.

## 5. Check it

1. The log says `transcoder starting` with the number of pairs expected. `config error:` instead means
   that it did not start, and names the setting.
2. `starting pair` appears for every application, and no `failed to acquire pair lock`,
   `source scan failed` or `configuration warning`.
3. Upload one short video through the application. The log goes `downloading`, `transcoding`,
   `transcode complete`, and `mappings/<object key>.json` appears in the output bucket.
4. It plays, and seeks, in the application itself. A stream that only plays by hand proves less.
5. If cleanup is on, delete that video and see its mapping gone after the next pass.
6. On a shared worker, the other applications still get their turn and still play.

| What is seen | Look at |
| --- | --- |
| A video is never picked up | Its prefix, its extension, then whether an error file exists |
| `errors/<object key>.json` in the output bucket | Its `error`. After three attempts it is left alone until the file changes |
| An `error` naming `MAX_SOURCE_DURATION_SECONDS` | The video is longer than the limit. Raise it, restart, and delete that error file |
| An `error` naming `ENCODE_TIMEOUT_SECONDS` | The video did not finish in that time: raise it or the CPU limit, then delete that error file |
| `skipping tombstoned source` | The same |
| A one-shot run exits with 1 | At least one video failed; the others may be fine |
| It is transcoded but does not play | The application's access, the output bucket's CORS, encryption |
| Deleted videos still play | `CLEANUP_DELETED_SOURCES`, or `CLEANUP_DRY_RUN` left on |

## When done

Tell the user what was changed and where, which checks passed, which were not run, and how to go
back. Name the settings that apply to other applications too.
