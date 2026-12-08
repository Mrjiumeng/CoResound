package core

import (
	"math"
	"testing"
)

func TestOpusCodecRoundTrip(t *testing.T) {
	codec, err := NewOpusCodec(48_000, 2, 960, 256_000)
	if err != nil {
		t.Fatal(err)
	}
	defer codec.Close()

	pcm := make([]float32, 960*2)
	for i := 0; i < 960; i++ {
		v := float32(0.2 * math.Sin(2*math.Pi*440*float64(i)/48_000))
		pcm[i*2] = v
		pcm[i*2+1] = v
	}

	packet, err := codec.Encode(pcm)
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) == 0 || len(packet) > 4000 {
		t.Fatalf("unexpected packet size %d", len(packet))
	}

	decoded, err := codec.Decode(packet)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) == 0 {
		t.Fatal("decoded pcm is empty")
	}

	var peak float32
	for _, v := range decoded {
		if v > peak {
			peak = v
		}
	}
	if peak < 0.05 || peak > 0.5 {
		t.Fatalf("decoded peak %f out of expected range", peak)
	}
}
