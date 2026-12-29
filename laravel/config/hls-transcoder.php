<?php

return [

    /*
     * The disk of the transcoder's destination bucket. Empty: this site has no
     * transcoder. The application's key needs to list the bucket, and to delete
     * below errors/ for "try again".
     */
    'disk' => env('HLS_TRANSCODER_DISK', 'hls'),

    /*
     * The disk of the image worker's destination bucket (cmd/imagehasher), or
     * null without one.
     */
    'image_disk' => env('HLS_TRANSCODER_IMAGE_DISK'),

    /*
     * How long a worker started by cron may be silent before it counts as
     * stopped. One that keeps running says itself how long it waits.
     */
    'silent_after_minutes' => (int) env('HLS_TRANSCODER_SILENT_AFTER_MINUTES', 60),

    /*
     * How to wake the transcoder, over HTTP, Redis or neither. A wake is only a
     * hint: the transcoder also looks for new videos on its own schedule.
     */
    'wake' => [
        // The worker's POST /wake address (WAKE_HTTP_ADDR), and WAKE_HTTP_TOKEN.
        'url' => env('HLS_TRANSCODER_WAKE_URL'),
        'token' => env('HLS_TRANSCODER_WAKE_TOKEN'),

        // A Redis connection without a key prefix, and TRANSCODE_QUEUE.
        'redis_connection' => env('HLS_TRANSCODER_WAKE_REDIS_CONNECTION'),
        'redis_queue' => env('HLS_TRANSCODER_WAKE_REDIS_QUEUE', 'transcode:requests'),
    ],

];
