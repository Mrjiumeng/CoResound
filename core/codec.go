// Copyright (c) 2026 CoResound contributors.
// Opus wrapper around github.com/kazzmir/opus-go (BSD-3-Clause, pure Go, no cgo).

package core

import (
	"fmt"
	"math"

	opus "github.com/kazzmir/opus-go/opus"
)

// OpusCodec encodes interleaved F32 PCM to Opus packets and decodes back.
type OpusCodec struct {
	enc       *opus.Encoder
	dec       *opus.Decoder
	frameSize int
	channels  int
	pcm16     []int16
	packet    []byte
	f32       []float32
}

// NewOpusCodec creates a codec for one stream. 20ms frames at 48kHz = 960.
func NewOpusCodec(sampleRate uint32, channels uint16, frameSize int, bitrate int) (*OpusCodec, error) {
	if sampleRate != 48_000 {
		return nil, fmt.Errorf("opus codec requires 48000 Hz, got %d", sampleRate)
	}
	enc, err := opus.NewEncoder(int(sampleRate), int(channels), opus.ApplicationAudio)
	if err != nil {
		return nil, err
	}
	if err := enc.SetBitrate(bitrate); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.SetComplexity(8); err != nil {
		_ = enc.Close()
		return nil, err
	}
	dec, err := opus.NewDecoder(int(sampleRate), int(channels))
	if err != nil {
		_ = enc.Close()
		return nil, err
	}
	return &OpusCodec{
		enc:       enc,
		dec:       dec,
		frameSize: frameSize,
		channels:  int(channels),
		pcm16:     make([]int16, frameSize*int(channels)),
		packet:    make([]byte, 4000),
		f32:       make([]float32, frameSize*int(channels)),
	}, nil
}

// Close releases native transpiled state.
func (c *OpusCodec) Close() {
	if c == nil {
		return
	}
	_ = c.enc.Close()
	_ = c.dec.Close()
}

// Encode converts F32 PCM into one Opus packet.
func (c *OpusCodec) Encode(pcm []float32) ([]byte, error) {
	need := c.frameSize * c.channels
	if len(pcm) < need {
		return nil, fmt.Errorf("pcm too short: %d < %d", len(pcm), need)
	}
	for i := 0; i < need; i++ {
		v := pcm[i] * 32767.0
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		c.pcm16[i] = int16(v)
	}
	n, err := c.enc.Encode(c.pcm16, c.frameSize, c.packet)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), c.packet[:n]...), nil
}

// Decode converts one Opus packet into interleaved F32 PCM.
func (c *OpusCodec) Decode(packet []byte) ([]float32, error) {
	n, err := c.dec.DecodeF32(packet, c.f32, c.frameSize, false)
	if err != nil {
		return nil, err
	}
	out := make([]float32, n*c.channels)
	copy(out, c.f32[:n*c.channels])
	return out, nil
}

// FloatToS16 converts a scalar for tests and diagnostics.
func FloatToS16(v float32) int16 {
	x := math.Round(float64(v) * 32767.0)
	if x > 32767 {
		return 32767
	}
	if x < -32768 {
		return -32768
	}
	return int16(x)
}

// FloatsToS16LE packs interleaved F32 PCM into little-endian 16-bit PCM.
func FloatsToS16LE(pcm []float32) []byte {
	out := make([]byte, len(pcm)*2)
	for i, v := range pcm {
		s := FloatToS16(v)
		out[i*2] = byte(uint16(s))
		out[i*2+1] = byte(uint16(s) >> 8)
	}
	return out
}

// S16LEToFloats unpacks little-endian 16-bit PCM into F32.
func S16LEToFloats(buf []byte) []float32 {
	n := len(buf) / 2
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		v := int16(uint16(buf[i*2]) | uint16(buf[i*2+1])<<8)
		out[i] = float32(v) / 32768.0
	}
	return out
}
