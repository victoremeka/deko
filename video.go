package main

import (
	"fmt"
	"io"
	"log"
	"math"
	"sync"
	"time"
)

const (
	keyframeMinInterval = 150 * time.Millisecond
	bitrateMinInterval  = 500 * time.Millisecond
	bitrateMinDeltaFrac = 0.12
	udpReadBufBytes     = 2 * 1024 * 1024
	rtpPacketBufSize    = 1600
	fanoutQueueDepth    = 256
	subprocessWaitDelay = 2 * time.Second
)

type captureConfig struct {
	Width      int
	Height     int
	FPS        int
	Bitrate    int
	MinBitrate int
	TestSrc    bool
	Portal     *portalSession
}

type encoderBackend interface {
	ForceKeyframe()
	SetBitrate(kbps int)
	Close()
}

type stdinEncoderBackend struct {
	stdin io.WriteCloser
}

func (s *stdinEncoderBackend) ForceKeyframe() {
	if s.stdin != nil {
		_, _ = io.WriteString(s.stdin, "KEYFRAME\n")
	}
}

func (s *stdinEncoderBackend) SetBitrate(kbps int) {
	if s.stdin != nil {
		_, _ = fmt.Fprintf(s.stdin, "BITRATE %d\n", kbps)
	}
}

func (s *stdinEncoderBackend) Close() {
	if s.stdin != nil {
		_, _ = io.WriteString(s.stdin, "QUIT\n")
		_ = s.stdin.Close()
		s.stdin = nil
	}
}

// encoderController sends rate-limited keyframe and bitrate commands to the active encoder.
type encoderController struct {
	mu         sync.Mutex
	backend    encoderBackend
	lastKF     time.Time
	lastBR     time.Time
	curBitrate int
	minBitrate int
	maxBitrate int
}

func newEncoderController(stdin io.WriteCloser, minKbps, maxKbps int) *encoderController {
	return newEncoderControllerWithBackend(&stdinEncoderBackend{stdin: stdin}, minKbps, maxKbps)
}

func newEncoderControllerWithBackend(backend encoderBackend, minKbps, maxKbps int) *encoderController {
	if minKbps < minBitrateFloorKbps {
		minKbps = minBitrateFloorKbps
	}
	if maxKbps < minKbps {
		maxKbps = minKbps
	}
	return &encoderController{
		backend:    backend,
		curBitrate: maxKbps,
		minBitrate: minKbps,
		maxBitrate: maxKbps,
	}
}

func (e *encoderController) RequestKeyframe(reason string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend == nil || time.Since(e.lastKF) < keyframeMinInterval {
		return
	}
	e.lastKF = time.Now()
	e.backend.ForceKeyframe()
	log.Printf("[enc] forced instant IDR keyframe (%s)", reason)
}

func (e *encoderController) SetTargetBitrate(bps int) {
	if e == nil || bps <= 0 {
		return
	}
	kbps := bps / 1000
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend == nil {
		return
	}
	if kbps < e.minBitrate {
		kbps = e.minBitrate
	}
	if kbps > e.maxBitrate {
		kbps = e.maxBitrate
	}
	if time.Since(e.lastBR) < bitrateMinInterval {
		return
	}
	if e.curBitrate > 0 {
		delta := math.Abs(float64(kbps-e.curBitrate)) / float64(e.curBitrate)
		if delta < bitrateMinDeltaFrac {
			return
		}
	}
	e.curBitrate = kbps
	e.lastBR = time.Now()
	e.backend.SetBitrate(kbps)
	log.Printf("[gcc] adapted encoder bitrate -> %d kbps", kbps)
}

func (e *encoderController) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend != nil {
		e.backend.Close()
		e.backend = nil
	}
}
