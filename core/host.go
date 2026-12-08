// Copyright (c) 2026 CoResound contributors.
// Minimal room host: TCP relay, clock probe responder and synthetic PCM source.

package core

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"time"
)

type clientConn struct {
	conn     net.Conn
	writeMu  sync.Mutex
	hello    Hello
	isSource bool
}

func (c *clientConn) send(kind byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return WriteFrame(c.conn, kind, payload)
}

// Host is a lightweight room coordinator. It never transforms timestamps:
// the source clock domain is relayed unchanged to every sink.
type Host struct {
	ID     string
	Addr   string
	LeadMS int64
	TestHz float64

	// StreamCodec is "opus" (default) or "pcm" for raw s16le frames. PCM costs
	// about 1.5 Mbit/s but needs no decoder, which keeps thin clients simple.
	StreamCodec string

	// CaptureLagUS is how old a captured frame already is when we read it.
	// Subtracting it from the anchor stops every follower from inheriting the
	// capture pipeline delay.
	CaptureLagUS int64

	// DropWindowUS is how late a chunk may arrive and still be played. The
	// source decides it once and ships it in stream_start so every follower
	// shares exactly the same jitter tolerance.
	DropWindowUS int64

	ln      net.Listener
	mu      sync.Mutex
	clients map[net.Conn]*clientConn
	stop    chan struct{}
	wg      sync.WaitGroup

	generation  uint64
	seq         uint64
	baseTS      int64
	activeStart []byte
	codec       *OpusCodec

	relayMu sync.Mutex
	relay   *streamSession

	liveMu sync.Mutex
	live   *streamSession

	// adaptMu guards LeadMS, DropWindowUS, reports and stableSince. The lead
	// is read whenever a stream starts and written by follower reports, so it
	// must never be touched without this lock.
	adaptMu     sync.Mutex
	reports     map[string]SinkReport
	reportSeen  map[string]time.Time
	stableSince time.Time
}

func NewHost(addr string) *Host {
	return &Host{
		ID:           "host-coresound",
		Addr:         addr,
		LeadMS:       30, // sync profile: tightest alignment
		DropWindowUS: 60_000,
		CaptureLagUS: 30_000,
		TestHz:       440,
		clients:      make(map[net.Conn]*clientConn),
		stop:         make(chan struct{}),
		reports:      make(map[string]SinkReport),
		reportSeen:   make(map[string]time.Time),
	}
}

// SetLeadAndDrop sets the shared room timing before Start. Afterwards the
// values are adapted by applySinkReport from follower feedback.
func (h *Host) SetLeadAndDrop(leadMS int64, dropWindowUS int64) {
	h.adaptMu.Lock()
	defer h.adaptMu.Unlock()
	if leadMS > 0 {
		h.LeadMS = leadMS
	}
	if dropWindowUS > 0 {
		h.DropWindowUS = dropWindowUS
	}
	h.reports = make(map[string]SinkReport)
	h.reportSeen = make(map[string]time.Time)
	h.stableSince = time.Time{}
}

// leadAndDrop snapshots the shared timing under one lock, so a stream_start
// never mixes a new lead with an old drop window.
func (h *Host) leadAndDrop() (int64, int64) {
	h.adaptMu.Lock()
	defer h.adaptMu.Unlock()
	return h.LeadMS, h.DropWindowUS
}

// Start begins accepting connections. It returns immediately.
func (h *Host) Start() error {
	ln, err := net.Listen("tcp", h.Addr)
	if err != nil {
		return err
	}
	h.ln = ln
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-h.stop:
					return
				default:
					continue
				}
			}
			h.wg.Add(1)
			go func() {
				defer h.wg.Done()
				h.handle(conn)
			}()
		}
	}()
	return nil
}

// Port reports the bound TCP port, useful when the config asked for :0.
func (h *Host) Port() int {
	if h.ln == nil {
		return 0
	}
	if a, ok := h.ln.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}

// Stop closes all connections and waits for goroutines.
func (h *Host) Stop() {
	select {
	case <-h.stop:
		return
	default:
		close(h.stop)
	}
	if h.ln != nil {
		_ = h.ln.Close()
	}
	h.mu.Lock()
	for conn := range h.clients {
		_ = conn.Close()
	}
	h.mu.Unlock()
	h.relayMu.Lock()
	if h.relay != nil {
		h.relay.close()
		h.relay = nil
	}
	h.relayMu.Unlock()
	h.wg.Wait()
}

func (h *Host) remove(conn net.Conn) {
	h.mu.Lock()
	delete(h.clients, conn)
	h.mu.Unlock()
	_ = conn.Close()
}

