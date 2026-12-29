<?php

namespace BWH\HlsTranscoder\Tests;

use BWH\HlsTranscoder\SourceState;
use BWH\HlsTranscoder\TranscoderMonitor;
use BWH\HlsTranscoder\WorkerHealth;
use Illuminate\Contracts\Filesystem\Filesystem;
use Illuminate\Filesystem\FilesystemAdapter;
use Illuminate\Support\Defer\DeferredCallbackCollection;
use Illuminate\Support\Facades\Exceptions;
use Illuminate\Support\Facades\Http;
use Illuminate\Support\Facades\Storage;
use League\Flysystem\Filesystem as Flysystem;
use League\Flysystem\Local\LocalFilesystemAdapter;
use League\Flysystem\UnableToDeleteFile;
use League\Flysystem\UnableToReadFile;

class TranscoderMonitorTest extends TestCase
{
    private Filesystem $files;

    protected function setUp(): void
    {
        parent::setUp();
        $this->travelTo('2026-06-01 10:00:10');
        $this->files = Storage::fake('hls');
        config(['filesystems.disks.hls.bucket' => 'example-hls']);
    }

    private function monitor(): TranscoderMonitor
    {
        return $this->app->make(TranscoderMonitor::class);
    }

    /** @param array<string, mixed> $changes */
    private function putRecord(string $path, string $fixture, array $changes = []): void
    {
        $this->files->put($path, (string) json_encode(self::fixture($fixture, $changes)));
    }

    private function state(string $sourceKey = self::SOURCE): SourceState
    {
        return $this->monitor()->records()->source($sourceKey, now()->toImmutable())->state;
    }

    private function runDeferred(): void
    {
        $this->app->make(DeferredCallbackCollection::class)->invoke();
    }

    /** A disk whose files can be listed but not read or deleted, and that says nothing of it (`throw` is false). */
    private function refuse(): void
    {
        $root = $this->files->path('');
        $adapter = new class($root) extends LocalFilesystemAdapter
        {
            public function read(string $path): string
            {
                throw UnableToReadFile::fromLocation($path, 'Access denied');
            }

            public function delete(string $path): void
            {
                throw UnableToDeleteFile::atLocation($path, 'Access denied');
            }
        };
        Storage::set('hls', new FilesystemAdapter(new Flysystem($adapter), $adapter, ['throw' => false]));
    }

    public function test_it_reads_the_workers_files(): void
    {
        config(['hls-transcoder.image_disk' => 'images', 'filesystems.disks.images' => ['driver' => 's3', 'bucket' => 'images']]);
        Storage::fake('images')->put('status/imagehasher.json', (string) json_encode(self::fixture('status-idle-cron')));
        $this->putRecord('status/transcoder.json', 'status-running', ['current' => null]);
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure');
        $this->putRecord('errors/deleted.mp4.json', 'failure');
        $this->putRecord(self::JOB.'/job.json', 'cloud-job', ['sourceKey' => 'cloud.mp4']);
        $this->putRecord(self::JOB.'/claim.json', 'cloud-claim');
        $this->assertSame(WorkerHealth::Unknown, $this->monitor()->transcoderHealth());

        $this->monitor()->refresh([self::SOURCE, 'cloud.mp4', 'new.mp4']);

        $records = $this->monitor()->records();
        $this->assertSame([WorkerHealth::Working, WorkerHealth::Working], [$this->monitor()->transcoderHealth(), $this->monitor()->imageWorkerHealth()]);
        $this->assertSame([SourceState::Failed, SourceState::CloudEncoding, SourceState::Waiting], [$this->state(), $this->state('cloud.mp4'), $this->state('new.mp4')]);
        $this->assertSame([self::SOURCE], array_keys($records->failures));
        $this->assertTrue($records->readAt->equalTo(now()));

        $this->putRecord(self::JOB.'/result.json', 'cloud-job');
        $this->monitor()->refresh(['cloud.mp4']);
        $this->assertSame(SourceState::CloudFinishing, $this->state('cloud.mp4'));
    }

