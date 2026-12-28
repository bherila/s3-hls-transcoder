# hls-transcoder-laravel

For a Laravel application whose videos are encoded by
[s3-hls-transcoder](https://github.com/bherila/s3-hls-transcoder): see whether the transcoder runs,
where each video is and why one failed, have a failed one tried again, and wake the transcoder.

It has no pages, tables or routes. Which videos there are, who may see them and how they look is
the application's. It reads the files described in
[docs/INTEGRATION.md §3](https://github.com/bherila/s3-hls-transcoder/blob/main/docs/INTEGRATION.md#3-processing-ready-and-failed).

## Install

```bash
composer require bherila/hls-transcoder-laravel
```

It needs a disk in `config/filesystems.php` for the transcoder's **destination** bucket, named `hls`
unless `HLS_TRANSCODER_DISK` says otherwise. That disk's key needs to read and list the bucket, and
to delete below `errors/` for "try again".

| Setting | For |
| --- | --- |
| `HLS_TRANSCODER_DISK` | The disk. Without one, or with an empty bucket, `configured()` is false and nothing is read |
| `HLS_TRANSCODER_IMAGE_DISK` | The image worker's destination bucket, if there is one |
| `HLS_TRANSCODER_SILENT_AFTER_MINUTES` | Under cron only: how long the transcoder may be silent (60) |
| `HLS_TRANSCODER_WAKE_URL`, `_TOKEN` | To wake it over HTTP (its `WAKE_HTTP_ADDR` and `WAKE_HTTP_TOKEN`) |
| `HLS_TRANSCODER_WAKE_REDIS_CONNECTION`, `_QUEUE` | To wake it over Redis: a connection without a key prefix, and its `TRANSCODE_QUEUE` |

To change more, publish the file: `php artisan vendor:publish --tag=hls-transcoder-config`.

## Use

```php
use BWH\HlsTranscoder\TranscoderMonitor;

public function status(TranscoderMonitor $transcoder): JsonResponse
{
    $videos = Video::query()->whereNull('hls_content_id')->get();

    $records = $transcoder->records();                       // from the cache, never from storage
    $transcoder->refreshSoon(fn () => $videos->pluck('path')->all()); // after the response

    return response()->json([
        'transcoder' => $transcoder->transcoderHealth($records)->value,   // working, stopped, unknown
        'read_at' => $records->readAt,
        'videos' => $videos->map(function (Video $video) use ($records) {
            $status = $records->source($video->path, now()->toImmutable());

            return ['id' => $video->id, 'state' => $status->state->value, 'reason' => $status->failure?->reason()->value];
        }),
    ]);
}
```

- **A page polls; storage is read at most every 15 seconds**, for all pages together and after the
  response is sent. For a count in a menu, call `refresh($sourceKeys)` from the schedule too.
- **Pass the keys of unfinished videos only.** Failure records of other sources are not read.
- **`source()` answers for a video without a stream.** Whether one is finished is still the
  application's to look up, in `mappings/<key>.json`.
- **`$records->readFailed`** says that the bucket could not be read, and that the rest is from
  the read before. Show it: old records look like current ones.
- **`retry($sourceKey)`** deletes the failure record and wakes the transcoder. It throws when
  storage refuses. Check first that the user may do this, and log it.
- **`$status->failure->message`** is ffmpeg's. Show it to administrators only.
- **Never serve `status/`, `errors/` or `cloud-jobs/`** to a player: they name source keys.

`TranscoderWaker::wakeWhenDone()` belongs after an upload. It waits for the transaction and the
response, and never throws.

## Release

One `vX.Y.Z` tag releases the workers' Docker image and this package together, so the package's version
is also the oldest worker version whose files it was tested with. Packagist publishes any such tag.
