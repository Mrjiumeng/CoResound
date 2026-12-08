// Copyright (c) 2026 CoResound contributors.

//go:build !windows

package core

import "fmt"

func newNativeOutput(sampleRate, channels, frames, buffers int) (AudioOutput, error) {
	return nil, fmt.Errorf("native audio output is only implemented on Windows")
}
