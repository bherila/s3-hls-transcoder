<?php

namespace BWH\HlsTranscoder;

/**
 * What a failure most likely means, for an explanation in the application's own
 * words. A guess: show the transcoder's message to administrators with it.
 */
enum FailureReason: string
{
    /** The file was cut off, usually during its upload. */
    case Incomplete = 'incomplete';

    case NoVideo = 'no_video';

    /** Longer than the transcoder's MAX_SOURCE_DURATION_SECONDS. */
    case TooLong = 'too_long';

    /** Not finished within the transcoder's ENCODE_TIMEOUT_SECONDS. */
    case TooSlow = 'too_slow';

    /** Damaged, or a format the transcoder does not know. */
    case Unreadable = 'unreadable';

    case Unknown = 'unknown';

    public static function fromMessage(string $message): self
    {
        return match (true) {
            str_contains($message, 'MAX_SOURCE_DURATION_SECONDS') => self::TooLong,
            str_contains($message, 'ENCODE_TIMEOUT_SECONDS') => self::TooSlow,
            str_contains($message, 'no video stream') => self::NoVideo,
            preg_match('/moov atom not found|end of file|partial file/i', $message) === 1 => self::Incomplete,
            preg_match('/unsupported video|invalid data found/i', $message) === 1 => self::Unreadable,
            default => self::Unknown,
        };
    }
}
