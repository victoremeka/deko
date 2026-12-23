package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/gorilla/websocket"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Close() error { return nil }

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestEncodePlayoutDelay(t *testing.T) {
	tests := []struct {
		name           string
		minMs, maxMs   int
		wantMin, wantM int
	}{
		{"zero", 0, 0, 0, 0},
		{"rounds_up_max", 0, 1, 0, 1},
		{"default_50ms", 0, 50, 0, 5},
		{"clamps_negative", -20, -5, 0, 0},
		{"clamps_max_below_min", 40, 10, 4, 4},
		{"clamps_upper_12bit", 0, 100000, 0, 0xFFF},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := encodePlayoutDelay(tc.minMs, tc.maxMs)
			if len(b) != 3 {
				t.Fatalf("len=%d, want 3", len(b))
			}
			gotMin := (int(b[0]) << 4) | (int(b[1]) >> 4)
			gotMax := ((int(b[1]) & 0x0F) << 8) | int(b[2])
			if gotMin != tc.wantMin || gotMax != tc.wantM {
				t.Fatalf("got (%d, %d), want (%d, %d)", gotMin, gotMax, tc.wantMin, tc.wantM)
			}
		})
	}
}

func TestSplitAnnexBNALsAndInjection(t *testing.T) {
	tinySPS := []byte{0x00, 0x00, 0x01, 0x67}
	if !containsNALType(tinySPS, 7) {
		t.Fatalf("containsNALType missed 4-byte Annex-B SPS unit")
	}

	fb := newFrameBroadcaster(4)
	cl := &wsClient{ch: make(chan []byte, 4), needKeyframe: true}
	fb.mu.Lock()
	fb.clients[cl] = struct{}{}
	fb.mu.Unlock()

	sps := []byte{0x67, 0x42, 0xe0, 0x2a}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x21}
	delta := []byte{0x41, 0x9a, 0x01, 0x02}

	fb.PushRTPPayload(delta, true)
	select {
	case <-cl.ch:
		t.Fatal("delta frame should not be delivered before initial keyframe")
	default:
	}

	fb.PushRTPPayload(sps, false)
	fb.PushRTPPayload(pps, false)
	fb.PushRTPPayload(idr, true)

	select {
	case frame := <-cl.ch:
		if len(frame) <= wsFrameHeaderBytes || frame[0] != 1 {
			t.Fatalf("expected keyframe flags=1, got len=%d flags=%d", len(frame), frame[0])
		}
		h264 := frame[wsFrameHeaderBytes:]
		if !containsNALType(h264, 7) || !containsNALType(h264, 8) || !containsNALType(h264, 5) {
			t.Fatalf("expected SPS+PPS+IDR in keyframe payload")
		}
	default:
		t.Fatal("expected keyframe in client channel")
	}

	fb.PushRTPPayload(idr, true)
	select {
	case frame := <-cl.ch:
		h264 := frame[wsFrameHeaderBytes:]
		if !containsNALType(h264, 7) || !containsNALType(h264, 8) || !containsNALType(h264, 5) {
			t.Fatalf("expected cached SPS+PPS to be injected before bare IDR")
		}
	default:
		t.Fatal("expected injected keyframe in client channel")
	}
}

func TestFrameBroadcasterConcurrentStressAndOverflow(t *testing.T) {
	fb := newFrameBroadcaster(8)
	buf := &lockedBuffer{}
	fb.SetEncoderController(newEncoderController(buf, 1500, 4000))

	cfg := Config{Port: 8080, TLSPort: 0, Token: "secret01"}
	ts := httptest.NewServer(newHTTPHandler(cfg, nil, fb, false))
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=secret01"
	hdr := http.Header{"Origin": {ts.URL}}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		idr := []byte{0x65, 0x88, 0x84, 0x21}
		delta := []byte{0x41, 0x9a, 0x01, 0x02}
		for i := 0; i < 400; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%25 == 0 {
				fb.PushRTPPayload(idr, true)
			} else {
				fb.PushRTPPayload(delta, true)
			}
		}
	}()

	for c := 0; c < 4; c++ {
		wg.Add(1)
		go func(slow bool) {
			defer wg.Done()
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
			for i := 0; i < 10; i++ {
				if slow {
					time.Sleep(15 * time.Millisecond)
				}
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}(c%2 == 0)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatal("deadlock detected in frameBroadcaster concurrent stress test")
	}
}

