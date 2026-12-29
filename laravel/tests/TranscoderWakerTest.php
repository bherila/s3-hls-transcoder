<?php

namespace BWH\HlsTranscoder\Tests;

use BWH\HlsTranscoder\TranscoderWaker;
use Illuminate\Http\Client\Request;
use Illuminate\Redis\Connections\Connection;
use Illuminate\Support\Defer\DeferredCallbackCollection;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Http;
use Illuminate\Support\Facades\Log;
use Illuminate\Support\Facades\Redis;

class TranscoderWakerTest extends TestCase
{
    private function waker(): TranscoderWaker
    {
        return $this->app->make(TranscoderWaker::class);
    }

    public function test_nothing_happens_unless_a_way_to_wake_is_set(): void
    {
        Http::fake();
        Redis::shouldReceive('connection')->never();

        $this->waker()->wake('a.mp4');

        Http::assertNothingSent();
    }

    public function test_it_wakes_over_http_and_sends_its_token_only_where_nobody_can_read_it(): void
    {
        Http::fake();
        Log::spy();
        config(['hls-transcoder.wake.token' => 'example-token']);
        foreach (['http://127.0.0.1:8787/wake', 'https://worker.example.test/wake', 'http://worker.example.test/wake', 'http://127.example.test/wake'] as $url) {
            config(['hls-transcoder.wake.url' => $url]);
            $this->waker()->wake();
        }

        Http::assertSentCount(2);
        Http::assertSent(fn (Request $request): bool => $request->method() === 'POST' && $request->hasHeader('Authorization', 'Bearer example-token'));
        Log::shouldHaveReceived('warning')->twice();
    }

    public function test_it_wakes_over_redis(): void
    {
        config(['hls-transcoder.wake.redis_connection' => 'transcoder']);
        $connection = \Mockery::mock(Connection::class);
        $connection->shouldReceive('lpush')->once()->with('transcode:requests', 'a.mp4');
        Redis::shouldReceive('connection')->once()->with('transcoder')->andReturn($connection);

        $this->waker()->wake('a.mp4');
    }

    public function test_a_wake_that_fails_is_only_logged(): void
    {
        Log::spy();
        config(['hls-transcoder.wake.url' => 'http://127.0.0.1:8787/wake', 'hls-transcoder.wake.redis_connection' => 'transcoder']);
        Http::fake(['*' => Http::response(status: 500)]);
        Redis::shouldReceive('connection')->andThrow(new \RuntimeException('Connection refused'));

        $this->waker()->wake('a.mp4');

        Log::shouldHaveReceived('warning')->twice();
    }

    public function test_many_videos_wake_it_once_and_a_rolled_back_one_does_not(): void
    {
        config(['hls-transcoder.wake.url' => 'http://127.0.0.1:8787/wake', 'database.default' => 'testing']);
        Http::fake();
        DB::beginTransaction();
        $this->waker()->wakeWhenDone('a.mp4');
        DB::rollBack();
        $this->app->make(DeferredCallbackCollection::class)->invoke();
        Http::assertNothingSent();

        $this->waker()->wakeWhenDone('b.mp4');
        $this->waker()->wakeWhenDone('c.mp4');
        $this->app->make(DeferredCallbackCollection::class)->invoke();
        Http::assertSentCount(1);
    }
}
