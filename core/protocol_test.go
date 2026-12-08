package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	e, err := NewEnvelope(MsgHello, Hello{
		DeviceID: "dev-1",
		Name:     "Living Room",
		Roles:    []Role{RoleSink, RoleSource},
	})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != MsgHello {
		t.Fatalf("type = %s", got.Type)
	}
	var hello Hello
	if err := got.PayloadAs(&hello); err != nil {
		t.Fatal(err)
	}
	if hello.DeviceID != "dev-1" || len(hello.Roles) != 2 {
		t.Fatalf("bad payload: %+v", hello)
	}
}

func TestStreamStartCarriesDropWindow(t *testing.T) {
	env, err := NewEnvelope(MsgStreamStart, StreamStart{
		Codec: "pcm_s16le", SampleRate: 48000, Channels: 2,
		LeadMS: 30, DropMS: 60, Generation: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	var s StreamStart
	if err := got.PayloadAs(&s); err != nil {
		t.Fatal(err)
	}
	if s.LeadMS != 30 || s.DropMS != 60 || s.Generation != 7 {
		t.Fatalf("bad stream_start: %+v", s)
	}
}

// seedStart gives the host an active stream_start so rebroadcastStart has
// something to rewrite, without opening a real listener.
func seedStart(t *testing.T, h *Host, leadMS, dropMS int64) {
	t.Helper()
	env, err := NewEnvelope(MsgStreamStart, StreamStart{
		Codec: "pcm_s16le", SampleRate: 48000, Channels: 2,
		LeadMS: leadMS, DropMS: dropMS, Generation: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.activeStart = raw
	h.generation = 1
	h.mu.Unlock()
}

func TestAdaptiveLeadWidensOnDrops(t *testing.T) {
	h := NewHost(":0")
	h.SetLeadAndDrop(30, 60_000)
	seedStart(t, h, 30, 60)

	h.applySinkReport(SinkReport{DeviceID: "a", Played: 10})
	h.applySinkReport(SinkReport{DeviceID: "a", Played: 12, Drops: 1})

	lead, drop := h.leadAndDrop()
	if lead <= 30 {
		t.Fatalf("lead did not grow on a fresh drop: %d", lead)
	}
	if drop <= 60_000 {
		t.Fatalf("drop window did not grow on a fresh drop: %d", drop)
	}
}

func TestAdaptiveLeadConvergesToFloor(t *testing.T) {
	h := NewHost(":0")
	h.SetLeadAndDrop(120, 250_000)
	seedStart(t, h, 120, 250)

	// The first report only starts the stability window; fast-forward it by
	// setting stableSince into the past instead of sleeping ten seconds.
	h.applySinkReport(SinkReport{DeviceID: "a", Played: 10})
	h.adaptMu.Lock()
	h.stableSince = time.Now().Add(-11 * time.Second)
	h.adaptMu.Unlock()

	h.applySinkReport(SinkReport{DeviceID: "a", Played: 20})
	lead, _ := h.leadAndDrop()
	if lead >= 120 {
		t.Fatalf("lead did not tighten after a clean stretch: %d", lead)
	}
	if lead < 30 {
		t.Fatalf("lead went below the 30ms floor: %d", lead)
	}
}

func TestRebroadcastStartShipsUpdatedTiming(t *testing.T) {
	h := NewHost(":0")
	h.SetLeadAndDrop(70, 140_000)
	seedStart(t, h, 30, 60)

	h.rebroadcastStart()
	h.mu.Lock()
	raw := append([]byte(nil), h.activeStart...)
	h.mu.Unlock()
	env, err := DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	var s StreamStart
	if err := env.PayloadAs(&s); err != nil {
		t.Fatal(err)
	}
	if s.LeadMS != 70 || s.DropMS != 140 {
		t.Fatalf("rebroadcast kept stale timing: %+v", s)
	}
}

func TestRoomModeDefaults(t *testing.T) {
	sync := NewRoom(RoomConfig{}).cfg
	if sync.LeadMS != 30 || sync.OutputBuffers != 2 || sync.DropWindowUS != 60_000 {
		t.Fatalf("sync profile defaults: %+v", sync)
	}
	quality := NewRoom(RoomConfig{Mode: "quality"}).cfg
	if quality.LeadMS != 120 || quality.OutputBuffers != 5 || quality.DropWindowUS != 250_000 {
		t.Fatalf("quality profile defaults: %+v", quality)
	}
	custom := NewRoom(RoomConfig{LeadMS: 45}).cfg
	if custom.LeadMS != 45 {
		t.Fatalf("explicit -lead must override the profile: %d", custom.LeadMS)
	}
}
