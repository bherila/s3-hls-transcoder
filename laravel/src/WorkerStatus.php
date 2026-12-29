<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/** status/<worker>.json: what a worker says about itself. */
final readonly class WorkerStatus
{
    /** Silence allowed on top of the wait a worker announced. During a pass it reports every minute. */
    private const GRACE_SECONDS = 300;

    public function __construct(
        /** In the middle of a pass, rather than between two. */
        public bool $running,
        public CarbonImmutable $updatedAt,
        public string $encoderVersion = '',
        /** The longest wait between two passes, or null under cron. */
        public ?int $sweepSeconds = null,
        /** How often a source may fail before it is left alone. */
        public ?int $maxAttempts = null,
        /** The source being encoded on the worker's own host. */
        public ?string $currentKey = null,
        public ?CarbonImmutable $currentSince = null,
    ) {}

    /** @param array<array-key, mixed>|null $record */
    public static function fromRecord(?array $record): ?self
    {
        $updatedAt = Json::time($record['updatedAt'] ?? null);
        if ($updatedAt === null) {
            return null;
        }
        $current = is_array($record['current'] ?? null) ? $record['current'] : [];

        return new self(
            running: ($record['state'] ?? null) === 'running',
            updatedAt: $updatedAt,
            encoderVersion: Json::text($record['encoderVersion'] ?? null, 40),
            sweepSeconds: Json::positive($record['sweepSeconds'] ?? null),
            maxAttempts: Json::positive($record['maxAttempts'] ?? null),
            currentKey: Json::key($current['sourceKey'] ?? null),
            currentSince: Json::time($current['startedAt'] ?? null),
        );
    }

    /** @param int $silentAfterMinutes for a worker under cron, which cannot say how long it waits */
    public function health(CarbonImmutable $now, int $silentAfterMinutes): WorkerHealth
    {
        $allowed = match (true) {
            $this->running => self::GRACE_SECONDS,
            $this->sweepSeconds !== null => $this->sweepSeconds + self::GRACE_SECONDS,
            default => max(1, $silentAfterMinutes) * 60,
        };

        return $this->updatedAt->addSeconds($allowed)->lessThan($now) ? WorkerHealth::Stopped : WorkerHealth::Working;
    }

    /** @return array<string, mixed> the record, for a cache that holds no objects */
    public function toRecord(): array
    {
        return [
            'state' => $this->running ? 'running' : 'idle',
            'updatedAt' => $this->updatedAt->toIso8601String(),
            'encoderVersion' => $this->encoderVersion,
            'sweepSeconds' => $this->sweepSeconds,
            'maxAttempts' => $this->maxAttempts,
            'current' => $this->currentKey === null ? null : ['sourceKey' => $this->currentKey, 'startedAt' => $this->currentSince?->toIso8601String()],
        ];
    }
}
