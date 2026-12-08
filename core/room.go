// Copyright (c) 2026 CoResound contributors.
// Decentralised room: no fixed server. Whatever device is actually producing
// sound claims itself as the clock master; every other device follows it.

package core

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"
)

// RoomConfig configures one peer in a room.
type RoomConfig struct {
	ID     string
	Name   string
	Addr   string // TCP listen address, e.g. ":8900"
	LeadMS int64
	// TrimMS shifts this device's deadline; negative makes it speak earlier,
	// which offsets the capture latency of a source playing its own copy.
	TrimMS int64
	// CaptureLagMS is how old captured audio already is when we read it.
	CaptureLagMS int64
	// Mode picks the trade-off: "sync" keeps buffers minimal for the tightest
	// alignment, "quality" trades latency for a jitter-proof buffer.
	Mode string
	// OutputBuffers and DropWindowUS are derived from Mode.
	OutputBuffers int
	DropWindowUS  int64
	Codec         string // "opus" (default) or "pcm"
	// Bridge overrides the discovered address when following. Used when the
	// LAN blocks direct device-to-device traffic (AP isolation) and the link
	// is tunnelled instead, e.g. adb forward.
	Bridge     string
	DiscPort   int
	Playback   bool
	Python     string
	PlayScript string
	Log        func(format string, args ...any)
}

// Room ties discovery, the local host and the local follower together.
type Room struct {
	cfg  RoomConfig
	disc *Discovery
	host *Host

	srcMu   sync.Mutex
	playing bool
	gen     uint64

	sinkMu   sync.Mutex
	sink     *Sink
	sinkAddr string
	sinkStop chan struct{}

	dialLogMu   sync.Mutex
	lastDialLog time.Time

	stop chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// NewRoom builds an idle room peer.
func NewRoom(cfg RoomConfig) *Room {
	if cfg.LeadMS == 0 {
		if cfg.Mode == "quality" {
			cfg.LeadMS = 120
		} else {
			// 30ms is the floor the adaptive loop settles on. Anything lower
			// cannot absorb Wi-Fi jitter and turns into audible gaps.
			cfg.LeadMS = 30
		}
	}
	if cfg.OutputBuffers == 0 {
		if cfg.Mode == "quality" {
			cfg.OutputBuffers = 5
		} else {
			cfg.OutputBuffers = 2
		}
	}
	if cfg.DropWindowUS == 0 {
		if cfg.Mode == "quality" {
			cfg.DropWindowUS = 250_000
		} else {
			cfg.DropWindowUS = 60_000
		}
	}
	if cfg.CaptureLagMS == 0 {
		cfg.CaptureLagMS = 30
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8900"
	}
	return &Room{cfg: cfg, stop: make(chan struct{})}
}

func (r *Room) logf(format string, args ...any) { r.cfg.Log(format, args...) }

// Start listens locally and begins beaconing. It does not block.
func (r *Room) Start() error {
	h := NewHost(r.cfg.Addr)
	h.ID = r.cfg.ID
	h.CaptureLagUS = r.cfg.CaptureLagMS * 1000
	h.StreamCodec = r.cfg.Codec
	h.SetLeadAndDrop(r.cfg.LeadMS, r.cfg.DropWindowUS)
	if err := h.Start(); err != nil {
		return fmt.Errorf("listen %s: %w", r.cfg.Addr, err)
	}
	r.host = h

	d := NewDiscovery(r.cfg.ID, r.cfg.Name, h.Port())
	if r.cfg.DiscPort > 0 {
		d.Port = r.cfg.DiscPort
	}
	if err := d.Start(); err != nil {
		h.Stop()
		return err
	}
	d.OnPeers = func(peers []Peer) { r.logPeerList(peers) }
	r.disc = d

	r.wg.Add(1)
	go r.tickLoop()
	return nil
}

// Stop tears the room down.
func (r *Room) Stop() {
	r.once.Do(func() { close(r.stop) })
	r.stopFollowing()
	if r.disc != nil {
		r.disc.Stop()
	}
	if r.host != nil {
		r.host.Stop()
	}
	r.wg.Wait()
}

// ID returns this peer's device id.
func (r *Room) ID() string { return r.cfg.ID }

// Playing reports whether this peer currently owns the stream.
func (r *Room) Playing() bool {
	r.srcMu.Lock()
	defer r.srcMu.Unlock()
	return r.playing
}

// Peers returns the current neighbour table.
func (r *Room) Peers() []Peer {
	if r.disc == nil {
		return nil
	}
	return r.disc.Peers()
}

// Claim becomes the active source for this room.
func (r *Room) Claim() {
	r.srcMu.Lock()
	if r.playing {
		r.srcMu.Unlock()
		return
	}
	gen := r.disc.NextGen()
	r.playing = true
	r.gen = gen
	r.srcMu.Unlock()

	// Stop relaying first: if we were echoing another device through our own
	// speakers, the loopback capture would otherwise pick that echo back up.
	r.stopFollowing()

	if err := r.host.StartLiveStream(); err != nil {
		r.logf("start stream failed: %v", err)
		return
	}
	r.disc.SetPlaying(true, gen)
	r.logf("claimed as source (gen %d)", gen)
}

// Release stops the stream and lets another device take over.
func (r *Room) Release() {
	r.srcMu.Lock()
	if !r.playing {
		r.srcMu.Unlock()
		return
	}
	gen := r.gen
	r.playing = false
	r.srcMu.Unlock()

	r.host.StopLiveStream()
	r.disc.SetPlaying(false, gen)
	r.logf("released source")
}

// PublishPCM forwards one 20ms stereo frame while we own the stream.
func (r *Room) PublishPCM(pcm []float32) error {
	if !r.Playing() {
		return nil
	}
	return r.host.PublishLive(pcm)
}

func (r *Room) tickLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.reconcile()
		}
	}
}

