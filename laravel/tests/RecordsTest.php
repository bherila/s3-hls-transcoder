<?php

namespace BWH\HlsTranscoder\Tests;

use BWH\HlsTranscoder\CloudJob;
use BWH\HlsTranscoder\Failure;
use BWH\HlsTranscoder\FailureReason;
use BWH\HlsTranscoder\Records;
use BWH\HlsTranscoder\SourceState;
use BWH\HlsTranscoder\WorkerHealth;
use BWH\HlsTranscoder\WorkerStatus;
use Carbon\CarbonImmutable;
use PHPUnit\Framework\Attributes\DataProvider;

/** The rules, on records as the Go worker writes them. No storage, no clock. */
class RecordsTest extends TestCase
{
    private static function now(int $minutes = 0): CarbonImmutable
    {
        return CarbonImmutable::parse('2026-06-01T10:00:00.123Z')->addMinutes($minutes);
    }

    /** @param array<string, mixed> $changes */
    private static function worker(string $name = 'status-running', array $changes = []): ?WorkerStatus
    {
        return WorkerStatus::fromRecord(self::fixture($name, $changes));
    }

    /** @param array<string, mixed> $changes */
    private static function failure(array $changes = []): ?Failure
    {
        return Failure::fromRecord(self::fixture('failure', $changes), 'stamp');
    }

    public function test_a_status_file_is_read(): void
    {
        $worker = self::worker();
        $this->assertTrue($worker->running);
        $this->assertSame(['0.3.0', 900, 3, self::SOURCE], [$worker->encoderVersion, $worker->sweepSeconds, $worker->maxAttempts, $worker->currentKey]);
        $this->assertTrue($worker->updatedAt->equalTo(self::now()));
        $this->assertTrue($worker->currentSince->equalTo(self::now(-1)));

        $cron = self::worker('status-idle-cron');
        $this->assertSame([false, null, null, null], [$cron->running, $cron->sweepSeconds, $cron->maxAttempts, $cron->currentKey]);
    }

    public function test_silence_means_stopped_only_after_the_wait_the_worker_announced(): void
    {
        $this->assertSame(WorkerHealth::Working, self::worker()->health(self::now(5), 60));
        $this->assertSame(WorkerHealth::Stopped, self::worker()->health(self::now(6), 60));

        $polling = self::worker(changes: ['state' => 'idle', 'current' => null]);
        $this->assertSame(WorkerHealth::Working, $polling->health(self::now(20), 60));
        $this->assertSame(WorkerHealth::Stopped, $polling->health(self::now(21), 60));

        $cron = self::worker('status-idle-cron');
        $this->assertSame(WorkerHealth::Working, $cron->health(self::now(60), 60));
        $this->assertSame(WorkerHealth::Stopped, $cron->health(self::now(61), 60));
        $this->assertSame(WorkerHealth::Stopped, $cron->health(self::now(11), 10));
    }

    public function test_a_source_is_being_encoded_only_while_the_worker_lives(): void
    {
        $records = new Records(transcoder: self::worker(), failures: [self::SOURCE => self::failure(['attempts' => 1])]);

        $status = $records->source(self::SOURCE, self::now());
        $this->assertSame(SourceState::Encoding, $status->state);
        $this->assertTrue($status->since->equalTo(self::now(-1)));
        $this->assertSame(1, $status->failure->attempts);
        $this->assertSame(SourceState::Retrying, $records->source(self::SOURCE, self::now(10))->state);
        $this->assertSame(SourceState::Waiting, $records->source('other.mp4', self::now())->state);
    }