func TestEncoderControllerRateLimitAndClamp(t *testing.T) {
	buf := &lockedBuffer{}
	ctrl := newEncoderController(buf, 1500, 4000)

	ctrl.SetTargetBitrate(0)
	ctrl.SetTargetBitrate(-5000)
	if buf.String() != "" {
		t.Fatalf("unexpected output for invalid bps: %q", buf.String())
	}

	ctrl.SetTargetBitrate(500_000)
	if !strings.Contains(buf.String(), "BITRATE 1500\n") {
		t.Fatalf("expected BITRATE 1500, got %q", buf.String())
	}

	ctrl.RequestKeyframe("first")
	ctrl.RequestKeyframe("debounced")
	if strings.Count(buf.String(), "KEYFRAME\n") != 1 {
		t.Fatalf("expected exactly 1 KEYFRAME due to debounce, got %q", buf.String())
	}

	ctrl.Close()
	ctrl.Close()
	if strings.Count(buf.String(), "QUIT\n") != 1 {
		t.Fatalf("expected single QUIT on Close, got %q", buf.String())
	}
}

func TestMultiViewerGCCMinBitrate(t *testing.T) {
	hub, err := newBroadcastHub(false, 50, 4000, 4)
	if err != nil {
		t.Fatalf("newBroadcastHub: %v", err)
	}
	defer hub.Close()

	buf := &lockedBuffer{}
	ctrl := newEncoderController(buf, 1500, 4000)
	hub.SetEncoderController(ctrl)

	hub.updatePeerBitrate("fast", 4_000_000)
	hub.updatePeerBitrate("slow", 1_800_000)
	if !strings.Contains(buf.String(), "BITRATE 1800\n") {
		t.Fatalf("expected min bitrate 1800, got %q", buf.String())
	}

	ctrl.mu.Lock()
	ctrl.lastBR = time.Now().Add(-time.Second)
	ctrl.mu.Unlock()
	hub.updatePeerBitrate("fast", 4_000_000)
	if strings.Contains(buf.String(), "BITRATE 4000\n") {
		t.Fatalf("fast viewer overwrote slow viewer bitrate floor: %q", buf.String())
	}
}

func TestConfigValidation(t *testing.T) {
	base := func() Config {
		cfg, err := parseFlags(nil, io.Discard)
		if err != nil {
			t.Fatalf("parseFlags defaults: %v", err)
		}
		return cfg
	}

	t.Run("defaults_auto_token", func(t *testing.T) {
		cfg := base()
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid defaults failed: %v", err)
		}
		if !cfg.AuthRequired() || len(cfg.Token) != 8 {
			t.Fatalf("expected 8-char auto token, got %q (auth=%v)", cfg.Token, cfg.AuthRequired())
		}
	})

	t.Run("no_auth_clears_token", func(t *testing.T) {
		cfg := base()
		cfg.NoAuth = true
		cfg.Token = "abc"
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		if cfg.AuthRequired() || cfg.Token != "" {
			t.Fatalf("expected auth disabled, got token=%q", cfg.Token)
		}
	})

	badCases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"port_zero", func(c *Config) { c.Port = 0 }},
		{"port_collision", func(c *Config) { c.TLSPort = c.Port }},
		{"odd_width", func(c *Config) { c.Width = 1921 }},
		{"odd_height", func(c *Config) { c.Height = 1081 }},
		{"zero_fps", func(c *Config) { c.FPS = 0 }},
		{"zero_bitrate", func(c *Config) { c.Bitrate = 0 }},
		{"min_above_max_bitrate", func(c *Config) { c.MinBitrate = 5000; c.Bitrate = 4000 }},
		{"negative_delay", func(c *Config) { c.MaxDelayMs = -1 }},
		{"cert_without_key", func(c *Config) { c.TLSCertPath = "/tmp/cert.pem" }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestExtractNodeIDAndWpctlParser(t *testing.T) {
	v1 := dbus.MakeVariant([][]any{{uint32(67), map[string]dbus.Variant{}}})
	if id, err := extractNodeID(v1); err != nil || id != 67 {
		t.Fatalf("extractNodeID [][]any = (%d, %v), want (67, nil)", id, err)
	}
	v2 := dbus.MakeVariant([]any{[]any{uint32(72)}})
	if id, err := extractNodeID(v2); err != nil || id != 72 {
		t.Fatalf("extractNodeID []any = (%d, %v), want (72, nil)", id, err)
	}
	if _, err := extractNodeID(dbus.MakeVariant("bad")); err == nil {
		t.Fatal("expected error for malformed streams variant")
	}

	sample := `id 56, type PipeWire:Interface:Node
    factory.id = "18"
  * node.name = "alsa_output.pci-0000_00_1f.3.analog-stereo"
    media.class = "Audio/Sink"
`
	if got := parseWpctlNodeName(sample); got != "alsa_output.pci-0000_00_1f.3.analog-stereo" {
		t.Fatalf("parseWpctlNodeName = %q", got)
	}
}

func TestHTTPSecurityGuards(t *testing.T) {
	hub, err := newBroadcastHub(false, 50, 4000, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close()

	fb := newFrameBroadcaster(4)
	cfg := Config{Port: 8080, TLSPort: 9443, Token: "tok12345"}
	ts := httptest.NewServer(newHTTPHandler(cfg, hub, fb, true))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("missing security headers on /config")
	}
	var ccfg clientConfig
	if err := json.NewDecoder(resp.Body).Decode(&ccfg); err != nil {
		t.Fatal(err)
	}
	if ccfg.TLSPort != 9443 || !ccfg.AuthRequired {
		t.Fatalf("unexpected /config response: %+v", ccfg)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=tok12345"
	_, wsResp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {"https://evil.example"}})
	if err == nil {
		t.Fatal("expected cross-origin WebSocket upgrade to be rejected")
	}
	if wsResp == nil || wsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for cross-origin WS, got %v", wsResp)
	}

	wsUnauthURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	_, wsResp, err = websocket.DefaultDialer.Dial(wsUnauthURL, http.Header{"Origin": {ts.URL}})
	if err == nil || wsResp == nil || wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for missing WS token, got err=%v resp=%v", err, wsResp)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/offer", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deko-Token", "tok12345")
	r1, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()
	if r1.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin /offer, got %d", r1.StatusCode)
	}

	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/offer", strings.NewReader(`{}`))
	req2.Header.Set("Content-Type", "application/json")
	r2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing token on /offer, got %d", r2.StatusCode)
	}

	hugeBody := `{"type":"offer","sdp":"` + strings.Repeat("a", maxOfferBodyBytes+1024) + `"}`
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/offer", strings.NewReader(hugeBody))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Deko-Token", "tok12345")
	r3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized /offer, got %d", r3.StatusCode)
	}
}

