// Copyright (c) 2026 CoResound contributors.
// Native Windows playback through winmm waveOut, so the sink needs no Python,
// no PyAudio and no other runtime installed.
//
// The output latency is measured with waveOutGetPosition instead of guessed:
// devices differ, buffer sizes differ, and any error here turns directly into a
// timing offset between the machines in the room.

//go:build windows

package core

import (
	"encoding/binary"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	waveMapper       = 0xFFFFFFFF
	waveFormatPCM    = 1
	whdrDone         = 0x00000001
	callbackNull     = 0
	mmsysErrNoError  = 0
	timeBytes        = 4 // MMTIME flag: report the position in bytes
	waveOutPollSleep = 2 * time.Millisecond
)

var (
	winmm                    = syscall.NewLazyDLL("winmm.dll")
	procWaveOutOpen          = winmm.NewProc("waveOutOpen")
	procWaveOutClose         = winmm.NewProc("waveOutClose")
	procWaveOutPrepareHeader = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepareHdr  = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite         = winmm.NewProc("waveOutWrite")
	procWaveOutReset         = winmm.NewProc("waveOutReset")
	procWaveOutGetPosition   = winmm.NewProc("waveOutGetPosition")
)

// waveFormatEx mirrors WAVEFORMATEX (18 bytes).
type waveFormatEx struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16
}

// waveHdr mirrors WAVEHDR. Field order and padding match the 64-bit layout.
type waveHdr struct {
	lpData          *byte
	dwBufferLength  uint32
	dwBytesRecorded uint32
	dwUser          uintptr
	dwFlags         uint32
	dwLoops         uint32
	lpNext          *waveHdr
	reserved        uintptr
}

// mmTime mirrors MMTIME. For TIME_BYTES the union carries a byte count.
type mmTime struct {
	wType uint32
	value uint32
	rest  [12]byte
}

// WaveOut is a small streaming player backed by waveOut.
type WaveOut struct {
	handle   uintptr
	format   waveFormatEx
	buffers  [][]byte
	headers  []waveHdr
	written  []bool
	next     int
	frameLen int
	closed   bool

	mu           sync.Mutex
	writtenBytes uint64
	bytesPerSec  uint64
	latencyUS    int64
}

func newNativeOutput(sampleRate, channels, frames, buffers int) (AudioOutput, error) {
	if channels <= 0 || frames <= 0 {
		return nil, fmt.Errorf("invalid audio format")
	}
	if buffers < 2 {
		buffers = 2
	}
	w := &WaveOut{
		frameLen:    frames * channels * 2,
		buffers:     make([][]byte, buffers),
		headers:     make([]waveHdr, buffers),
		written:     make([]bool, buffers),
		bytesPerSec: uint64(sampleRate * channels * 2),
	}
	w.format = waveFormatEx{
		formatTag:      waveFormatPCM,
		channels:       uint16(channels),
		samplesPerSec:  uint32(sampleRate),
		avgBytesPerSec: uint32(sampleRate * channels * 2),
		blockAlign:     uint16(channels * 2),
		bitsPerSample:  16,
	}

	ret, _, _ := procWaveOutOpen.Call(
		uintptr(unsafe.Pointer(&w.handle)),
		uintptr(waveMapper),
		uintptr(unsafe.Pointer(&w.format)),
		0, 0, callbackNull,
	)
	if uint32(ret) != mmsysErrNoError {
		return nil, fmt.Errorf("waveOutOpen failed (code %d): no playback device?", uint32(ret))
	}

	for i := range w.buffers {
		w.buffers[i] = make([]byte, w.frameLen)
	}
	// One frame of queued audio is unavoidable even at start.
	w.latencyUS = int64(frames) * 1_000_000 / int64(sampleRate)
	return w, nil
}

// Name describes the backend for logs.
func (w *WaveOut) Name() string { return "waveOut (local device)" }

// LatencyUS returns the measured device queue: bytes handed to the driver minus
// bytes it reports having played.
func (w *WaveOut) LatencyUS() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.handle == 0 || w.bytesPerSec == 0 {
		return w.latencyUS
	}
	var mt mmTime
	mt.wType = timeBytes
	ret, _, _ := procWaveOutGetPosition.Call(
		w.handle, uintptr(unsafe.Pointer(&mt)), unsafe.Sizeof(mt))
	if uint32(ret) != mmsysErrNoError {
		return w.latencyUS
	}
	played := uint64(mt.value)
	if played > w.writtenBytes {
		return 0
	}
	queued := w.writtenBytes - played
	lat := int64(queued * 1_000_000 / w.bytesPerSec)
	if lat < 0 {
		lat = 0
	}
	// Smooth it; the raw value jitters by a block boundary.
	w.latencyUS = (w.latencyUS*2 + lat) / 3
	return w.latencyUS
}

// Write plays one frame, blocking until a hardware buffer frees up.
func (w *WaveOut) Write(pcm []float32) error {
	if w.closed || w.handle == 0 {
		return fmt.Errorf("output closed")
	}
	idx := w.next
	buf := w.buffers[idx]
	hdr := &w.headers[idx]

	// Wait for this slot to finish playing. This is what paces the caller.
	for w.written[idx] && hdr.dwFlags&whdrDone == 0 {
		if w.closed {
			return fmt.Errorf("output closed")
		}
		time.Sleep(waveOutPollSleep)
	}

	if w.written[idx] {
		_, _, _ = procWaveOutUnprepareHdr.Call(w.handle, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
		w.written[idx] = false
	}

	n := len(pcm)
	if n*2 > len(buf) {
		n = len(buf) / 2
	}
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(FloatToS16(pcm[i])))
	}

	hdr.lpData = &buf[0]
	hdr.dwBufferLength = uint32(n * 2)
	hdr.dwBytesRecorded = 0
	hdr.dwFlags = 0
	hdr.dwLoops = 0

	if ret, _, _ := procWaveOutPrepareHeader.Call(w.handle, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr)); uint32(ret) != mmsysErrNoError {
		return fmt.Errorf("waveOutPrepareHeader failed (%d)", uint32(ret))
	}
	if ret, _, _ := procWaveOutWrite.Call(w.handle, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr)); uint32(ret) != mmsysErrNoError {
		return fmt.Errorf("waveOutWrite failed (%d)", uint32(ret))
	}
	w.mu.Lock()
	w.writtenBytes += uint64(n * 2)
	w.mu.Unlock()
	w.written[idx] = true
	w.next = (idx + 1) % len(w.buffers)
	return nil
}

// Close flushes and releases the device.
func (w *WaveOut) Close() error {
	if w.closed || w.handle == 0 {
		return nil
	}
	w.closed = true
	_, _, _ = procWaveOutReset.Call(w.handle)
	for i := range w.headers {
		if w.written[i] {
			_, _, _ = procWaveOutUnprepareHdr.Call(w.handle, uintptr(unsafe.Pointer(&w.headers[i])), unsafe.Sizeof(w.headers[i]))
			w.written[i] = false
		}
	}
	_, _, _ = procWaveOutClose.Call(w.handle)
	w.handle = 0
	return nil
}