func (h *Host) handle(conn net.Conn) {
	c := &clientConn{conn: conn}
	defer h.remove(conn)

	h.mu.Lock()
	c.isSource = false
	h.clients[conn] = c
	h.mu.Unlock()

	h.sendRoomState()

	// Send the current stream format right away. Waiting for the sink's hello
	// means one lost message leaves the device silent with no way back.
	h.mu.Lock()
	startNow := append([]byte(nil), h.activeStart...)
	h.mu.Unlock()
	if startNow != nil {
		_ = c.send(FrameControl, startNow)
	}

	for {
		kind, payload, err := ReadFrame(conn)
		if err != nil {
			return
		}
		switch kind {
		case FrameControl:
			env, err := DecodeEnvelope(payload)
			if err != nil {
				continue
			}
			switch env.Type {
			case MsgHello:
				var hello Hello
				if env.PayloadAs(&hello) == nil {
					h.mu.Lock()
					c.hello = hello
					for _, role := range hello.Roles {
						if role == RoleSource {
							c.isSource = true
						}
					}
					h.mu.Unlock()
					h.sendRoomState()
					h.mu.Lock()
					startFrame := append([]byte(nil), h.activeStart...)
					h.mu.Unlock()
					if startFrame != nil {
						_ = c.send(FrameControl, startFrame)
					}
				}
			case MsgTimeProbe:
				var probe TimeProbe
				if env.PayloadAs(&probe) != nil {
					continue
				}
				now := NowMicros()
				probe.T1 = now
				probe.T2 = now
				reply, err := NewEnvelope(MsgTimeProbe, probe)
				if err != nil {
					continue
				}
				raw, _ := json.Marshal(reply)
				_ = c.send(FrameControl, raw)
			case MsgStreamStart:
				var start StreamStart
				if env.PayloadAs(&start) == nil && c.isSource && start.Codec == "pcm_s16le" {
					if err := h.StartRelaySession(); err != nil {
						fmt.Fprintf(os.Stderr, "relay start failed: %v\n", err)
					}
				}
			case MsgSinkReport:
				var rep SinkReport
				if env.PayloadAs(&rep) == nil {
					h.applySinkReport(rep)
				}
				h.broadcastToSources(FrameControl, payload)
			case MsgGoodbye:
				return
			}
		case FrameAudio:
			h.mu.Lock()
			fromSource := c.isSource
			h.mu.Unlock()
			if !fromSource {
				continue
			}

			h.relayMu.Lock()
			relay := h.relay
			h.relayMu.Unlock()
			if relay == nil {
				h.broadcastToSinks(FrameAudio, payload)
				continue
			}

			hdr, body, err := DecodeAudioChunk(payload)
			if err != nil {
				continue
			}
			need := int(hdr.Frames) * 2 * 2 // stereo s16le
			if len(body) < need {
				continue
			}
			pcm := make([]float32, need/2)
			for i := range pcm {
				v := int16(binary.LittleEndian.Uint16(body[i*2:]))
				pcm[i] = float32(v) / 32768.0
			}
			_ = relay.publish(h, pcm)
		}
	}
}

func (h *Host) sendRoomState() {
	h.mu.Lock()
	members := make([]Member, 0, len(h.clients))
	for _, c := range h.clients {
		role := RoleSink
		if c.isSource {
			role = RoleSource
		}
		members = append(members, Member{
			DeviceID: c.hello.DeviceID,
			Name:     c.hello.Name,
			Role:     role,
			Volume:   1,
		})
	}
	h.mu.Unlock()

	env, err := NewEnvelope(MsgRoomState, RoomState{
		HostID: h.ID, Members: members, PlaybackState: "playing",
	})
	if err != nil {
		return
	}
	raw, _ := json.Marshal(env)
	h.broadcast(FrameControl, raw)
}

func (h *Host) broadcast(kind byte, payload []byte) {
	h.broadcastFiltered(kind, payload, false)
}

func (h *Host) broadcastToSinks(kind byte, payload []byte) {
	h.broadcastFiltered(kind, payload, true)
}

