<?php

namespace BWH\HlsTranscoder;

enum WorkerHealth: string
{
    case Working = 'working';

    /** Silent for longer than it said it would be. */
    case Stopped = 'stopped';

    /** It has written no status file. Workers before 0.3.0 write none. */
    case Unknown = 'unknown';
}
