//go:build darwin && cgo

package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestDarwinVideoToolboxTestPattern(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			ClockRate:   90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e02a",
		},
		"video",
		"deko-video",
	)
	if err != nil {
		t.Fatal(err)
	}

	fb := newFrameBroadcaster(4)
	cl := &wsClient{ch: make(chan []byte, 16), needKeyframe: true}
	fb.mu.Lock()
	fb.clients[cl] = struct{}{}
	fb.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	encName, ctrl, err := startVideoCapture(ctx, &wg, captureConfig{
		Width:      640,
		Height:     360,
		FPS:        30,
		Bitrate:    1500,
		MinBitrate: 500,
		TestSrc:    true,
	}, track, fb)
	if err != nil {
		t.Fatalf("startVideoCapture(darwin test): %v", err)
	}
	t.Logf("macOS encoder: %s", encName)

	// Exercise live keyframe + bitrate control while VideoToolbox is actively encoding.
	ctrl.RequestKeyframe("test")
	ctrl.SetTargetBitrate(1_000_000)

	gotKey := false
	gotDelta := false
	deadline := time.After(4 * time.Second)
	for !(gotKey && gotDelta) {
		select {
		case frame := <-cl.ch:
			if len(frame) <= wsFrameHeaderBytes {
				t.Fatalf("short frame: %d", len(frame))
			}
			if frame[0]&1 == 1 {
				gotKey = true
			} else {
				gotDelta = true
			}
		case <-deadline:
			cancel()
			wg.Wait()
			t.Fatalf("timed out waiting for VideoToolbox frames (gotKey=%v, gotDelta=%v)", gotKey, gotDelta)
		}
	}

	cancel()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for macOS capture shutdown")
	}
}