func TestBuildVideoPipelinePerOS(t *testing.T) {
	cfg := captureConfig{Width: 1920, Height: 1080, FPS: 60, Bitrate: 4000, MinBitrate: 1500}

	has := func(allowed ...string) func(string) bool {
		set := make(map[string]bool, len(allowed))
		for _, a := range allowed {
			set[a] = true
		}
		return func(name string) bool { return set[name] }
	}

	macPipe, macEnc, err := buildVideoPipelineForOS("darwin", cfg, 5000, has("avfvideosrc", "vtenc_h264_hw"))
	if err != nil {
		t.Fatalf("darwin pipeline: %v", err)
	}
	if macEnc != "Apple VideoToolbox" || !strings.Contains(macPipe, "avfvideosrc") || !strings.Contains(macPipe, "vtenc_h264_hw") {
		t.Fatalf("unexpected darwin pipeline: enc=%q pipe=%s", macEnc, macPipe)
	}

	winPipe, winEnc, err := buildVideoPipelineForOS("windows", cfg, 5000, has("d3d11screencapturesrc", "mfh264enc"))
	if err != nil {
		t.Fatalf("windows pipeline: %v", err)
	}
	if winEnc != "Windows Media Foundation" || !strings.Contains(winPipe, "d3d11screencapturesrc") || !strings.Contains(winPipe, "mfh264enc") {
		t.Fatalf("unexpected windows pipeline: enc=%q pipe=%s", winEnc, winPipe)
	}

	testCfg := cfg
	testCfg.TestSrc = true
	cpuPipe, cpuEnc, err := buildVideoPipelineForOS("linux", testCfg, 5000, has("x264enc"))
	if err != nil {
		t.Fatalf("linux test fallback: %v", err)
	}
	if cpuEnc != "x264 CPU" || !strings.Contains(cpuPipe, "videotestsrc") {
		t.Fatalf("unexpected fallback pipeline: enc=%q pipe=%s", cpuEnc, cpuPipe)
	}

	winAudio, _, err := buildAudioSourceArgs("windows", has("wasapi2src"))
	if err != nil || len(winAudio) == 0 || winAudio[0] != "wasapi2src" {
		t.Fatalf("unexpected windows audio args: %v err=%v", winAudio, err)
	}
}
