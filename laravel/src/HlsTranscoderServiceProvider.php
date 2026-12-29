<?php

namespace BWH\HlsTranscoder;

use Illuminate\Contracts\Foundation\Application;
use Illuminate\Support\ServiceProvider;

class HlsTranscoderServiceProvider extends ServiceProvider
{
    public function register(): void
    {
        $this->mergeConfigFrom(__DIR__.'/../config/hls-transcoder.php', 'hls-transcoder');

        // Not singletons, so that each reads the current configuration.
        $this->app->bind(TranscoderWaker::class, static fn (Application $app): TranscoderWaker => new TranscoderWaker(
            (array) $app->make('config')->get('hls-transcoder.wake', []),
        ));
        $this->app->bind(TranscoderMonitor::class, static function (Application $app): TranscoderMonitor {
            $config = $app->make('config');
            $disk = $config->get('hls-transcoder.disk');
            $diskConfig = filled($disk) ? $config->get("filesystems.disks.{$disk}") : null;

            return new TranscoderMonitor(
                cache: $app->make('cache')->store(),
                reader: $app->make(RecordReader::class),
                waker: $app->make(TranscoderWaker::class),
                disk: filled($disk) ? (string) $disk : null,
                diskConfig: is_array($diskConfig) ? $diskConfig : null,
                imageDisk: $config->get('hls-transcoder.image_disk') ?: null,
                silentAfterMinutes: (int) $config->get('hls-transcoder.silent_after_minutes', 60),
            );
        });
    }

    public function boot(): void
    {
        if ($this->app->runningInConsole()) {
            $this->publishes([__DIR__.'/../config/hls-transcoder.php' => $this->app->configPath('hls-transcoder.php')], 'hls-transcoder-config');
        }
    }
}
