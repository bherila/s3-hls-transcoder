<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/** What the workers' files said when they were last read. */
final readonly class Records
{
    /**
     * @param  array<array-key, Failure>  $failures  by source key
     * @param  array<array-key, CloudJob>  $cloudJobs  by source key
     */
    public function __construct(
        /** Null until the files were read once. */
        public ?CarbonImmutable $readAt = null,
        /** The last read failed: everything else is from the one before it. */
        public bool $readFailed = false,
        public ?WorkerStatus $transcoder = null,
        public ?WorkerStatus $imageWorker = null,
        public array $failures = [],
        public array $cloudJobs = [],
    ) {}

    /** Where a source is that the application knows has no finished stream yet. */
    public function source(string $sourceKey, CarbonImmutable $now): SourceStatus
    {
        $failure = $this->failures[$sourceKey] ?? null;
        $worker = $this->transcoder;
        // The wait of a cron worker does not matter here: only a running pass names a source.
        if ($worker !== null && $worker->running && $worker->currentKey === $sourceKey && $worker->health($now, 1) === WorkerHealth::Working) {
            return new SourceStatus(SourceState::Encoding, $worker->currentSince, $failure);
        }
        $job = $this->cloudJobs[$sourceKey] ?? null;
        if ($job !== null) {
            return new SourceStatus($job->state($now), $job->since(), $failure);
        }

        return new SourceStatus(match (true) {
            $failure === null => SourceState::Waiting,
            $failure->isFinal($worker) => SourceState::Failed,
            default => SourceState::Retrying,
        }, null, $failure);
    }

    public function withoutFailure(string $sourceKey): self
    {
        return clone($this, ['failures' => array_diff_key($this->failures, [$sourceKey => true])]);
    }

    public function withReadFailed(): self
    {
        return clone($this, ['readFailed' => true]);
    }

    /** @return array<string, mixed> plain values, for a cache that holds no objects */
    public function toArray(): array
    {
        return [
            'read_at' => $this->readAt?->toIso8601String(),
            'read_failed' => $this->readFailed,
            'transcoder' => $this->transcoder?->toRecord(),
            'image_worker' => $this->imageWorker?->toRecord(),
            'failures' => array_map(static fn (Failure $failure): array => [$failure->toRecord(), $failure->stamp], $this->failures),
            'cloud_jobs' => array_values(array_map(static fn (CloudJob $job): array => $job->toArray(), $this->cloudJobs)),
        ];
    }

    /** @param array<array-key, mixed> $data */
    public static function fromArray(array $data): self
    {
        $failures = [];
        foreach (is_array($data['failures'] ?? null) ? $data['failures'] : [] as $sourceKey => $stored) {
            if (is_array($stored) && is_array($stored[0] ?? null) && is_string($stored[1] ?? null)) {
                $failures[$sourceKey] = Failure::fromRecord($stored[0], $stored[1]);
            }
        }
        $jobs = [];
        foreach (is_array($data['cloud_jobs'] ?? null) ? $data['cloud_jobs'] : [] as $stored) {
            $job = is_array($stored) ? CloudJob::fromArray($stored) : null;
            if ($job !== null) {
                $jobs[$job->sourceKey] = $job;
            }
        }

        return new self(
            Json::time($data['read_at'] ?? null),
            ($data['read_failed'] ?? null) === true,
            WorkerStatus::fromRecord(is_array($data['transcoder'] ?? null) ? $data['transcoder'] : null),
            WorkerStatus::fromRecord(is_array($data['image_worker'] ?? null) ? $data['image_worker'] : null),
            array_filter($failures),
            $jobs,
        );
    }
}
