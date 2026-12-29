<?php

namespace BWH\HlsTranscoder;

/** Where a source that has no finished stream yet is. */
enum SourceState: string
{
    /** Waiting for a pass of the transcoder. */
    case Waiting = 'waiting';

    /** Failed, and tried again on a later pass. */
    case Retrying = 'retrying';

    /** Failed as often as the transcoder tries. Somebody has to act. */
    case Failed = 'failed';

    /** Being encoded by the transcoder itself. */
    case Encoding = 'encoding';

    /** Sent to a cloud, where no machine has taken it yet. */
    case CloudWaiting = 'cloud_waiting';

    case CloudEncoding = 'cloud_encoding';

    /** Its machine went silent. Another may take over, and otherwise the transcoder does. */
    case CloudInterrupted = 'cloud_interrupted';

    /** Encoded, or given up, in the cloud: the transcoder still has to act on it. */
    case CloudFinishing = 'cloud_finishing';

    public function needsAttention(): bool
    {
        return $this === self::Failed;
    }

    public function isEncoding(): bool
    {
        return $this === self::Encoding || $this === self::CloudEncoding;
    }
}