// reconcile picks the best playback source among peers and follows it.
func (r *Room) reconcile() {
	peers := r.disc.Peers()
	self := r.disc.SelfAnnounce()

	for i := range peers {
		p := peers[i]
		if !p.Playing {
			continue
		}
		if p.Announce.Better(Announce{ID: self.ID, Playing: self.Playing, Gen: self.Gen}) {
			r.follow(p.Addr, p.Name)
			return
		}
		break // peers are sorted best-first; no further peer can outrank
	}
	r.stopFollowing()
}

// Following reports whether this device is currently relaying another device.
func (r *Room) Following() bool {
	r.sinkMu.Lock()
	defer r.sinkMu.Unlock()
	return r.sinkAddr != ""
}

func (r *Room) logPeerList(peers []Peer) {
	if len(peers) == 0 {
		r.logf("no peers visible yet")
		return
	}
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		tag := "idle"
		if p.Playing {
			tag = "playing"
		}
		parts = append(parts, fmt.Sprintf("%s(%s,%s)", p.Name, tag, p.Addr))
	}
	r.logf("peers: %s", strings.Join(parts, ", "))
}

func (r *Room) follow(addr, name string) {
	if r.cfg.Bridge != "" {
		addr = r.cfg.Bridge
	}
	r.sinkMu.Lock()
	if r.sinkAddr == addr && r.sinkStop != nil {
		r.sinkMu.Unlock()
		return
	}
	oldStop := r.sinkStop
	oldSink := r.sink
	r.sinkStop, r.sinkAddr, r.sink = nil, "", nil
	r.sinkMu.Unlock()

	if oldSink != nil {
		oldSink.Stop()
	}
	if oldStop != nil {
		close(oldStop)
	}

	stop := make(chan struct{})
	r.sinkMu.Lock()
	r.sinkStop, r.sinkAddr = stop, addr
	r.sinkMu.Unlock()
	r.logf("following %s at %s", name, addr)

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.sinkLoop(addr, stop)
	}()
}