    public function test_malformed_and_oversized_files_are_ignored(): void
    {
        $this->files->put('status/transcoder.json', '{"updatedAt": "tomorrow", "current": "x"}');
        $this->files->put('errors/'.self::SOURCE.'.json', 'not json');
        $this->files->put('errors/large.mp4.json', '{"error":"'.str_repeat('x', 70_000).'"}');
        $this->files->put(self::JOB.'/job.json', '[]');
        $this->files->put('cloud-jobs/other/job.json', '{}');

        $this->monitor()->refresh([self::SOURCE, 'large.mp4']);

        $records = $this->monitor()->records();
        $this->assertFalse($records->readFailed);
        $this->assertSame([null, [], []], [$records->transcoder, $records->failures, $records->cloudJobs]);
    }

    public function test_a_bucket_that_cannot_be_read_keeps_the_last_records_and_says_so(): void
    {
        Exceptions::fake();
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure');
        $this->monitor()->refresh([self::SOURCE]);
        $readAt = $this->monitor()->records()->readAt;

        $this->refuse();
        $this->travel(1)->minutes();
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure', ['error' => 'changed, so it is read again']);
        $this->monitor()->refresh([self::SOURCE]);

        $records = $this->monitor()->records();
        $this->assertTrue($records->readFailed);
        $this->assertTrue($records->readAt->equalTo($readAt));
        $this->assertSame(SourceState::Failed, $this->state());
        Exceptions::assertReported(UnableToReadFile::class);
    }

    public function test_pages_never_wait_for_storage_and_share_one_read(): void
    {
        $asked = 0;
        $keys = function () use (&$asked): array {
            $asked++;

            return [self::SOURCE];
        };
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure');

        $this->monitor()->refreshSoon($keys);
        $this->monitor()->refreshSoon($keys);
        $this->assertSame([0, SourceState::Waiting], [$asked, $this->state()]);
        $this->runDeferred();
        $this->assertSame([1, SourceState::Failed], [$asked, $this->state()]);

        $this->travel(TranscoderMonitor::FRESH_SECONDS + 1)->seconds();
        $this->monitor()->refreshSoon($keys);
        $this->runDeferred();
        $this->assertSame(2, $asked);
    }

    public function test_trying_again_deletes_the_failure_and_wakes_the_transcoder(): void
    {
        config(['hls-transcoder.wake.url' => 'http://127.0.0.1:8787/wake']);
        Http::fake();
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure');
        $this->monitor()->refresh([self::SOURCE]);

        $this->monitor()->retry(self::SOURCE);

        $this->files->assertMissing('errors/'.self::SOURCE.'.json');
        $this->assertSame(SourceState::Waiting, $this->state());
        Http::assertNothingSent();
        $this->runDeferred();
        Http::assertSentCount(1);
        // Again, with nothing to delete.
        $this->monitor()->retry(self::SOURCE);
    }

    public function test_trying_again_changes_nothing_when_storage_refuses(): void
    {
        $this->putRecord('errors/'.self::SOURCE.'.json', 'failure');
        $this->monitor()->refresh([self::SOURCE]);
        $this->refuse();

        try {
            $this->monitor()->retry(self::SOURCE);
            $this->fail('A refused deletion was not reported.');
        } catch (UnableToDeleteFile) {
            $this->assertSame(SourceState::Failed, $this->state());
        }
    }

    public function test_a_site_without_a_transcoder_reads_nothing(): void
    {
        $this->assertTrue($this->monitor()->configured());
        foreach ([['filesystems.disks.hls.bucket' => null], ['hls-transcoder.disk' => null], ['hls-transcoder.disk' => 'missing']] as $config) {
            config($config);
            $this->assertFalse($this->monitor()->configured());
            $this->monitor()->refresh([self::SOURCE]);
            $this->monitor()->refreshSoon(fn (): array => $this->fail('Nothing should be read.'));
            $this->runDeferred();
            $this->assertNull($this->monitor()->records()->readAt);
        }
    }
}
