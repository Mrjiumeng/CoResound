// Copyright (c) 2026 CoResound contributors.
// Lightweight sink: clock probe bursts, timestamp scheduling and diagnostics.

package core

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"
)

type probeRecord struct {
	t0          int64
	batch       string
	measurement int64
	maxError    int64
	t3          int64
}

// Sink receives a timed audio stream and aligns playback to the source clock.
type Sink struct {
	Addr     string
	DeviceID string
	Name     string

	conn      net.Conn
	writeMu   sync.Mutex
	filter    *ClockFilter
	queue     *ChunkQueue
	leadUS    int64
	trimUS    int64
	gen       uint64
	dropWinUS int64
	codec     *OpusCodec
	codecName string
	peak      float32
	lagUS     int64
	ctlCount  uint64
	audioSeen uint64
	audioUsed uint64

	playMu  sync.Mutex
	playCmd *exec.Cmd
	playIn  io.WriteCloser
	out     AudioOutput

	mu      sync.Mutex
	pending map[uint64]int64
	batches map[string][]probeRecord
	batchID uint64
	seq     uint64

	stop chan struct{}
	done chan struct{}
}

func NewSink(addr, deviceID, name string) *Sink {
	return &Sink{
		Addr:     addr,
		DeviceID: deviceID,
		Name:     name,
		filter:   NewClockFilter(DefaultClockConfig()),
		queue:    NewChunkQueue(),
		pending:  make(map[uint64]int64),
		batches:  make(map[string][]probeRecord),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// SetDropWindow sets how late a chunk may be and still be played instead of
// discarded. Wider = fewer gaps under jitter, at the cost of a little drift.
func (s *Sink) SetDropWindow(us int64) {
	s.mu.Lock()
	s.dropWinUS = us
	s.mu.Unlock()
}

// SetTrim shifts every scheduled deadline by trimUS. Negative values make this
// device speak earlier, which is how a follower compensates the capture latency
// of a source device that is playing its own copy.
func (s *Sink) SetTrim(trimUS int64) {
	s.mu.Lock()
	s.trimUS = trimUS
	s.mu.Unlock()
}

// EnableNativePlayback opens the local device directly. buffers controls how
// much audio may queue in the driver; fewer means tighter sync, more means
// more tolerance against network jitter.
func (s *Sink) EnableNativePlayback(buffers int) error {
	out, err := NewNativeOutput(48_000, 2, 960, buffers)
	if err != nil {
		return err
	}
	s.playMu.Lock()
	if s.out != nil {
		s.out.Close()
	}
	s.out = out
	s.playMu.Unlock()
	fmt.Printf("playback: %s (%d buffers, measured latency %dms)\n",
		out.Name(), buffers, out.LatencyUS()/1000)
	return nil
}

// outputLatencyUS reads the device queue live. The value drifts with buffer
// occupancy, so it is measured per chunk rather than cached at startup.
func (s *Sink) outputLatencyUS() int64 {
	s.playMu.Lock()
	out := s.out
	s.playMu.Unlock()
	if out == nil {
		return 0
	}
	return out.LatencyUS()
}

// EnablePlayback spawns the audio output helper and pipes decoded PCM into it.
func (s *Sink) EnablePlayback(python, script string) error {
	pyPath, err := exec.LookPath(python)
	if err != nil {
		return err
	}
	cmd := exec.Command(pyPath, script)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.playMu.Lock()
	s.playCmd = cmd
	s.playIn = stdin
	s.playMu.Unlock()
	return nil
}

// Dial opens the control connection ahead of Run, so a caller can decide
// whether to start the playback helper before committing to the stream.
func (s *Sink) Dial() error {
	if s.conn != nil {
		return nil
	}
	conn, err := net.DialTimeout("tcp", s.Addr, 3*time.Second)
	if err != nil {
		return err
	}
	s.conn = conn
	return nil
}

// Run connects, performs clock sync and consumes audio until Stop is called.
func (s *Sink) Run() error {
	if err := s.Dial(); err != nil {
		return err
	}
	conn := s.conn
	defer close(s.done)
	defer conn.Close()

	hello, err := NewEnvelope(MsgHello, Hello{
		DeviceID: s.DeviceID, Name: s.Name, Roles: []Role{RoleSink},
	})
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(hello)
	if err := WriteFrame(conn, FrameControl, raw); err != nil {
		return err
	}

	go s.probeLoop()
	go s.playLoop()
	go s.statsLoop()

	for {
		kind, payload, err := ReadFrame(conn)
		if err != nil {
			select {
			case <-s.stop:
				return nil
			default:
				return err
			}
		}
		switch kind {
		case FrameControl:
			s.handleControl(payload)
		case FrameAudio:
			s.handleAudio(payload)
		}
	}
}

// Stop terminates the receive loop.
func (s *Sink) Stop() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.playMu.Lock()
	if s.playIn != nil {
		_ = s.playIn.Close()
		s.playIn = nil
	}
	if s.playCmd != nil && s.playCmd.Process != nil {
		_ = s.playCmd.Process.Kill()
		_ = s.playCmd.Wait()
		s.playCmd = nil
	}
	if s.out != nil {
		_ = s.out.Close()
		s.out = nil
	}
	s.playMu.Unlock()
	s.mu.Lock()
	if s.codec != nil {
		s.codec.Close()
		s.codec = nil
	}
	s.mu.Unlock()
}

func (s *Sink) sendControl(v any) error {
	env, err := NewEnvelope("", v)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return WriteFrame(s.conn, FrameControl, raw)
}

func (s *Sink) probeLoop() {
	// Converge fast first: five bursts 200ms apart give a usable offset within
	// a second instead of waiting one ticker period per sample.
	for i := 0; i < 5; i++ {
		select {
		case <-s.stop:
			return
		default:
		}
		s.sendProbeBurst()
		if i == 4 {
			break
		}
		select {
		case <-s.stop:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.sendProbeBurst()
		}
	}
}

func (s *Sink) sendProbeBurst() {
	s.mu.Lock()
	s.batchID++
	batch := fmt.Sprintf("b%d", s.batchID)
	s.mu.Unlock()

	for i := 0; i < 8; i++ {
		s.mu.Lock()
		s.seq++
		seq := s.seq
		t0 := NowMicros()
		s.pending[seq] = t0
		s.mu.Unlock()

		probe := TimeProbe{Seq: seq, T0: t0, ProbeGroupID: batch}
		env, err := NewEnvelope(MsgTimeProbe, probe)
		if err != nil {
			return
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return
		}
		s.writeMu.Lock()
		err = WriteFrame(s.conn, FrameControl, raw)
		s.writeMu.Unlock()
		if err != nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *Sink) handleControl(payload []byte) {
	s.mu.Lock()
	s.ctlCount++
	s.mu.Unlock()
	env, err := DecodeEnvelope(payload)
	if err != nil {
		return
	}
	switch env.Type {
	case MsgTimeProbe:
		var p TimeProbe
		if env.PayloadAs(&p) != nil {
			return
		}
		t4 := NowMicros()
		s.mu.Lock()
		t0, ok := s.pending[p.Seq]
		if ok {
			delete(s.pending, p.Seq)
		}
		s.mu.Unlock()
		if !ok {
			return
		}

		// NTP: T0=client send, T1=server recv, T2=server send, T3=client recv.
		measurement := ((p.T1 - t0) + (p.T2 - t4)) / 2
		maxError := ((t4 - t0) - (p.T2 - p.T1)) / 2
		if maxError < 1 {
			maxError = 1
		}
		rec := probeRecord{t0: t0, batch: p.ProbeGroupID, measurement: measurement, maxError: maxError, t3: t4}

		s.mu.Lock()
		s.batches[p.ProbeGroupID] = append(s.batches[p.ProbeGroupID], rec)
		ready := len(s.batches[p.ProbeGroupID]) >= 8
		var best probeRecord
		if ready {
			for i, r := range s.batches[p.ProbeGroupID] {
				if i == 0 || r.maxError < best.maxError {
					best = r
				}
			}
			delete(s.batches, p.ProbeGroupID)
		}
		s.mu.Unlock()

		if ready {
			s.filter.Update(best.measurement, best.maxError, best.t3)
		}

	case MsgStreamStop:
		s.mu.Lock()
		if s.codec != nil {
			s.codec.Close()
			s.codec = nil
		}
		s.gen = 0
		s.mu.Unlock()
		s.queue.Clear()
		fmt.Printf("stream stopped\n")

	case MsgStreamStart:
		var start StreamStart
		if env.PayloadAs(&start) == nil {
			s.mu.Lock()
			// The source re-announces the same generation whenever it adapts
			// the lead. Only a real format change may restart the decoder;
			// rebuilding it on a timing update would add an audible glitch.
			if s.codecName != start.Codec {
				if s.codec != nil {
					s.codec.Close()
					s.codec = nil
				}
				s.codecName = start.Codec
			}
			if start.Codec == "opus" && s.codec == nil {
				frameSize := int(start.SampleRate) * 20 / 1000
				codec, err := NewOpusCodec(start.SampleRate, start.Channels, frameSize, 256_000)
				if err != nil {
					s.mu.Unlock()
					fmt.Printf("opus decoder init failed: %v\n", err)
					return
				}
				s.codec = codec
			}
			s.leadUS = start.LeadMS * 1000
			s.gen = start.Generation
			s.mu.Unlock()
			// The source owns the drop window: every follower must use the same
			// tolerance or one device will play blocks another throws away.
			if start.DropMS > 0 {
				s.SetDropWindow(start.DropMS * 1000)
			}
			fmt.Printf("stream started: codec=%s rate=%d ch=%d lead=%dms drop=%dms gen=%d\n",
				start.Codec, start.SampleRate, start.Channels, start.LeadMS, start.DropMS, start.Generation)
		}
	}
}

func (s *Sink) handleAudio(payload []byte) {
	s.mu.Lock()
	s.audioSeen++
	s.mu.Unlock()
	h, body, err := DecodeAudioChunk(payload)
	if err != nil {
		return
	}
	s.mu.Lock()
	gen := s.gen
	lead := s.leadUS
	codecName := s.codecName
	codec := s.codec
	s.mu.Unlock()
	if gen != 0 && h.Generation != gen {
		return
	}
	// Without a clock estimate the play deadlines are meaningless; scheduling
	// then would just drop every chunk as late.
	if !s.filter.Ready() {
		return
	}

	// A missed stream_start must not mute the device: the room default is
	// pcm_s16le, so assume it and keep playing instead of dropping silence.
	if codecName == "" {
		codecName = "pcm_s16le"
	}
	if lead == 0 {
		lead = 60_000
	}

	var pcm []float32
	if codecName == "pcm_s16le" {
		pcm = S16LEToFloats(body)
	} else {
		if codec == nil {
			return
		}
		decoded, err := codec.Decode(body)
		if err != nil {
			return
		}
		pcm = decoded
	}
	var peak float32
	for _, v := range pcm {
		a := v
		if a < 0 {
			a = -a
		}
		if a > peak {
			peak = a
		}
	}

	// Deadlines describe when the sound must be *heard*. The device queue adds
	// its own delay, so schedule the write that much earlier.
	outLat := s.outputLatencyUS()
	localPlay := s.filter.ClientTime(h.SourceTSUS) + lead + s.trimUS - outLat
	s.mu.Lock()
	s.audioUsed++
	s.peak = peak
	s.mu.Unlock()
	s.queue.Insert(ScheduledChunk{
		PCM: pcm, PlayTimeUS: localPlay, OriginalTS: h.SourceTSUS, Generation: h.Generation,
	})
}

// playLoop drains due chunks frequently, like an audio callback would.
func (s *Sink) playLoop() {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			// A wider window plays slightly late chunks instead of throwing
			// them away; discarding them is what "audio drops out" sounds like.
			window := s.dropWinUS
			if window <= 0 {
				window = 50_000
			}
			for _, chunk := range s.queue.Due(NowMicros(), window) {
				lag := NowMicros() - chunk.PlayTimeUS
				s.mu.Lock()
				s.lagUS = lag
				s.mu.Unlock()
				s.writePCM(chunk.PCM)
			}
		}
	}
}

