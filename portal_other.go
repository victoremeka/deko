//go:build !linux

package main

import (
	"context"
	"errors"
	"os"
)

type portalSession struct {
	pwFile *os.File
	nodeID uint32
}

func startScreenCastPortal(_ context.Context) (*portalSession, error) {
	return nil, errors.New("XDG ScreenCast portal capture is only supported on Linux Wayland (use -test for pattern testing)")
}

func (p *portalSession) Close() {}
