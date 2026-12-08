// Copyright 2025 Sendspin Contributors
// Copyright 2026 CoResound contributors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// This file is a Go port of the two-dimensional Kalman time filter from
// Sendspin/time-filter (Apache-2.0), using the tuned defaults documented in
// SendspinKit/SendspinTimeFilter.swift (Apache-2.0). See NOTICE.md.

package core

import (
	"math"
	"sync"
)

// ClockConfig controls the Kalman filter. Units are microseconds.
//
// The defaults are the tuned Swift values, NOT the C++ header defaults.
// A nonzero DriftProcessStdDev makes drift covariance grow by dt*q each step;
// the driftCov*dt^2 term then dominates measurement variance and pins the
// filter to single-sample learning. SendspinKit documents this explicitly.
type ClockConfig struct {
	ProcessStdDev              float64
	DriftProcessStdDev         float64
	ForgetFactor               float64
	AdaptiveCutoff             float64 // fraction of maxError (Swift semantics)
	MinSamples                 uint8
	DriftSignificanceThreshold float64
	MaxErrorScale              float64
}

// DefaultClockConfig returns the tuned configuration used by SendspinKit.
func DefaultClockConfig() ClockConfig {
	return ClockConfig{
		ProcessStdDev:              0.01,
		DriftProcessStdDev:         0.0,
		ForgetFactor:               1.001,
		AdaptiveCutoff:             0.75,
		MinSamples:                 100,
		DriftSignificanceThreshold: 2.0,
		MaxErrorScale:              0.5,
	}
}

// ClockFilter tracks clock offset and drift with a 2D Kalman filter.
// State vector: [offset, drift], transition F = [1 dt; 0 1].
type ClockFilter struct {
	mu sync.Mutex

	lastUpdate int64
	offset     float64
	drift      float64

	offsetCov      float64
	offsetDriftCov float64
	driftCov       float64

	processVar      float64
	driftProcessVar float64
	forgetVarFactor float64
	adaptiveCutoff  float64
	driftSigSq      float64
	maxErrorScale   float64
	minSamples      uint8

	useDrift bool
	count    uint8
}

// NewClockFilter creates a filter in the uninitialized state.
func NewClockFilter(cfg ClockConfig) *ClockFilter {
	f := &ClockFilter{
		processVar:      cfg.ProcessStdDev * cfg.ProcessStdDev,
		driftProcessVar: cfg.DriftProcessStdDev * cfg.DriftProcessStdDev,
		forgetVarFactor: cfg.ForgetFactor * cfg.ForgetFactor,
		adaptiveCutoff:  cfg.AdaptiveCutoff,
		driftSigSq:      cfg.DriftSignificanceThreshold * cfg.DriftSignificanceThreshold,
		maxErrorScale:   cfg.MaxErrorScale,
		minSamples:      cfg.MinSamples,
	}
	f.Reset()
	return f
}

// Reset clears all state. The next Update establishes a new baseline.
func (f *ClockFilter) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count = 0
	f.lastUpdate = 0
	f.offset = 0
	f.drift = 0
	f.offsetCov = math.Inf(1)
	f.offsetDriftCov = 0
	f.driftCov = 0
	f.useDrift = false
}

// Update feeds one NTP-style measurement into the filter.
//
// measurement = ((T2-T1) + (T3-T4)) / 2 in microseconds.
// maxError    = ((T4-T1) - (T3-T2)) / 2 in microseconds (RTT/2), floored to 1us.
// timeAdded   = local monotonic timestamp when the measurement was taken.
func (f *ClockFilter) Update(measurement int64, maxError int64, timeAdded int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.count > 0 && timeAdded <= f.lastUpdate {
		return false // non-monotonic sample, ignore
	}
	if maxError < 1 {
		maxError = 1 // avoid zero-variance NaN on localhost
	}

	dt := float64(timeAdded - f.lastUpdate)
	f.lastUpdate = timeAdded

	updateStdDev := float64(maxError) * f.maxErrorScale
	measVar := updateStdDev * updateStdDev

	// First sample establishes the offset baseline.
	if f.count == 0 {
		f.count = 1
		f.offset = float64(measurement)
		f.offsetCov = measVar
		f.drift = 0
		return true
	}

	// Second sample gives a finite-difference drift estimate.
	if f.count == 1 {
		f.count = 2
		f.drift = (float64(measurement) - f.offset) / dt
		f.offset = float64(measurement)
		f.driftCov = (f.offsetCov + measVar) / (dt * dt)
		f.offsetCov = measVar
		return true
	}

	// Predict.
	offsetPred := f.offset + f.drift*dt
	newDriftCov := f.driftCov + dt*f.driftProcessVar
	newOffsetDriftCov := f.offsetDriftCov + f.driftCov*dt
	newOffsetCov := f.offsetCov + 2*f.offsetDriftCov*dt + f.driftCov*dt*dt + dt*f.processVar

	residual := float64(measurement) - offsetPred
	cutoff := float64(maxError) * f.adaptiveCutoff

	if f.count < f.minSamples {
		f.count++
	} else if math.Abs(residual) > cutoff {
		newDriftCov *= f.forgetVarFactor
		newOffsetDriftCov *= f.forgetVarFactor
		newOffsetCov *= f.forgetVarFactor
	}

	// Update.
	uncertainty := 1.0 / (newOffsetCov + measVar)
	offsetGain := newOffsetCov * uncertainty
	driftGain := newOffsetDriftCov * uncertainty

	f.offset = offsetPred + offsetGain*residual
	f.drift += driftGain * residual
	f.driftCov = newDriftCov - driftGain*newOffsetDriftCov
	f.offsetDriftCov = newOffsetDriftCov - driftGain*newOffsetCov
	f.offsetCov = newOffsetCov - offsetGain*newOffsetCov

	f.useDrift = f.drift*f.drift > f.driftSigSq*f.driftCov
	return true
}

// ServerTime converts a local monotonic timestamp to the source/server clock domain.
func (f *ClockFilter) ServerTime(clientTime int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	effDrift := 0.0
	if f.useDrift {
		effDrift = f.drift
	}
	off := f.offset + effDrift*float64(clientTime-f.lastUpdate)
	return clientTime + int64(math.Round(off))
}

// ClientTime converts a source/server timestamp to the local monotonic clock domain.
func (f *ClockFilter) ClientTime(serverTime int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	effDrift := 0.0
	if f.useDrift {
		effDrift = f.drift
	}
	return int64(math.Round((float64(serverTime) - f.offset + effDrift*float64(f.lastUpdate)) / (1.0 + effDrift)))
}

// ErrorUS returns the estimated offset standard deviation in microseconds.
// Before the first measurement the covariance is infinite, which must not be
// reported as a huge number (int64(+Inf) is undefined in Go).
func (f *ClockFilter) ErrorUS() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count == 0 || math.IsInf(f.offsetCov, 0) || math.IsNaN(f.offsetCov) {
		return 0
	}
	return int64(math.Round(math.Sqrt(f.offsetCov)))
}

// Samples returns how many measurements have been folded into the filter.
func (f *ClockFilter) Samples() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int(f.count)
}

// Ready reports whether the offset estimate is usable for scheduling. One
// sample already pins the offset to within half an RTT; two is safer.
func (f *ClockFilter) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count >= 2
}

// DriftPPM returns the estimated drift in parts per million, if significant.
func (f *ClockFilter) DriftPPM() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.useDrift {
		return 0
	}
	return f.drift * 1e6
}
