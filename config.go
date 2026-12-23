package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// version is injected at build time via -ldflags "-X main.version=v1.0.0".
var version = "dev"

const (
	defaultHTTPPort     = 8080
	defaultTLSPort      = 8443
	defaultWidth        = 1920
	defaultHeight       = 1080
	defaultFPS          = 60
	defaultBitrateKbps  = 4000
	defaultMinBitrate   = 1500
	defaultMaxDelayMs   = 50
	defaultMaxViewers   = 8
	minVideoWidth       = 160
	minVideoHeight      = 120
	maxVideoDimension   = 7680
	minBitrateFloorKbps = 100
	maxBitrateCapKbps   = 50000
	maxPlayoutDelayMs   = 1000
	maxOfferBodyBytes   = 64 * 1024
)

// Config holds runtime settings for deko.
type Config struct {
	Port        int
	TLSPort     int
	Width       int
	Height      int
	FPS         int
	Bitrate     int
	MinBitrate  int
	MaxDelayMs  int
	MaxViewers  int
	Audio       bool
	TestSrc     bool
	NoQR        bool
	NoAuth      bool
	Token       string
	TLSCertPath string
	TLSKeyPath  string
	ShowVersion bool
}

func parseFlags(args []string, stderr io.Writer) (Config, error) {
	fs := flag.NewFlagSet("deko", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg Config
	fs.IntVar(&cfg.Port, "port", defaultHTTPPort, "HTTP port (WebRTC — universal)")
	fs.IntVar(&cfg.TLSPort, "tls-port", defaultTLSPort, "HTTPS port (WebCodecs + WebRTC, 0 to disable)")
	fs.IntVar(&cfg.Width, "width", defaultWidth, "Output video width (even number)")
	fs.IntVar(&cfg.Height, "height", defaultHeight, "Output video height (even number)")
	fs.IntVar(&cfg.FPS, "fps", defaultFPS, "Target framerate (1-240)")
	fs.IntVar(&cfg.Bitrate, "bitrate", defaultBitrateKbps, "Max H.264 CBR bitrate in kbps (GCC adapts up to this ceiling)")
	fs.IntVar(&cfg.MinBitrate, "min-bitrate", defaultMinBitrate, "Min H.264 bitrate floor in kbps for GCC congestion control")
	fs.IntVar(&cfg.MaxDelayMs, "max-delay", defaultMaxDelayMs, "WebRTC playout-delay max in ms (min=0ms; 50=smooth on 2.4GHz, 10-20=5GHz/LAN)")
	fs.IntVar(&cfg.MaxViewers, "max-viewers", defaultMaxViewers, "Maximum concurrent viewers per transport (WebRTC / WebCodecs)")
	fs.BoolVar(&cfg.Audio, "audio", true, "Stream system audio (Opus 48kHz)")
	fs.BoolVar(&cfg.TestSrc, "test", false, "Use animated test pattern instead of screen capture")
	fs.BoolVar(&cfg.NoQR, "no-qr", false, "Disable terminal QR code")
	fs.BoolVar(&cfg.NoAuth, "no-auth", false, "Disable session access token (trusted LAN only)")
	fs.StringVar(&cfg.Token, "token", "", "Custom session access token (auto-generated when empty and auth enabled)")
	fs.StringVar(&cfg.TLSCertPath, "tls-cert", "", "Path to custom PEM TLS certificate (optional)")
	fs.StringVar(&cfg.TLSKeyPath, "tls-key", "", "Path to custom PEM TLS private key (optional)")
	fs.BoolVar(&cfg.ShowVersion, "version", false, "Print version and exit")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid -port %d: must be 1-65535", c.Port)
	}
	if c.TLSPort < 0 || c.TLSPort > 65535 {
		return fmt.Errorf("invalid -tls-port %d: must be 0 or 1-65535", c.TLSPort)
	}
	if c.TLSPort > 0 && c.TLSPort == c.Port {
		return fmt.Errorf("-port and -tls-port cannot both be %d", c.Port)
	}
	if c.Width < minVideoWidth || c.Width > maxVideoDimension || c.Width%2 != 0 {
		return fmt.Errorf("invalid -width %d: must be an even integer between %d and %d", c.Width, minVideoWidth, maxVideoDimension)
	}
	if c.Height < minVideoHeight || c.Height > maxVideoDimension || c.Height%2 != 0 {
		return fmt.Errorf("invalid -height %d: must be an even integer between %d and %d", c.Height, minVideoHeight, maxVideoDimension)
	}
	if c.FPS < 1 || c.FPS > 240 {
		return fmt.Errorf("invalid -fps %d: must be 1-240", c.FPS)
	}
	if c.Bitrate < minBitrateFloorKbps || c.Bitrate > maxBitrateCapKbps {
		return fmt.Errorf("invalid -bitrate %d: must be %d-%d kbps", c.Bitrate, minBitrateFloorKbps, maxBitrateCapKbps)
	}
	if c.MinBitrate < minBitrateFloorKbps || c.MinBitrate > c.Bitrate {
		return fmt.Errorf("invalid -min-bitrate %d: must be between %d and -bitrate (%d)", c.MinBitrate, minBitrateFloorKbps, c.Bitrate)
	}
	if c.MaxDelayMs < 0 || c.MaxDelayMs > maxPlayoutDelayMs {
		return fmt.Errorf("invalid -max-delay %d: must be 0-%d ms", c.MaxDelayMs, maxPlayoutDelayMs)
	}
	if c.MaxViewers < 1 || c.MaxViewers > 64 {
		return fmt.Errorf("invalid -max-viewers %d: must be 1-64", c.MaxViewers)
	}
	if (c.TLSCertPath == "") != (c.TLSKeyPath == "") {
		return errors.New("both -tls-cert and -tls-key must be specified together")
	}

	c.Token = strings.TrimSpace(c.Token)
	if c.NoAuth {
		c.Token = ""
	} else if c.Token == "" {
		tok, err := generateSessionToken()
		if err != nil {
			return fmt.Errorf("generate session token: %w", err)
		}
		c.Token = tok
	}
	return nil
}

func (c Config) AuthRequired() bool {
	return !c.NoAuth && c.Token != ""
}

func generateSessionToken() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
