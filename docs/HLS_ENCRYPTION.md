# HLS encryption operations

Use the worker image's `/usr/local/bin/hlskeys` entrypoint or build it
with `go build ./cmd/hlskeys`. Run from the transcoder host between passes
or a maintenance VM with a token scoped to the destination. The tool reads
the usual [pair configuration](MULTI_TENANT.md). Keep the source bucket
name and endpoint for overlap checks. Source credentials and ffmpeg are
unnecessary. Revoke temporary access after the operation.

Store KEKs only on trusted application and worker hosts in secret storage.
Never put secrets in buckets, terminal transcripts, tickets or commits.
`hlskeys generate` prints a new id and key, so direct its output into
protected secret storage with command tracing disabled.

## Controls

- Select one pair with `--pair NAME` or `--tenant NAME`. Omitting the selector
  visits all configured pairs. Repeat `--content-id sha256:...` for named
  outputs. `--limit N` caps outputs visited per pair. Zero visits all.
- `--concurrency` selects 1–64 parallel media transfers (default 4).
  `--max-bandwidth` is an aggregate media budget in bytes per second
  (default 0 for unlimited). Allow short bursts up to a worker batch.
- `status` counts plain and encrypted outputs by KEK in metadata. `check`
  unwraps every retained envelope, including keys for old playlists.
  `verify` decrypts each rendition's init and first segment, checking
  `ftyp` and `moof`. All three are read-only. Review the JSON summary and
  nonzero exit status for failures.
- Run writes with `--dry-run` first. A dry run only inspects, without even
  taking locks. Actual writes take `.transcoder.lock` and a content lease.
  Resume with the same arguments after interruption. Whole-bucket writes
  checkpoint successful outputs and reset at EOF. Named writes check the
  current generation on retry. A single output must fit in the configured
  runtime, including transfers at the chosen bandwidth.
- Transformations download and upload media without encoding. Set `--grace`
  longer than application caches, signed URL lifetimes and open playback
  sessions. Default 2h. Vora normally signs segments for 30 minutes.
  Old plaintext remains readable during this interval and may remain in
  provider object history or backups. The next worker pass with unwrap
  keys configured or the next write pass drains expired retirements.

## Enable one pair

1. Generate a KEK. Configure its id (1–16 lowercase letters or digits)
   and base64-encoded 32 bytes as the pair's `HLS_KEK_ID` and `HLS_KEK`.
   Keep `HLS_ENCRYPTION=off`. Configure the application's unwrap set
   with the same id and key. Deploy the consuming application first.
2. Run `hlskeys check --pair demo --keks "$APP_UNWRAP_SET"` and Vora's
   `php artisan media:hls-keys:check`. Use a trusted, isolated shell for
   this override because arguments may be visible to local processes.
3. Set `HLS_ENCRYPTION=aes-128` for the pair. Upload a new test video and
   verify playback on desktop Chromium, native iOS Safari and Android
   Chrome, including a share link. Check application key fetch errors.
4. Run the following pilot. Verify those outputs in Vora with
   `php artisan media:hls-encryption:verify` and play them.

   ```sh
   hlskeys encrypt-existing --pair demo --dry-run
   hlskeys encrypt-existing --pair demo --limit 5
   hlskeys verify --pair demo --limit 5
   ```

5. Run `hlskeys encrypt-existing --pair demo --max-bandwidth 20000000`.
   Repeat after any deadline exit. Run `hlskeys status --pair demo` until
   the plain count reaches zero. After grace and a worker sweep verify
   that old plaintext objects have gone. Check for key errors throughout.

## Rotate the wrapping key

1. Generate a new KEK and add it to the application's unwrap set. Deploy.
2. Switch worker `HLS_KEK_ID` and `HLS_KEK` to the new values. Put the old
   key in the workers' additional `HLS_KEKS` set, formatted as comma-separated
   `id:base64` entries with unique ids. Omit the current key from that list.
3. Run `hlskeys rewrap --pair demo --from old --to new`. This rewrites
   envelopes and encryption metadata only. Retry with identical arguments.
4. Check `hlskeys status --pair demo` and run `hlskeys check --pair demo
   --keks "$APP_SET_WITHOUT_OLD"`. Allow cached wrapped JSON to expire,
   then repeat the app check. Remove the old key only after all checks pass.

## Compromise and rollback

For a KEK compromise rotate the wrapping key immediately. For an exposed
data key run `hlskeys reencrypt --pair demo --content-id "$CONTENT_ID"
--rotation incident1`. Reuse the same label for retries and a fresh label
for each later incident. The default label is `default`. If both keys leaked,
rotate the KEK first and reencrypt all affected outputs. Copies already
downloaded with their keys cannot be recalled.

To roll back, pause new encodes, run `hlskeys decrypt --pair demo`, confirm
every output is plain, then set `HLS_ENCRYPTION=off`. Keep key serving and
worker unwrap keys available through grace and the final retirement sweep.
