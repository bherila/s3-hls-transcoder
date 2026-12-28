<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/** errors/<source-key>.json: that a source failed. */
final readonly class Failure
{
    private const MAX_MESSAGE_CHARACTERS = 2000;

    /** The transcoder's own default (TOMBSTONE_MAX_ATTEMPTS), for when it does not say. */
    private const DEFAULT_MAX_ATTEMPTS = 3;

    public function __construct(
        public int $attempts,
        /** ffmpeg's words, or the transcoder's. For administrators only. */
        public string $message = '',
        public ?CarbonImmutable $failedAt = null,
        public string $encoderVersion = '',
        /** Changes whenever the record does, so an unchanged one is not read again. */
        public string $stamp = '',
    ) {}

    /** @param array<array-key, mixed>|null $record */
    public static function fromRecord(?array $record, string $stamp = ''): ?self
    {
        return $record === null ? null : new self(
            attempts: Json::positive($record['attempts'] ?? null) ?? 1,
            message: Json::text($record['error'] ?? null, self::MAX_MESSAGE_CHARACTERS),
            failedAt: Json::time($record['failedAt'] ?? null),
            encoderVersion: Json::text($record['encoderVersion'] ?? null, 40),
            stamp: $stamp,
        );
    }

    public function reason(): FailureReason
    {
        return FailureReason::fromMessage($this->message);
    }

    /**
     * Whether the transcoder has given the source up. A newer transcoder tries
     * again what an older one gave up.
     */
    public function isFinal(?WorkerStatus $transcoder): bool
    {
        return $this->attempts >= ($transcoder->maxAttempts ?? self::DEFAULT_MAX_ATTEMPTS)
            && ($transcoder === null || $transcoder->encoderVersion === '' || $transcoder->encoderVersion === $this->encoderVersion);
    }

    /** @return array<string, mixed> */
    public function toRecord(): array
    {
        return [
            'attempts' => $this->attempts,
            'error' => $this->message,
            'failedAt' => $this->failedAt?->toIso8601String(),
            'encoderVersion' => $this->encoderVersion,
        ];
    }
}
