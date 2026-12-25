//go:build darwin && !cgo

package main

import (
	"context"
	"errors"
	"sync"

	"github.com/pion/webrtc/v4"
)

func preflightDependencies() error {
	return errors.New("macOS build requires CGO_ENABLED=1 for native VideoToolbox capture")
}

func startVideoCapture(
	_ context.Context,
	_ *sync.WaitGroup,
	_ captureConfig,
	_ *webrtc.TrackLocalStaticRTP,
	_ *frameBroadcaster,
) (string, *encoderController, error) {
	return "", nil, preflightDependencies()
}