// sendSinkReport tells the source how this device is doing, which is what lets
// it tune the shared lead so nobody stutters.
func (s *Sink) sendSinkReport(played, drops uint64, queue, lagMS, leadMS int64) {
	if s.conn == nil {
		return
	}
	env, err := NewEnvelope(MsgSinkReport, SinkReport{
		DeviceID: s.DeviceID, Played: played, Drops: drops,
		Queue: queue, LagMS: lagMS, LeadMS: leadMS,
	})
	if err != nil {
		return
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = WriteFrame(s.conn, FrameControl, raw)
}

func (s *Sink) writePCM(pcm []float32) {
	if len(pcm) == 0 {
		return
	}
	s.playMu.Lock()
	out := s.out
	pipe := s.playIn
	s.playMu.Unlock()

	if out != nil {
		if err := out.Write(pcm); err != nil {
			select {
			case <-s.stop:
			default:
				fmt.Fprintf(os.Stderr, "playback failed: %v\n", err)
			}
			s.playMu.Lock()
			if s.out == out {
				_ = s.out.Close()
				s.out = nil
			}
			s.playMu.Unlock()
		}
		return
	}
	if pipe == nil {
		return
	}
	buf := make([]byte, len(pcm)*2)
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(FloatToS16(v)))
	}
	s.playMu.Lock()
	defer s.playMu.Unlock()
	if s.playIn == nil {
		return
	}
	if _, err := s.playIn.Write(buf); err != nil {
		select {
		case <-s.stop:
		default:
			fmt.Fprintf(os.Stderr, "playback write failed: %v\n", err)
		}
		s.playIn = nil
	}
}

func (s *Sink) statsLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.mu.Lock()
			peak := s.peak
			lag := s.lagUS
			lead := s.leadUS
			ctl := s.ctlCount
			seen := s.audioSeen
			used := s.audioUsed
			s.mu.Unlock()
			_, played, dropped, _ := s.queue.Stats()
			queue := int64(s.queue.Size())
			fmt.Printf("sink %s: queue=%d err=%dus drift=%.1fppm dropped=%d played=%d peak=%.3f lag=%dms lead=%dms ctl=%d audio=%d/%d\n",
				s.DeviceID, queue, s.filter.ErrorUS(), s.filter.DriftPPM(), dropped, played, peak, lag/1000, lead/1000, ctl, used, seen)
			s.sendSinkReport(played, dropped, queue, lag/1000, lead/1000)
		}
	}
}
