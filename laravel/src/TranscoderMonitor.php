<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;
use Closure;
use Illuminate\Contracts\Cache\LockProvider;
use Illuminate\Contracts\Cache\Repository;

/**
 * What the transcoder is doing, for an application's admin page.
 *
 * Pages use records(), which answers from the cache and never waits on storage.
 * refreshSoon() reads the buckets once the response is sent, while somebody
 * looks; refresh() does it from a schedule.
 */
class TranscoderMonitor
{
    /** However many pages ask, refreshSoon() reads storage at most this often. */
    public const FRESH_SECONDS = 15;

    /** @param array<string, mixed>|null $diskConfig the disk's entry in config/filesystems.php */
    public function __construct(
        private readonly Repository $cache,
        private readonly RecordReader $reader,
        private readonly TranscoderWaker $waker,
        private readonly ?string $disk,
        private readonly ?array $diskConfig,
        private readonly ?string $imageDisk = null,
        private readonly int $silentAfterMinutes = 60,
    ) {}

    /** Whether this site has a transcoder at all. */
    public function configured(): bool
    {
        return filled($this->disk) && $this->diskConfig !== null
            && (! array_key_exists('bucket', $this->diskConfig) || filled($this->diskConfig['bucket']));
    }

    /** The workers' files as last read. */
    public function records(): Records
    {
        $stored = $this->configured() ? $this->cache->get($this->cacheKey()) : null;

        return is_array($stored) ? Records::fromArray($stored) : new Records;
    }

    public function transcoderHealth(?Records $records = null): WorkerHealth
    {
        return $this->health(($records ?? $this->records())->transcoder);
    }

    public function imageWorkerHealth(?Records $records = null): WorkerHealth
    {
        return $this->health(($records ?? $this->records())->imageWorker);
    }

    /**
     * Read the files again after the response, for one request each
     * FRESH_SECONDS.
     *
     * @param  Closure(): list<string>  $sourceKeys  the keys of the videos without a finished stream
     */
    public function refreshSoon(Closure $sourceKeys): void
    {
        if ($this->configured() && $this->cache->add($this->cacheKey().':claimed', true, self::FRESH_SECONDS)) {
            defer(fn () => $this->refresh($sourceKeys()), 'hls-transcoder.refresh');
        }
    }

    /**
     * Read the files now. A failure is reported, and keeps what was read before.
     *
     * @param  list<string>  $sourceKeys  the keys of the videos without a finished stream
     */
    public function refresh(array $sourceKeys): void
    {
        if (! $this->configured()) {
            return;
        }
        $store = $this->cache->getStore();
        $lock = $store instanceof LockProvider ? $store->lock($this->cacheKey().':lock', RecordReader::BUDGET_SECONDS * 4) : null;
        if ($lock !== null && ! $lock->get()) {
            return;
        }
        try {
            $previous = $this->records();
            try {
                $records = $this->reader->read((string) $this->disk, $this->imageDisk, $sourceKeys, $previous, CarbonImmutable::now());
            } catch (\Throwable $e) {
                report($e);
                $records = $previous->withReadFailed();
            }
            $this->store($records);
        } finally {
            $lock?->release();
        }
    }

    /**
     * Have a failed source tried again: delete its failure record, which is what
     * makes the transcoder skip it, and wake the transcoder. Doing it twice does
     * no harm.
     *
     * @throws \Throwable when storage refuses, with nothing changed
     */
    public function retry(string $sourceKey): void
    {
        if (! $this->configured()) {
            throw new \LogicException('No HLS transcoder is configured.');
        }
        $this->reader->deleteFailure((string) $this->disk, $sourceKey);
        $this->store($this->records()->withoutFailure($sourceKey));
        $this->waker->wakeWhenDone($sourceKey);
    }

    private function health(?WorkerStatus $worker): WorkerHealth
    {
        return $worker?->health(CarbonImmutable::now(), $this->silentAfterMinutes) ?? WorkerHealth::Unknown;
    }

    private function store(Records $records): void
    {
        $this->cache->forever($this->cacheKey(), $records->toArray());
    }

    private function cacheKey(): string
    {
        return 'hls-transcoder:records:v1:'.$this->disk;
    }
}