func (r *Room) sinkLoop(addr string, stop chan struct{}) {
	// When the LAN isolates clients, the direct address never connects. Try the
	// loopback alias of the same port too, which is what `adb forward` exposes,
	// so a double-clicked desktop instance still works on such networks.
	cands := []string{addr}
	if host, port, err := net.SplitHostPort(addr); err == nil && host != "127.0.0.1" {
		cands = append(cands, net.JoinHostPort("127.0.0.1", port))
	}
	idx := 0

	for {
		select {
		case <-stop:
			return
		case <-r.stop:
			return
		default:
		}
		target := cands[idx]
		s := NewSink(target, r.cfg.ID, r.cfg.Name)
		s.SetTrim(r.cfg.TrimMS * 1000)
		s.SetDropWindow(r.cfg.DropWindowUS)
		if err := s.Dial(); err != nil {
			idx = (idx + 1) % len(cands)
			// Silent retries leave the user staring at "following" with no
			// sound, so say why, but only every few seconds.
			r.dialLogMu.Lock()
			quiet := time.Since(r.lastDialLog) > 5*time.Second
			if quiet {
				r.lastDialLog = time.Now()
			}
			r.dialLogMu.Unlock()
			if quiet {
				r.logf("连不上 %s：%v（若网络隔离设备间通信，用 -bridge 或开启 USB 通道）", target, err)
			}
			select {
			case <-stop:
				return
			case <-r.stop:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if r.cfg.Playback {
			// Native device first: no Python, no helper process.
			if err := s.EnableNativePlayback(r.cfg.OutputBuffers); err != nil {
				if err2 := s.EnablePlayback(r.cfg.Python, r.cfg.PlayScript); err2 != nil {
					r.logf("playback unavailable: native=%v helper=%v", err, err2)
				}
			}
		}
		r.sinkMu.Lock()
		r.sink = s
		r.sinkMu.Unlock()

		err := s.Run()
		s.Stop()

		r.sinkMu.Lock()
		if r.sink == s {
			r.sink = nil
		}
		r.sinkMu.Unlock()

		if err != nil {
			idx = (idx + 1) % len(cands)
			r.logf("lost %s: %v (retrying)", target, err)
		}
		select {
		case <-stop:
			return
		case <-r.stop:
			return
		case <-time.After(time.Second):
		}
	}
}

func (r *Room) stopFollowing() {
	r.sinkMu.Lock()
	s := r.sink
	stop := r.sinkStop
	r.sink, r.sinkAddr, r.sinkStop = nil, "", nil
	r.sinkMu.Unlock()

	if s != nil {
		s.Stop()
	}
	if stop != nil {
		close(stop)
	}
}

// Auto-claim thresholds on 16-bit PCM RMS.
const (
	autoClaimRMS  = 0.004  // about -48 dBFS: real audio, not dither
	autoQuietRMS  = 0.0015 // about -56 dBFS: effectively silence
	autoClaimHold = 6      // 120ms of sound before claiming
	autoQuietHold = 150    // 3s of silence before releasing
)

// RunAutoSource consumes interleaved s16le PCM and claims/releases the source
// role based on whether the device is actually making sound.
func (r *Room) RunAutoSource(src io.Reader) error {
	const frames = 960
	const channels = 2

	buf := make([]byte, frames*channels*2)
	pcm := make([]float32, frames*channels)
	loud, quiet := 0, 0

	for {
		if _, err := io.ReadFull(src, buf); err != nil {
			return fmt.Errorf("capture read: %w", err)
		}
		var sum float64
		for i := range pcm {
			v := int16(binary.LittleEndian.Uint16(buf[i*2:]))
			pcm[i] = float32(v) / 32768.0
			sum += float64(pcm[i]) * float64(pcm[i])
		}
		rms := math.Sqrt(sum / float64(len(pcm)))

		if !r.Playing() {
			// While relaying another device this node is also playing its audio
			// out loud; claiming then would capture its own echo and start a
			// claim ping-pong between the two devices.
			if r.Following() {
				loud = 0
				continue
			}
			if rms > autoClaimRMS {
				loud++
			} else {
				loud = 0
			}
			if loud >= autoClaimHold {
				loud, quiet = 0, 0
				r.Claim()
			}
			continue
		}

		if rms < autoQuietRMS {
			quiet++
		} else {
			quiet = 0
		}
		if quiet >= autoQuietHold {
			quiet = 0
			r.Release()
			continue
		}
		if err := r.PublishPCM(pcm); err != nil {
			r.logf("publish failed: %v", err)
		}
	}
}

// AddrOf resolves the first non-loopback IPv4 address, for display purposes.
func AddrOf() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifa := range ifaces {
		if ifa.Flags&net.FlagUp == 0 || ifa.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifa.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				if ip4 := ipnet.IP.To4(); ip4 != nil {
					return ip4.String()
				}
			}
		}
	}
	return ""
}