    public function test_a_failure_is_final_when_the_same_transcoder_gave_it_up(): void
    {
        $state = fn (?Failure $failure, ?WorkerStatus $worker): SourceState => (new Records(transcoder: $worker, failures: [self::SOURCE => $failure]))->source(self::SOURCE, self::now(20))->state;
        $idle = self::worker('status-idle-cron');

        $this->assertSame(SourceState::Failed, $state(self::failure(), $idle));
        $this->assertSame(SourceState::Retrying, $state(self::failure(['attempts' => 2]), $idle));
        $this->assertSame(SourceState::Retrying, $state(self::failure(), self::worker('status-idle-cron', ['maxAttempts' => 5])));
        // A newer transcoder tries it again.
        $this->assertSame(SourceState::Retrying, $state(self::failure(['encoderVersion' => '0.2.0']), $idle));
        // Without a status file the record is taken at its word.
        $this->assertSame(SourceState::Failed, $state(self::failure(['encoderVersion' => '0.2.0']), null));
    }

    public function test_a_cloud_job_goes_through_its_states(): void
    {
        $job = self::fixture('cloud-job');
        $claim = self::fixture('cloud-claim');

        $waiting = CloudJob::fromRecords($job, null, false);
        $this->assertSame([self::SOURCE, SourceState::CloudWaiting], [$waiting->sourceKey, $waiting->state(self::now())]);
        $this->assertTrue($waiting->since()->equalTo(self::now(-5)));

        $claimed = CloudJob::fromRecords($job, $claim, false);
        $this->assertSame(SourceState::CloudEncoding, $claimed->state(self::now()));
        $this->assertTrue($claimed->since()->equalTo(self::now(-4)));
        $this->assertSame(SourceState::CloudInterrupted, $claimed->state(self::now(2)));

        $this->assertSame(SourceState::CloudFinishing, CloudJob::fromRecords($job, null, true)->state(self::now()));
        $this->assertNull(CloudJob::fromRecords(self::fixture('cloud-job-host-only'), $claim, false));
    }

    /** @return array<string, array{string, FailureReason}> */
    public static function messages(): array
    {
        return [
            'cut off' => ['ffprobe failed: [mov,mp4] moov atom not found', FailureReason::Incomplete],
            'no video' => ['no video stream found in /tmp/a', FailureReason::NoVideo],
            'too long' => ['source is too long: 30000 seconds, and MAX_SOURCE_DURATION_SECONDS is 21600', FailureReason::TooLong],
            'too slow' => ['not finished within ENCODE_TIMEOUT_SECONDS', FailureReason::TooSlow],
            'not a video' => ['Invalid data found when processing input', FailureReason::Unreadable],
            'something else' => ['ffmpeg exited with code 1', FailureReason::Unknown],
        ];
    }

    #[DataProvider('messages')]
    public function test_a_failure_has_a_likely_reason(string $message, FailureReason $reason): void
    {
        $this->assertSame($reason, self::failure(['error' => $message])->reason());
    }

    public function test_records_survive_a_cache_that_holds_no_objects(): void
    {
        $records = new Records(
            readAt: self::now()->startOfSecond(),
            readFailed: true,
            transcoder: self::worker(),
            imageWorker: self::worker('status-idle-cron'),
            // PHP turns a numeric array key into an integer.
            failures: [self::SOURCE => self::failure(), '123' => self::failure()],
            cloudJobs: ['b.mp4' => CloudJob::fromRecords(self::fixture('cloud-job', ['sourceKey' => 'b.mp4']), self::fixture('cloud-claim'), false)],
        );
        $stored = json_decode((string) json_encode($records->toArray()), true);

        $restored = Records::fromArray($stored);
        $this->assertSame($records->toArray(), $restored->toArray());
        $this->assertSame(SourceState::Encoding, $restored->source(self::SOURCE, self::now())->state);
        $this->assertSame(SourceState::CloudEncoding, $restored->source('b.mp4', self::now())->state);
        $this->assertSame(SourceState::Failed, $restored->source('123', self::now())->state);
        $this->assertSame(SourceState::Waiting, $restored->withoutFailure('123')->source('123', self::now())->state);
        $this->assertEquals(new Records, Records::fromArray(['failures' => 'x', 'cloud_jobs' => [1], 'transcoder' => 'x', 'read_at' => 5]));
    }
}
