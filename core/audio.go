// Copyright (c) 2026 CoResound contributors.
// CorrectionPlanner is a Go port of SendspinKit/SyncCorrection.swift (Apache-2.0).
// Frame-spreading approach inspired by snapcast/client/stream.cpp (GPL-3.0, read-only).

package core

import (
	"fmt"
	"math"
	"sync"
)

// CorrectionSchedule describes how often to insert or drop one frame.
// Zero means disabled. Reanchor means the error is too large to smooth.
type CorrectionSchedule struct {
	InsertEveryNFrames uint32
	DropEveryNFrames   uint32
	Reanchor           bool
}

func (s CorrectionSchedule) IsCorrecting() bool {
	return s.InsertEveryNFrames > 0 || s.DropEveryNFrames > 0 || s.Reanchor
}

// CorrectionPlanner converts sync error into a correction cadence.
// It is deliberately pure and stateless, so it is easy to unit test.
type CorrectionPlanner struct {
	DeadbandUS          int64
	EngageUS            int64
	ReanchorThresholdUS int64
	TargetSeconds       float64
	MaxSpeedCorrection  float64
}

// DefaultCorrectionPlanner returns the SendspinKit-tuned constants.
func DefaultCorrectionPlanner() CorrectionPlanner {
	return CorrectionPlanner{
		DeadbandUS:          1_500,
		EngageUS:            3_000,
		ReanchorThresholdUS: 500_000,
		TargetSeconds:       2.0,
		MaxSpeedCorrection:  0.04,
	}
}

// Plan returns a correction schedule. Positive error means we are behind and
// must drop frames; negative error means we are ahead and must insert frames.
func (p CorrectionPlanner) Plan(errorUS int64, sampleRate uint32, currentlyCorrecting bool) CorrectionSchedule {
	if sampleRate == 0 {
		return CorrectionSchedule{}
	}

	absErr := errorUS
	if absErr < 0 {
		if absErr == math.MinInt64 {
			return CorrectionSchedule{Reanchor: true}
		}
		absErr = -absErr
	}

	threshold := p.EngageUS
	if currentlyCorrecting {
		threshold = p.DeadbandUS
	}
	if absErr <= threshold {
		return CorrectionSchedule{}
	}
	if absErr >= p.ReanchorThresholdUS {
		return CorrectionSchedule{Reanchor: true}
	}

	rate := float64(sampleRate)
	framesError := float64(errorUS) * rate / 1_000_000.0
	desired := math.Abs(framesError) / p.TargetSeconds
	maxPerSec := rate * p.MaxSpeedCorrection
	perSec := math.Min(desired, maxPerSec)
	if perSec <= 0 {
		return CorrectionSchedule{}
	}

	interval := uint32(math.Round(rate / perSec))
	if interval < 1 {
		interval = 1
	}
	if errorUS > 0 {
		return CorrectionSchedule{DropEveryNFrames: interval}
	}
	return CorrectionSchedule{InsertEveryNFrames: interval}
}

// ResampleFrames adjusts a buffer by frames while keeping the output length fixed.
// correction > 0 drops frames; correction < 0 inserts (duplicates) frames.
// Source is expected to hold frames+correction frames of interleaved PCM.
func ResampleFrames(pcm []float32, frames int, channels int, correction int) ([]float32, error) {
	if frames <= 0 || channels <= 0 {
		return nil, fmt.Errorf("frames and channels must be positive")
	}
	sourceFrames := frames + correction
	if sourceFrames <= 0 {
		return nil, fmt.Errorf("correction too large")
	}
	need := sourceFrames * channels
	if len(pcm) < need {
		return nil, fmt.Errorf("need %d samples, got %d", need, len(pcm))
	}
	if correction == 0 {
		return pcm[:frames*channels], nil
	}

	out := make([]float32, frames*channels)
	for j := 0; j < frames; j++ {
		src := j * sourceFrames / frames // uniform spread of drops/duplicates
		copy(out[j*channels:(j+1)*channels], pcm[src*channels:(src+1)*channels])
	}
	return out, nil
}

// ScheduledChunk is a PCM block with its local playback deadline.
type ScheduledChunk struct {
	PCM        []float32
	PlayTimeUS int64
	OriginalTS int64
	Generation uint64
}

// ChunkQueue is a timestamp-ordered queue with O(log n) insertion and no
// removeFirst() on the hot path. It is safe for concurrent use: the network
// reader inserts while the playback loop drains.
type ChunkQueue struct {
	mu          sync.Mutex
	q           []ScheduledChunk
	readIndex   int
	Received    uint64
	Played      uint64
	Dropped     uint64
	DroppedLate uint64
}

func NewChunkQueue() *ChunkQueue { return &ChunkQueue{} }

// Insert adds a chunk in monotonic play-time order.
func (q *ChunkQueue) Insert(c ScheduledChunk) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lo, hi := q.readIndex, len(q.q)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if q.q[mid].PlayTimeUS < c.PlayTimeUS {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	q.q = append(q.q, ScheduledChunk{})
	copy(q.q[lo+1:], q.q[lo:])
	q.q[lo] = c
	q.Received++
}

// Due returns all chunks whose play time is within now+window.
// Chunks earlier than now-window are counted as late and dropped.
func (q *ChunkQueue) Due(nowUS, windowUS int64) []ScheduledChunk {
	q.mu.Lock()
	defer q.mu.Unlock()
	var due []ScheduledChunk
	for q.readIndex < len(q.q) {
		c := q.q[q.readIndex]
		if c.PlayTimeUS > nowUS+windowUS {
			break
		}
		q.readIndex++
		if c.PlayTimeUS < nowUS-windowUS {
			q.Dropped++
			q.DroppedLate++
			continue
		}
		q.Played++
		due = append(due, c)
	}
	q.compactIfNeeded()
	return due
}

// Size returns the number of unconsumed chunks.
func (q *ChunkQueue) Size() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.q) - q.readIndex
}

// Clear discards all queued chunks.
func (q *ChunkQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.q = nil
	q.readIndex = 0
}

// Stats returns a consistent snapshot of the counters.
func (q *ChunkQueue) Stats() (received, played, dropped, late uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.Received, q.Played, q.Dropped, q.DroppedLate
}

func (q *ChunkQueue) compactIfNeeded() {
	if q.readIndex > len(q.q)/2 && q.readIndex > 0 {
		q.q = append([]ScheduledChunk(nil), q.q[q.readIndex:]...)
		q.readIndex = 0
	}
}
