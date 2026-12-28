<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/**
 * Values from a worker's JSON. Another program wrote it, so nothing in it is
 * taken at its word: what does not fit becomes null.
 *
 * @internal
 */
final class Json
{
    private const MAX_KEY_BYTES = 1024;

    /** @return array<array-key, mixed>|null */
    public static function decode(string $body): ?array
    {
        $decoded = json_decode($body, true);

        return is_array($decoded) ? $decoded : null;
    }

    public static function positive(mixed $value): ?int
    {
        return is_int($value) && $value > 0 && $value < 100_000_000 ? $value : null;
    }

    public static function text(mixed $value, int $characters): string
    {
        return is_string($value) ? mb_substr(mb_scrub($value), 0, $characters) : '';
    }

    public static function key(mixed $value): ?string
    {
        return is_string($value) && $value !== '' && strlen($value) <= self::MAX_KEY_BYTES ? $value : null;
    }

    public static function time(mixed $value): ?CarbonImmutable
    {
        // An RFC 3339 time, so that no word such as "tomorrow" is one.
        if (! is_string($value) || strlen($value) > 40 || preg_match('/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/', $value) !== 1) {
            return null;
        }
        try {
            return CarbonImmutable::parse($value)->utc();
        } catch (\Throwable) {
            return null;
        }
    }
}
