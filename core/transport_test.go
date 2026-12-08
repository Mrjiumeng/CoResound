package core

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"type":"hello","payload":{}}`)
	if err := WriteFrame(&buf, FrameControl, payload); err != nil {
		t.Fatal(err)
	}
	kind, got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if kind != FrameControl {
		t.Fatalf("kind = %d", kind)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch")
	}
}

func TestAudioChunkRoundTrip(t *testing.T) {
	body := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	h := AudioChunkHeader{
		Seq: 7, SourceTSUS: 123456, Generation: 2, Frames: 960, Bytes: uint32(len(body)),
	}
	payload, err := EncodeAudioChunk(h, body)
	if err != nil {
		t.Fatal(err)
	}
	gotH, gotBody, err := DecodeAudioChunk(payload)
	if err != nil {
		t.Fatal(err)
	}
	if gotH.Seq != h.Seq || gotH.SourceTSUS != h.SourceTSUS || gotH.Generation != h.Generation {
		t.Fatalf("header mismatch: %+v", gotH)
	}
	if !bytes.Equal(gotBody, body) {
		t.Fatalf("body mismatch: %v", gotBody)
	}
}
