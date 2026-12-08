// Copyright (c) 2026 CoResound contributors.
// Message model simplified from Sendspin spec 1.0.0-rc2 (Community-Spec-1.0).

package core

import (
	"encoding/json"
	"fmt"
)

// Role identifies the part a device plays in a room.
type Role string

const (
	RoleSource Role = "source"
	RoleHost   Role = "host"
	RoleSink   Role = "sink"
)

// Envelope is the JSON wrapper for every control message.
type Envelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// NewEnvelope builds an envelope from a typed payload.
func NewEnvelope(t string, payload any) (Envelope, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{Type: t, Payload: b}, nil
}

// DecodeEnvelope parses a control message.
func DecodeEnvelope(data []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return e, err
	}
	if e.Type == "" {
		return e, fmt.Errorf("missing message type")
	}
	return e, nil
}

// PayloadAs decodes the payload into a caller-provided value.
func (e Envelope) PayloadAs(v any) error {
	return json.Unmarshal(e.Payload, v)
}

// Hello is the first message a device sends after connecting.
type Hello struct {
	DeviceID     string   `json:"device_id"`
	Name         string   `json:"name"`
	Roles        []Role   `json:"roles"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Member describes one device in the room.
type Member struct {
	DeviceID        string  `json:"device_id"`
	Name            string  `json:"name"`
	Role            Role    `json:"role"`
	Volume          float64 `json:"volume"`
	HardwareDelayMS int64   `json:"hardware_delay_ms,omitempty"`
}

// RoomState is broadcast by the host when membership changes.
type RoomState struct {
	HostID        string   `json:"host_id"`
	Members       []Member `json:"members"`
	PlaybackState string   `json:"playback_state"`
}

// TimeProbe carries the four NTP-style timestamps. The clock master fills T1/T2.
type TimeProbe struct {
	Seq          uint64 `json:"seq"`
	T0           int64  `json:"t0"`
	T1           int64  `json:"t1,omitempty"`
	T2           int64  `json:"t2,omitempty"`
	T3           int64  `json:"t3,omitempty"`
	ProbeGroupID string `json:"probe_group_id,omitempty"`
}

// StreamStart announces the audio format for a new generation. LeadMS and
// DropMS are decided once by the source and shipped to every follower: a
// per-device value would make each speaker aim at a different deadline.
type StreamStart struct {
	Codec      string `json:"codec"`
	SampleRate uint32 `json:"sample_rate"`
	Channels   uint16 `json:"channels"`
	LeadMS     int64  `json:"lead_ms"`
	// DropMS is how late a chunk may arrive and still be played instead of
	// discarded. Bigger = fewer gaps under jitter, at the cost of latency.
	DropMS     int64  `json:"drop_ms"`
	Generation uint64 `json:"generation"`
}

// AudioChunkHeader precedes each binary audio frame.
type AudioChunkHeader struct {
	Seq        uint64 `json:"seq"`
	SourceTSUS int64  `json:"source_ts_us"`
	Generation uint64 `json:"generation"`
	Frames     uint32 `json:"frames"`
	Bytes      uint32 `json:"bytes"`
}

// SetGain changes one device's PCM-domain gain.
type SetGain struct {
	DeviceID string  `json:"device_id"`
	Gain     float64 `json:"gain"`
}

// SetRoute changes one device's channel routing.
type SetRoute struct {
	DeviceID string `json:"device_id"`
	Route    string `json:"route"` // stereo / left / right / mono / mute
}

// SetPosition places a device in the virtual listening grid.
type SetPosition struct {
	DeviceID string  `json:"device_id"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
}

// Calibrate carries one calibration tone observation.
type Calibrate struct {
	ToneSeq      uint64 `json:"tone_seq"`
	RecordedTSNS int64  `json:"recorded_ts_ns"`
	DeviceID     string `json:"device_id"`
}

// StreamStop tells sinks the active generation ended, so they can flush.
type StreamStop struct {
	Generation uint64 `json:"generation"`
}

// SinkReport is a follower telling the source how it is doing, so the source
// can raise or lower the shared lead and drop window for the whole room.
// Played/Drops are cumulative since that follower connected; Queue, LagMS and
// LeadMS are instantaneous snapshots used for diagnostics and convergence.
type SinkReport struct {
	DeviceID string `json:"device_id"`
	Played   uint64 `json:"played"`
	Drops    uint64 `json:"drops"`
	Queue    int64  `json:"queue"`
	LagMS    int64  `json:"lag_ms"`
	LeadMS   int64  `json:"lead_ms"`
}

// Message type names, kept as constants to avoid typos on the wire.
const (
	MsgHello       = "hello"
	MsgRoomState   = "room_state"
	MsgTimeProbe   = "time_probe"
	MsgStreamStart = "stream_start"
	MsgStreamStop  = "stream_stop"
	MsgSinkReport  = "sink_report"
	MsgSetGain     = "set_gain"
	MsgSetRoute    = "set_route"
	MsgSetPosition = "set_position"
	MsgCalibrate   = "calibrate"
	MsgGoodbye     = "goodbye"
)
