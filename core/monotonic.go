// Copyright (c) 2026 CoResound contributors.
// Portions inspired by audiosync-0.9.4 core/src/clock.rs (GPL-3.0, read-only reference).
// This implementation is written from scratch for CoResound.

package core

import "time"

var clockOrigin = time.Now()

// NowMicros returns monotonic microseconds since process start.
// It never goes backwards and does not allocate in the caller's hot path.
func NowMicros() int64 {
	return time.Since(clockOrigin).Microseconds()
}

// NowNanos returns monotonic nanoseconds since process start.
func NowNanos() int64 {
	return time.Since(clockOrigin).Nanoseconds()
}
