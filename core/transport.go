// Copyright (c) 2026 CoResound contributors.
// Minimal binary framing for control and audio over TCP.

package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	FrameControl byte = 1
	FrameAudio   byte = 2
	maxFrameSize      = 64 << 20 // 64 MiB guard
)

// WriteFrame writes [4-byte big-endian length][1-byte kind][payload].
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > maxFrameSize {
		return fmt.Errorf("frame too large: %d", len(payload))
	}
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(len(payload)))
	hdr[4] = kind
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads one frame. Use bufio.Reader on the other side for efficiency.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	if n > maxFrameSize {
		return 0, nil, fmt.Errorf("frame too large: %d", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[4], payload, nil
}

// EncodeAudioChunk packs a JSON header followed by the encoded audio payload.
func EncodeAudioChunk(h AudioChunkHeader, body []byte) ([]byte, error) {
	hb, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(hb)+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(len(hb)))
	copy(out[4:], hb)
	copy(out[4+len(hb):], body)
	return out, nil
}

// DecodeAudioChunk reverses EncodeAudioChunk and returns the raw payload.
func DecodeAudioChunk(payload []byte) (AudioChunkHeader, []byte, error) {
	var h AudioChunkHeader
	if len(payload) < 4 {
		return h, nil, errors.New("audio chunk too short")
	}
	hn := int(binary.BigEndian.Uint32(payload[:4]))
	if hn <= 0 || 4+hn > len(payload) {
		return h, nil, errors.New("invalid audio header length")
	}
	if err := json.Unmarshal(payload[4:4+hn], &h); err != nil {
		return h, nil, err
	}
	body := payload[4+hn:]
	if int(h.Bytes) > 0 && len(body) < int(h.Bytes) {
		return h, nil, fmt.Errorf("audio body short: %d < %d", len(body), h.Bytes)
	}
	return h, body, nil
}
