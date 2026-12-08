// Copyright (c) 2026 CoResound contributors.
// Platform audio output used by the sink when it plays a followed stream.

package core

// AudioOutput is a blocking PCM sink: Write returns once the driver has room
// for the next frame, which paces the caller at real time.
type AudioOutput interface {
	Write(pcm []float32) error
	Close() error
	Name() string
	// LatencyUS is how much audio is already queued inside the device and not
	// yet heard. It must be measured, not assumed: every machine and every
	// buffer setting yields a different value, and a wrong guess shows up as a
	// timing offset between devices.
	LatencyUS() int64
}

// NewNativeOutput opens the default playback device without any external
// helper. buffers controls how much audio may sit in the driver queue.
func NewNativeOutput(sampleRate, channels, frames, buffers int) (AudioOutput, error) {
	return newNativeOutput(sampleRate, channels, frames, buffers)
}
