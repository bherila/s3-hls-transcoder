<?php

namespace BWH\HlsTranscoder;

use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Http;
use Illuminate\Support\Facades\Log;
use Illuminate\Support\Facades\Redis;

/**
 * Tells the transcoder that there is something to do. Only a hint: it also
 * looks on its own schedule, so a wake that fails delays a video and never
 * loses it.
 */
class TranscoderWaker
{
    /** @param array{url?: ?string, token?: ?string, redis_connection?: ?string, redis_queue?: ?string} $config */
    public function __construct(private readonly array $config) {}

    /** Never throws. */
    public function wake(string $sourceKey = ''): void
    {
        $this->overHttp();
        $this->overRedis($sourceKey);
    }

    /**
     * Wake it once the current request, job or command is over, so that a slow
     * worker holds nothing up and many videos wake it once. A transaction that
     * is rolled back wakes nothing.
     */
    public function wakeWhenDone(string $sourceKey = ''): void
    {
        DB::afterCommit(fn () => defer(fn () => $this->wake($sourceKey), 'hls-transcoder.wake', always: true));
    }

    private function overHttp(): void
    {
        $url = $this->config['url'] ?? null;
        if (! is_string($url) || $url === '') {
            return;
        }
        $token = $this->config['token'] ?? null;
        $hasToken = is_string($token) && $token !== '';
        if ($hasToken && ! self::keepsTokenPrivate($url)) {
            Log::warning('HLS transcoder not woken: its token is only sent to an https or loopback address.');

            return;
        }
        try {
            $request = Http::connectTimeout(2)->timeout(2)->withoutRedirecting();
            ($hasToken ? $request->withToken($token) : $request)->post($url)->throw();
        } catch (\Throwable $e) {
            Log::warning('HLS transcoder not woken over HTTP.', ['error' => $e->getMessage()]);
        }
    }

    private function overRedis(string $sourceKey): void
    {
        $connection = $this->config['redis_connection'] ?? null;
        $queue = $this->config['redis_queue'] ?? null;
        if (! is_string($connection) || $connection === '' || ! is_string($queue) || $queue === '') {
            return;
        }
        try {
            Redis::connection($connection)->lpush($queue, $sourceKey);
        } catch (\Throwable $e) {
            Log::warning('HLS transcoder not woken over Redis.', ['error' => $e->getMessage()]);
        }
    }

    private static function keepsTokenPrivate(string $url): bool
    {
        $host = strtolower((string) parse_url($url, PHP_URL_HOST));

        return match (strtolower((string) parse_url($url, PHP_URL_SCHEME))) {
            'https' => true,
            'http' => in_array($host, ['localhost', '[::1]'], true)
                || (str_starts_with($host, '127.') && filter_var($host, FILTER_VALIDATE_IP, FILTER_FLAG_IPV4) !== false),
            default => false,
        };
    }
}
