// Copyright (c) 2026 CoResound contributors.
// Design inspired by AudioFlow-LR-3.04 ChannelRouter.java (PolyForm NC, read-only reference):
// PCM-domain gain, no system volume calls, hot-path fast path, soft clipping.

package core

import "math"

// Channel routing modes.
const (
	RouteStereo   = "stereo"
	RouteMute     = "mute"
	RouteLeft     = "left"
	RouteRight    = "right"
	RouteSendMute = "send_mute"
)

// ChannelRouter applies routing, balance and per-channel gain in the PCM domain.
// It never touches the operating system's volume controls.
type ChannelRouter struct {
	route     string
	balance   float32 // -1 = all left, 0 = centre, +1 = all right
	leftGain  float32
	rightGain float32
	volume    float32 // 0..2
}

func NewChannelRouter() *ChannelRouter {
	return &ChannelRouter{route: RouteStereo, leftGain: 1, rightGain: 1, volume: 1}
}

func (r *ChannelRouter) SetRoute(route string) {
	switch route {
	case RouteStereo, RouteMute, RouteLeft, RouteRight, RouteSendMute:
		r.route = route
	default:
		r.route = RouteStereo
	}
}

func (r *ChannelRouter) Route() string { return r.route }

func (r *ChannelRouter) SetBalance(b float32) {
	r.balance = clamp32(b, -1, 1)
}

func (r *ChannelRouter) Balance() float32 { return r.balance }

func (r *ChannelRouter) SetLeftGain(g float32)  { r.leftGain = clamp32(g, 0, 1) }
func (r *ChannelRouter) SetRightGain(g float32) { r.rightGain = clamp32(g, 0, 1) }
func (r *ChannelRouter) SetVolume(v float32)    { r.volume = clamp32(v, 0, 2) }

func (r *ChannelRouter) Reset() {
	r.route = RouteStereo
	r.balance = 0
	r.leftGain = 1
	r.rightGain = 1
	r.volume = 1
}

func (r *ChannelRouter) IsDefault() bool {
	return r.route == RouteStereo && r.balance == 0 &&
		r.leftGain == 1 && r.rightGain == 1 && r.volume == 1
}

// Apply modifies interleaved stereo PCM in place.
func (r *ChannelRouter) Apply(pcm []float32) {
	if len(pcm) < 2 || r.IsDefault() {
		return
	}
	if r.route == RouteMute || r.route == RouteSendMute {
		for i := range pcm {
			pcm[i] = 0
		}
		return
	}

	bl, br := float32(1), float32(1)
	if r.balance > 0 {
		bl = 1 - r.balance
	} else if r.balance < 0 {
		br = 1 + r.balance
	}

	for i := 0; i+1 < len(pcm); i += 2 {
		l, right := pcm[i], pcm[i+1]
		switch r.route {
		case RouteLeft:
			right = 0
		case RouteRight:
			l = 0
		}
		pcm[i] = softClip(l * bl * r.leftGain * r.volume)
		pcm[i+1] = softClip(right * br * r.rightGain * r.volume)
	}
}

func clamp32(v, lo, hi float32) float32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// softClip keeps small signals unchanged and limits boosted signals smoothly.
const softClipK = 1.5

var softClipNorm = math.Tanh(softClipK)

func softClip(x float32) float32 {
	v := float64(x)
	if math.Abs(v) <= 1 {
		return x
	}
	return float32(math.Tanh(softClipK*v) / softClipNorm)
}
