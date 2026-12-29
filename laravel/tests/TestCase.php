<?php

namespace BWH\HlsTranscoder\Tests;

use BWH\HlsTranscoder\HlsTranscoderServiceProvider;
use Illuminate\Foundation\Application;
use Orchestra\Testbench\TestCase as BaseTestCase;

abstract class TestCase extends BaseTestCase
{
    protected const SOURCE = 'uploads/2026/wedding.mp4';

    protected const JOB = 'cloud-jobs/0123456789abcdef0123456789abcdef';

    /**
     * @param  Application  $app
     * @return list<class-string>
     */
    protected function getPackageProviders($app): array
    {
        return [HlsTranscoderServiceProvider::class];
    }

    /**
     * A record as the Go worker writes it (core/laravelfixtures_test.go).
     *
     * @param  array<string, mixed>  $changes
     * @return array<string, mixed>
     */
    protected static function fixture(string $name, array $changes = []): array
    {
        return $changes + json_decode((string) file_get_contents(__DIR__."/fixtures/{$name}.json"), true, flags: JSON_THROW_ON_ERROR);
    }
}
