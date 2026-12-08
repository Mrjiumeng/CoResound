package core

import "testing"

func TestChannelRouterModes(t *testing.T) {
	pcm := []float32{0.5, -0.5, 0.2, 0.3}

	r := NewChannelRouter()
	r.Apply(pcm)
	if pcm[0] != 0.5 || pcm[1] != -0.5 {
		t.Fatalf("default fast path modified samples: %v", pcm)
	}

	r.SetRoute(RouteLeft)
	r.Apply(pcm)
	if pcm[1] != 0 || pcm[3] != 0 {
		t.Fatalf("left-only did not clear right channel: %v", pcm)
	}

	r.SetRoute(RouteMute)
	r.Apply(pcm)
	for i, v := range pcm {
		if v != 0 {
			t.Fatalf("mute left sample %d = %v", i, v)
		}
	}
}

func TestChannelRouterGainIsBounded(t *testing.T) {
	pcm := []float32{1.5, -1.5}
	r := NewChannelRouter()
	r.SetVolume(2)
	r.Apply(pcm)
	for i, v := range pcm {
		if v > 1.2 || v < -1.2 {
			t.Fatalf("sample %d not limited: %v", i, v)
		}
	}
}
