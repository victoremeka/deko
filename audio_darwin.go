//go:build darwin

package main

import (
	"context"
	"errors"
	"sync"

	"github.com/pion/webrtc/v4"
)

func startAudioCapture(_ context.Context, _ *sync.WaitGroup, _ *webrtc.TrackLocalStaticRTP) error {
	return errors.New("system audio loopback is not built in on macOS")
}