func (h *Host) broadcastToSources(kind byte, payload []byte) {
	h.mu.Lock()
	var targets []*clientConn
	for _, c := range h.clients {
		if c.isSource {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		_ = c.send(kind, payload)
	}
}

func (h *Host) broadcastFiltered(kind byte, payload []byte, sinksOnly bool) {
	h.mu.Lock()
	var targets []*clientConn
	for _, c := range h.clients {
		if !sinksOnly || !c.isSource {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		_ = c.send(kind, payload)
	}
}

type streamSession struct {
	codec     *OpusCodec
	codecName string
	gen       uint64
	seq       uint64
	baseTS    int64
	frames    int
	channels  int
	periodUS  int64
	anchored  bool
}

func (h *Host) newStreamSession(frames, channels int, bitrate int) (*streamSession, error) {
	codecName := "opus"
	var codec *OpusCodec
	if h.StreamCodec == "pcm" {
		codecName = "pcm_s16le"
	} else {
		c, err := NewOpusCodec(48_000, uint16(channels), frames, bitrate)
		if err != nil {
			return nil, fmt.Errorf("opus encoder: %w", err)
		}
		codec = c
	}

	h.mu.Lock()
	h.generation++
	gen := h.generation
	h.baseTS = NowMicros()
	h.seq = 0
	h.codec = codec
	h.mu.Unlock()

	leadMS, dropUS := h.leadAndDrop()
	start, err := NewEnvelope(MsgStreamStart, StreamStart{
		Codec: codecName, SampleRate: 48_000, Channels: uint16(channels),
		LeadMS: leadMS, DropMS: dropUS / 1000, Generation: gen,
	})
	if err != nil {
		if codec != nil {
			codec.Close()
		}
		return nil, err
	}
	raw, _ := json.Marshal(start)
	h.mu.Lock()
	h.activeStart = append([]byte(nil), raw...)
	h.mu.Unlock()
	h.broadcast(FrameControl, raw)

	return &streamSession{
		codec: codec, codecName: codecName, gen: gen, baseTS: h.baseTS,
		frames: frames, channels: channels, periodUS: 20_000,
	}, nil
}

func (s *streamSession) close() {
	if s.codec != nil {
		s.codec.Close()
	}
}

// StartRelaySession prepares an Opus stream fed by an external PCM source.
// The host re-stamps incoming PCM with its own clock, so sinks stay in the
// host's clock domain without a second clock-master negotiation.
func (h *Host) StartRelaySession() error {
	h.relayMu.Lock()
	defer h.relayMu.Unlock()
	if h.relay != nil {
		h.relay.close()
		h.relay = nil
	}
	session, err := h.newStreamSession(960, 2, 256_000)
	if err != nil {
		return err
	}
	// External PCM arrives in real time but with network jitter. Shift the
	// relay timeline 100ms forward so sinks keep a small jitter buffer.
	session.baseTS += 100_000
	h.relay = session
	return nil
}

func (s *streamSession) publish(h *Host, pcm []float32) error {
	s.seq++
	ts := s.baseTS + int64(s.seq)*s.periodUS
	var packet []byte
	if s.codec != nil {
		p, err := s.codec.Encode(pcm)
		if err != nil {
			return fmt.Errorf("opus encode: %w", err)
		}
		packet = p
	} else {
		packet = FloatsToS16LE(pcm)
	}
	hdr := AudioChunkHeader{
		Seq: s.seq, SourceTSUS: ts, Generation: s.gen,
		Frames: uint32(s.frames), Bytes: uint32(len(packet)),
	}
	payload, err := EncodeAudioChunk(hdr, packet)
	if err != nil {
		return fmt.Errorf("encode audio chunk: %w", err)
	}
	h.broadcastToSinks(FrameAudio, payload)
	return nil
}

// StartLiveStream opens a new generation fed by locally captured PCM. The
// first published frame anchors the timeline to its real arrival time, so a
// slow capture helper never shifts the whole stream into the past.
func (h *Host) StartLiveStream() error {
	session, err := h.newStreamSession(960, 2, 256_000)
	if err != nil {
		return err
	}
	h.liveMu.Lock()
	if h.live != nil {
		h.live.close()
	}
	h.live = session
	h.liveMu.Unlock()
	return nil
}

// applySinkReport tunes the shared lead and drop window from what followers
// report. Every device uses the same values, so they must be decided once,
// here at the source: reacting per device would tear the room apart.
//
// A dropout is far more audible than a few extra milliseconds of latency, so
// any fresh drop immediately widens both the lead and the tolerance. Once the
// room has been clean for a while we walk the lead back down toward the 30ms
// floor to recover the tightest alignment.
func (h *Host) applySinkReport(rep SinkReport) {
	if rep.DeviceID == "" {
		return
	}
	h.adaptMu.Lock()

	now := time.Now()
	if h.reports == nil {
		h.reports = make(map[string]SinkReport)
	}
	if h.reportSeen == nil {
		h.reportSeen = make(map[string]time.Time)
	}
	// Forget devices that went away, otherwise one stale high lag pins the
	// whole room at a large lead forever.
	for id, seen := range h.reportSeen {
		if now.Sub(seen) > 15*time.Second {
			delete(h.reportSeen, id)
			delete(h.reports, id)
		}
	}

	prev, seen := h.reports[rep.DeviceID]
	if seen && rep.Drops < prev.Drops {
		// The follower reconnected and reset its counters; treat it as new.
		seen = false
	}
	h.reports[rep.DeviceID] = rep
	h.reportSeen[rep.DeviceID] = now

	var maxLag int64
	for _, r := range h.reports {
		if r.LagMS > maxLag {
			maxLag = r.LagMS
		}
	}

	changed := false
	switch {
	case seen && rep.Drops > prev.Drops:
		// Someone had to throw audio away: give the room more slack.
		h.stableSince = time.Time{}
		if h.LeadMS < 250 {
			next := min(h.LeadMS+20, 250)
			if next != h.LeadMS {
				h.LeadMS = next
				changed = true
			}
		}
		if h.DropWindowUS < 400_000 {
			next := min(h.DropWindowUS+40_000, 400_000)
			if next != h.DropWindowUS {
				h.DropWindowUS = next
				changed = true
			}
		}
	case maxLag > 20:
		// Playback is drifting late; not a good moment to tighten.
		h.stableSince = time.Time{}
	case h.stableSince.IsZero():
		h.stableSince = now
	default:
		if now.Sub(h.stableSince) > 10*time.Second && h.LeadMS > 30 {
			next := max(h.LeadMS-10, 30)
			if next != h.LeadMS {
				h.LeadMS = next
				h.stableSince = now
				changed = true
			}
		}
	}
	h.adaptMu.Unlock()

	if changed {
		go h.rebroadcastStart()
	}
}

// rebroadcastStart re-announces the stream with the current lead.
func (h *Host) rebroadcastStart() {
	h.mu.Lock()
	raw := append([]byte(nil), h.activeStart...)
	gen := h.generation
	h.mu.Unlock()
	if raw == nil {
		return
	}
	env, err := DecodeEnvelope(raw)
	if err != nil {
		return
	}
	var start StreamStart
	if env.PayloadAs(&start) != nil {
		return
	}
	leadMS, dropUS := h.leadAndDrop()
	start.LeadMS = leadMS
	start.DropMS = dropUS / 1000
	start.Generation = gen
	nw, err := NewEnvelope(MsgStreamStart, start)
	if err != nil {
		return
	}
	b, err := json.Marshal(nw)
	if err != nil {
		return
	}
	h.mu.Lock()
	h.activeStart = append([]byte(nil), b...)
	h.mu.Unlock()
	h.broadcast(FrameControl, b)
}

// PublishLive emits one 20ms stereo frame.
func (h *Host) PublishLive(pcm []float32) error {
	h.liveMu.Lock()
	s := h.live
	if s != nil && !s.anchored {
		s.baseTS = NowMicros() - s.periodUS - h.CaptureLagUS
		s.anchored = true
	}
	h.liveMu.Unlock()
	if s == nil {
		return fmt.Errorf("no live stream")
	}
	return s.publish(h, pcm)
}

// StopLiveStream closes the current generation and tells sinks to go quiet.
func (h *Host) StopLiveStream() {
	h.liveMu.Lock()
	s := h.live
	h.live = nil
	h.liveMu.Unlock()
	if s == nil {
		return
	}
	s.close()

	h.mu.Lock()
	h.activeStart = nil
	h.mu.Unlock()

	env, err := NewEnvelope(MsgStreamStop, StreamStop{Generation: s.gen})
	if err != nil {
		return
	}
	raw, _ := json.Marshal(env)
	h.broadcast(FrameControl, raw)
}

// RunSyntheticSource streams an Opus-encoded test tone without audio hardware.
func (h *Host) RunSyntheticSource(stop <-chan struct{}) error {
	const frames = 960 // 20ms at 48kHz
	const channels = 2

	session, err := h.newStreamSession(frames, channels, 256_000)
	if err != nil {
		return err
	}
	defer session.close()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			pcm := make([]float32, frames*channels)
			for i := 0; i < frames; i++ {
				v := float32(0.2 * math.Sin(2*math.Pi*h.TestHz*float64(i)/48_000))
				pcm[i*2] = v
				pcm[i*2+1] = v
			}
			if err := session.publish(h, pcm); err != nil {
				return err
			}
		}
	}
}

// StreamFromReader consumes interleaved s16le PCM (e.g. from a capture helper)
// and publishes it as an Opus stream. Blocking until the reader closes.
func (h *Host) StreamFromReader(r io.Reader) error {
	const frames = 960
	const channels = 2

	session, err := h.newStreamSession(frames, channels, 256_000)
	if err != nil {
		return err
	}
	defer session.close()

	buf := make([]byte, frames*channels*2)
	pcm := make([]float32, frames*channels)
	first := true
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			return fmt.Errorf("capture read: %w", err)
		}
		if first {
			// The capture helper starts asynchronously. Anchor the timeline to
			// the first real frame, not to stream_start, or every chunk is late.
			session.baseTS = NowMicros() - session.periodUS - h.CaptureLagUS
			first = false
		}
		for i := range pcm {
			v := int16(binary.LittleEndian.Uint16(buf[i*2:]))
			pcm[i] = float32(v) / 32768.0
		}
		if err := session.publish(h, pcm); err != nil {
			return err
		}
	}
}
