//go:build darwin && cgo

package main

/*
#cgo darwin CFLAGS: -fobjc-arc -mmacosx-version-min=11.0
#cgo darwin LDFLAGS: -mmacosx-version-min=11.0 -framework AVFoundation -framework CoreMedia -framework CoreVideo -framework VideoToolbox -framework CoreGraphics -framework Foundation
#include "capture_darwin.h"
*/
import "C"

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

type darwinFrame struct {
	au     []byte // immutable once created; shared read-only across fan-out consumers
	isKey  bool
	pts90k uint32
}

type darwinStream struct {
	webrtcCh       chan darwinFrame
	webcodecsCh    chan darwinFrame
	rtcNeedKey     atomic.Bool
	wcNeedKey      atomic.Bool
	requestKeyOnce atomic.Pointer[func(string)]
}

func enqueueDarwinFrame(ch chan darwinFrame, needKey *atomic.Bool, f darwinFrame, reqKF func(string)) {
	if needKey.Load() {
		if !f.isKey {
			return
		}
		needKey.Store(false)
	}
	select {
	case ch <- f:
		return
	default:
	}

	// Channel saturated: drain stale frames; keep keyframes or force a fresh IDR.
	for {
		select {
		case <-ch:
		default:
			goto drained
		}
	}
drained:
	if f.isKey {
		select {
		case ch <- f:
			return
		default:
		}
	}
	needKey.Store(true)
	if reqKF != nil {
		go reqKF("capture fanout overflow")
	}
}

//export dekoDarwinOnFrame
func dekoDarwinOnFrame(handle C.uintptr_t, data *C.uint8_t, length C.int, isKey C.int, pts90k C.uint32_t) {
	if data == nil || length <= 0 {
		return
	}
	s, ok := cgo.Handle(handle).Value().(*darwinStream)
	if !ok || s == nil {
		return
	}
	au := C.GoBytes(unsafe.Pointer(data), length)
	f := darwinFrame{
		au:     au,
		isKey:  isKey != 0,
		pts90k: uint32(pts90k),
	}

	var reqKF func(string)
	if fn := s.requestKeyOnce.Load(); fn != nil {
		reqKF = *fn
	}

	enqueueDarwinFrame(s.webrtcCh, &s.rtcNeedKey, f, reqKF)
	if s.webcodecsCh != nil {
		enqueueDarwinFrame(s.webcodecsCh, &s.wcNeedKey, f, reqKF)
	}
}

type darwinEncoderBackend struct {
	mu     sync.Mutex
	ctx    *C.deko_mac_ctx
	handle cgo.Handle
}

func (b *darwinEncoderBackend) ForceKeyframe() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx != nil {
		C.deko_mac_force_keyframe(b.ctx)
	}
}

func (b *darwinEncoderBackend) SetBitrate(kbps int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx != nil {
		C.deko_mac_set_bitrate(b.ctx, C.int(kbps))
	}
}

func (b *darwinEncoderBackend) Close() {
	b.mu.Lock()
	c := b.ctx
	h := b.handle
	b.ctx = nil
	b.handle = 0
	b.mu.Unlock()

	if c != nil {
		C.deko_mac_stop(c)
	}
	if h != 0 {
		h.Delete()
	}
}

func preflightDependencies() error {
	return nil
}

func randomUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:])
	if v == 0 {
		return 0x12345678
	}
	return v
}

func startVideoCapture(
	ctx context.Context,
	wg *sync.WaitGroup,
	cfg captureConfig,
	track *webrtc.TrackLocalStaticRTP,
	frames *frameBroadcaster,
) (string, *encoderController, error) {
	stream := &darwinStream{
		webrtcCh: make(chan darwinFrame, 16),
	}
	if frames != nil {
		stream.webcodecsCh = make(chan darwinFrame, 16)
	}

	handle := cgo.NewHandle(stream)
	testFlag := 0
	if cfg.TestSrc {
		testFlag = 1
	}

	var errBuf [256]C.char
	var usingHW C.int
	macCtx := C.deko_mac_start(
		C.uintptr_t(handle),
		C.int(cfg.Width),
		C.int(cfg.Height),
		C.int(cfg.FPS),
		C.int(cfg.Bitrate),
		C.int(testFlag),
		C.uint32_t(randomUint32()),
		&usingHW,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if macCtx == nil {
		handle.Delete()
		return "", nil, errors.New(C.GoString(&errBuf[0]))
	}

	backend := &darwinEncoderBackend{ctx: macCtx, handle: handle}
	ctrl := newEncoderControllerWithBackend(backend, cfg.MinBitrate, cfg.Bitrate)
	reqFn := ctrl.RequestKeyframe
	stream.requestKeyOnce.Store(&reqFn)

	encoderName := "Apple VideoToolbox"
	if usingHW == 0 {
		encoderName = "Apple VideoToolbox (SW)"
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		ctrl.Close()
		close(stream.webrtcCh)
		if stream.webcodecsCh != nil {
			close(stream.webcodecsCh)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		payloader := &codecs.H264Payloader{}
		seq := rtp.NewRandomSequencer()
		ssrc := randomUint32()
		var pkts uint64
		lastLog := time.Now()

		for f := range stream.webrtcCh {
			payloads := payloader.Payload(1200, f.au)
			for i, pl := range payloads {
				pkt := &rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: seq.NextSequenceNumber(),
						Timestamp:      f.pts90k,
						SSRC:           ssrc,
						Marker:         i == len(payloads)-1,
					},
					Payload: pl,
				}
				if err := track.WriteRTP(pkt); err != nil && ctx.Err() == nil {
					log.Printf("[video] rtp write error: %v", err)
				}
				pkts++
			}
			if time.Since(lastLog) >= 5*time.Second {
				log.Printf("[video] %d RTP packets forwarded", pkts)
				lastLog = time.Now()
			}
		}
	}()

	if stream.webcodecsCh != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range stream.webcodecsCh {
				frames.PushAnnexB(f.au, f.isKey)
			}
		}()
	}

	return encoderName, ctrl, nil
}
