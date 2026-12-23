//go:build !linux

package main

import (
	"context"
	"os"
)

type portalSession struct {
	pwFile *os.File
	nodeID uint32
}

func startScreenCastPortal(_ context.Context) (*portalSession, error) {
	return nil, nil
}

func (p *portalSession) Close() {}
