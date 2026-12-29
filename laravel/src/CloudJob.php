<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/** cloud-jobs/<id>/: that a source is being encoded in a cloud. */
final readonly class CloudJob
{
    public function __construct(
        public string $sourceKey,
        public ?CarbonImmutable $dispatchedAt = null,
        /** When a machine took it. */
        public ?CarbonImmutable $claimedAt = null,
        /** When that machine counts as gone, unless it extends this. */
        public ?CarbonImmutable $claimEndsAt = null,
        public bool $finished = false,
    ) {}

    /**
     * @param  array<array-key, mixed>|null  $job  job.json
     * @param  array<array-key, mixed>|null  $claim  claim.json
     */
    public static function fromRecords(?array $job, ?array $claim, bool $finished): ?self
    {
        $sourceKey = Json::key($job['sourceKey'] ?? null);
        // A job that is kept with hostOnly set says that the cloud gave the source up.
        if ($sourceKey === null || Json::text($job['hostOnly'] ?? null, 10) !== '') {
            return null;
        }
        $claimedAt = Json::time($claim['startedAt'] ?? null);
        $ttl = $claim['lockTtlSeconds'] ?? null;

        return new self(
            sourceKey: $sourceKey,
            dispatchedAt: Json::time($job['dispatchedAt'] ?? null),
            claimedAt: $claimedAt,
            // The machine raises lockTtlSeconds while it works, counted from startedAt.
            claimEndsAt: is_int($ttl) || is_float($ttl) ? $claimedAt?->addSeconds((int) min(max($ttl, 0), 10_000_000)) : null,
            finished: $finished,
        );
    }

    public function state(CarbonImmutable $now): SourceState
    {
        return match (true) {
            $this->finished => SourceState::CloudFinishing,
            $this->claimedAt === null => SourceState::CloudWaiting,
            $this->claimEndsAt?->lessThan($now) === true => SourceState::CloudInterrupted,
            default => SourceState::CloudEncoding,
        };
    }

    public function since(): ?CarbonImmutable
    {
        return $this->claimedAt ?? $this->dispatchedAt;
    }

    /** @return array<string, mixed> */
    public function toArray(): array
    {
        return [
            'source_key' => $this->sourceKey,
            'dispatched_at' => $this->dispatchedAt?->toIso8601String(),
            'claimed_at' => $this->claimedAt?->toIso8601String(),
            'claim_ends_at' => $this->claimEndsAt?->toIso8601String(),
            'finished' => $this->finished,
        ];
    }

    /** @param array<array-key, mixed> $data */
    public static function fromArray(array $data): ?self
    {
        $sourceKey = Json::key($data['source_key'] ?? null);

        return $sourceKey === null ? null : new self(
            $sourceKey,
            Json::time($data['dispatched_at'] ?? null),
            Json::time($data['claimed_at'] ?? null),
            Json::time($data['claim_ends_at'] ?? null),
            ($data['finished'] ?? null) === true,
        );
    }
}
