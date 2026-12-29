<?php

namespace BWH\HlsTranscoder;

use Carbon\CarbonImmutable;

/** Where one unfinished source is. */
final readonly class SourceStatus
{
    public function __construct(
        public SourceState $state,
        /** When its encoding, or its cloud job, started. */
        public ?CarbonImmutable $since = null,
        /** Its last failure, also while it is tried again. */
        public ?Failure $failure = null,
    ) {}
}
