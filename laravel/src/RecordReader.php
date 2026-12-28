<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;
use Illuminate\Contracts\Filesystem\Factory;
use Illuminate\Filesystem\FilesystemAdapter;
use League\Flysystem\FileAttributes;
use League\Flysystem\FilesystemOperator;

/**
 * Reads the workers' files from their destination buckets. Bounded in objects,
 * bytes and time, because it runs inside an application.
 *
 * It uses the disk's driver, which throws, whatever the disk's own `throw`
 * says: a bucket that cannot be read must not look like one without failures.
 */
class RecordReader
{
    /** Start no new read after this long. */
    public const BUDGET_SECONDS = 15;

    /** Failure records listed: videos deleted since keep theirs. */
    private const MAX_LISTED = 5000;

    /** Failure records read at once. The next read goes on from there. */
    private const MAX_FAILURES_READ = 100;

    private const MAX_CLOUD_JOBS = 50;

    /** A larger object is not one of these records. */
    private const MAX_RECORD_BYTES = 65_536;

    public function __construct(private readonly Factory $disks) {}

    /**
     * @param  list<string>  $sourceKeys  the sources whose failures matter
     * @param  Records  $previous  the last read, so that unchanged failures are not read again
     *
     * @throws \Throwable when a bucket cannot be read
     */
    public function read(string $disk, ?string $imageDisk, array $sourceKeys, Records $previous, CarbonImmutable $now): Records
    {
        $deadline = microtime(true) + self::BUDGET_SECONDS;
        $files = $this->driver($disk);

        return new Records(
            readAt: $now,
            transcoder: $this->worker($files, 'transcoder'),
            imageWorker: $imageDisk === null ? null : $this->worker($this->driver($imageDisk), 'imagehasher'),
            failures: $this->failures($files, $sourceKeys, $previous->failures, $deadline),
            cloudJobs: $this->cloudJobs($files, $deadline),
        );
    }

    /** @throws \Throwable when the record cannot be deleted */
    public function deleteFailure(string $disk, string $sourceKey): void
    {
        $this->driver($disk)->delete(self::failureKey($sourceKey));
    }

    private static function failureKey(string $sourceKey): string
    {
        return "errors/{$sourceKey}.json";
    }

    private function driver(string $disk): FilesystemOperator
    {
        $adapter = $this->disks->disk($disk);
        if (! $adapter instanceof FilesystemAdapter) {
            throw new \RuntimeException("Disk [{$disk}] cannot be listed.");
        }

        return $adapter->getDriver();
    }

    private function worker(FilesystemOperator $files, string $name): ?WorkerStatus
    {
        foreach ($this->list($files, 'status', 10) as $object) {
            if ($object->path() === "status/{$name}.json" && self::isRecord($object)) {
                return WorkerStatus::fromRecord(Json::decode($files->read($object->path())));
            }
        }

        return null;
    }

    /**
     * @param  list<string>  $sourceKeys
     * @param  array<array-key, Failure>  $known
     * @return array<array-key, Failure>
     */
    private function failures(FilesystemOperator $files, array $sourceKeys, array $known, float $deadline): array
    {
        if ($sourceKeys === []) {
            return [];
        }
        $wanted = [];
        foreach ($sourceKeys as $sourceKey) {
            $wanted[self::failureKey($sourceKey)] = $sourceKey;
        }

        $failures = [];
        $read = 0;
        foreach ($this->list($files, 'errors', self::MAX_LISTED) as $object) {
            $sourceKey = $wanted[$object->path()] ?? null;
            if ($sourceKey === null || ! self::isRecord($object)) {
                continue;
            }
            // The transcoder replaces a record at every failure.
            $stamp = $object->lastModified().':'.$object->fileSize();
            $before = $known[$sourceKey] ?? null;
            $mayRead = $read < self::MAX_FAILURES_READ && microtime(true) < $deadline;
            if ($before !== null && ($before->stamp === $stamp || ! $mayRead)) {
                $failures[$sourceKey] = $before;
            } elseif ($mayRead) {
                $read++;
                $failures[$sourceKey] = Failure::fromRecord(Json::decode($files->read($object->path())), $stamp);
            }
        }

        return array_filter($failures);
    }

    /** @return array<array-key, CloudJob> */
    private function cloudJobs(FilesystemOperator $files, float $deadline): array
    {
        $found = [];
        // Up to four files each.
        foreach ($this->list($files, 'cloud-jobs', self::MAX_CLOUD_JOBS * 4) as $object) {
            if (preg_match('#^cloud-jobs/([0-9a-f]{32})/(job|claim|upload|result)\.json$#', $object->path(), $match) === 1) {
                $found[$match[1]][$match[2]] = $object;
            }
        }

        $jobs = [];
        foreach ($found as $job) {
            if (! isset($job['job']) || ! self::isRecord($job['job']) || microtime(true) >= $deadline) {
                continue;
            }
            $claim = ! isset($job['result']) && isset($job['claim']) && self::isRecord($job['claim'])
                ? Json::decode($files->read($job['claim']->path())) : null;
            $read = CloudJob::fromRecords(Json::decode($files->read($job['job']->path())), $claim, isset($job['result']));
            if ($read !== null) {
                $jobs[$read->sourceKey] = $read;
            }
        }

        return $jobs;
    }

    /** @return \Generator<int, FileAttributes> */
    private function list(FilesystemOperator $files, string $folder, int $limit): \Generator
    {
        foreach ($files->listContents($folder, true) as $item) {
            if ($item instanceof FileAttributes) {
                if ($limit-- <= 0) {
                    return;
                }
                yield $item;
            }
        }
    }

    private static function isRecord(FileAttributes $object): bool
    {
        return ($object->fileSize() ?? 0) <= self::MAX_RECORD_BYTES;
    }
}
