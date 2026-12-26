package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

const (
	iceGatherTimeout  = 5 * time.Second
	iceConnectTimeout = 15 * time.Second
)

var errMaxViewersReached = errors.New("maximum concurrent viewers reached")

type peerEntry struct {
	pc       *webrtc.PeerConnection
	ccID     string
	watchdog *time.Timer
}

type broadcastHub struct {
	api        *webrtc.API
	udpMux     ice.UDPMux
	videoTrack *webrtc.TrackLocalStaticRTP
	audioTrack *webrtc.TrackLocalStaticRTP
	maxViewers int
	initKbps   int

	createMu sync.Mutex
	lastCCID string
	mu       sync.Mutex
	encCtrl  *encoderController
	peers    map[uint64]*peerEntry
	peerBps  map[string]int
	nextID   atomic.Uint64
}

func newBroadcastHub(enableAudio bool, maxDelayMs, minBitrateKbps, initialBitrateKbps, maxViewers int) (*broadcastHub, error) {
	if maxViewers < 1 {
		maxViewers = defaultMaxViewers
	}
	if minBitrateKbps < minBitrateFloorKbps {
		minBitrateKbps = minBitrateFloorKbps
	}
	if initialBitrateKbps < minBitrateKbps {
		initialBitrateKbps = minBitrateKbps
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}

	// Constrained Baseline Level 4.2 (1080p60).
	videoRTCPFeedback := []webrtc.RTCPFeedback{
		{Type: "goog-remb", Parameter: ""},
		{Type: "ccm", Parameter: "fir"},
		{Type: "nack", Parameter: ""},
		{Type: "nack", Parameter: "pli"},
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH264,
			ClockRate:    90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e02a",
			RTCPFeedback: videoRTCPFeedback,
		},
		PayloadType: 120,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, fmt.Errorf("register H264 L4.2 codec: %w", err)
	}

	if err := m.RegisterHeaderExtension(
		webrtc.RTPHeaderExtensionCapability{URI: playoutDelayURI},
		webrtc.RTPCodecTypeVideo,
	); err != nil {
		return nil, fmt.Errorf("register playout-delay header extension: %w", err)
	}

	hub := &broadcastHub{
		maxViewers: maxViewers,
		initKbps:   initialBitrateKbps,
		peers:      make(map[uint64]*peerEntry),
		peerBps:    make(map[string]int),
	}

	i := &interceptor.Registry{}
	i.Add(&playoutDelayFactory{maxDelayMs: maxDelayMs})

	// GCC must be added before TWCC so sequence numbers are stamped before feedback tracking.
	// Use NoOpPacer: Pion's default LeakyBucketPacer uses an unbounded queue that builds multi-second lag.
	ccFactory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEInitialBitrate(initialBitrateKbps*1000),
			gcc.SendSideBWEMinBitrate(minBitrateKbps*1000),
			gcc.SendSideBWEMaxBitrate(initialBitrateKbps*1000),
			gcc.SendSideBWEPacer(gcc.NewNoOpPacer()),
		)
	})
	if err != nil {
		return nil, fmt.Errorf("init GCC interceptor: %w", err)
	}
	ccFactory.OnNewPeerConnection(func(ccID string, estimator cc.BandwidthEstimator) {
		hub.lastCCID = ccID
		estimator.OnTargetBitrateChange(func(bps int) {
			hub.updatePeerBitrate(ccID, bps)
		})
	})
	i.Add(ccFactory)

	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, i); err != nil {
		return nil, fmt.Errorf("configure TWCC sender: %w", err)
	}
	if err := webrtc.RegisterDefaultInterceptors(m, i); err != nil {
		return nil, err
	}

	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(true)

	iceConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err == nil {
		tuneUDPSocket(iceConn, initialBitrateKbps)
		udpMux := webrtc.NewICEUDPMux(nil, iceConn)
		se.SetICEUDPMux(udpMux)
		hub.udpMux = udpMux
		log.Printf("[net] WebRTC UDP mux on :%d", iceConn.LocalAddr().(*net.UDPAddr).Port)
	}

	hub.api = webrtc.NewAPI(
		webrtc.WithMediaEngine(m),
		webrtc.WithInterceptorRegistry(i),
		webrtc.WithSettingEngine(se),
	)

	// Distinct stream IDs keep audio buffering from delaying video playout.
	videoTrack, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			ClockRate:   90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e02a",
		},
		"video",
		"deko-video",
	)
	if err != nil {
		hub.Close()
		return nil, fmt.Errorf("create video track: %w", err)
	}
	hub.videoTrack = videoTrack

	if enableAudio {
		audioTrack, err := webrtc.NewTrackLocalStaticRTP(
			webrtc.RTPCodecCapability{
				MimeType:  webrtc.MimeTypeOpus,
				ClockRate: 48000,
				Channels:  2,
			},
			"audio",
			"deko-audio",
		)
		if err != nil {
			hub.Close()
			return nil, fmt.Errorf("create audio track: %w", err)
		}
		hub.audioTrack = audioTrack
	}

	return hub, nil
}

func (h *broadcastHub) SetEncoderController(ctrl *encoderController) {
	h.mu.Lock()
	h.encCtrl = ctrl
	h.mu.Unlock()
}

func (h *broadcastHub) updatePeerBitrate(ccID string, bps int) {
	if bps <= 0 {
		return
	}
	h.mu.Lock()
	h.peerBps[ccID] = bps
	ctrl, minBps := h.computeMinBitrateLocked()
	h.mu.Unlock()
	if ctrl != nil && minBps > 0 {
		ctrl.SetTargetBitrate(minBps)
	}
}

func (h *broadcastHub) computeMinBitrateLocked() (*encoderController, int) {
	if h.encCtrl == nil {
		return nil, 0
	}
	if len(h.peerBps) == 0 {
		return h.encCtrl, h.initKbps * 1000
	}
	minBps := 0
	for _, bps := range h.peerBps {
		if bps > 0 && (minBps == 0 || bps < minBps) {
			minBps = bps
		}
	}
	return h.encCtrl, minBps
}

func (h *broadcastHub) handleOffer(ctx context.Context, offer webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	h.mu.Lock()
	if len(h.peers) >= h.maxViewers {
		h.mu.Unlock()
		return nil, errMaxViewersReached
	}
	h.mu.Unlock()

	h.createMu.Lock()
	h.lastCCID = ""
	pc, err := h.api.NewPeerConnection(webrtc.Configuration{})
	ccID := h.lastCCID
	h.createMu.Unlock()
	if err != nil {
		return nil, err
	}

	id := h.nextID.Add(1)

	vSender, err := pc.AddTrack(h.videoTrack)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	go h.handleVideoRTCP(id, vSender)

	if h.audioTrack != nil {
		aSender, err := pc.AddTrack(h.audioTrack)
		if err != nil {
			_ = pc.Close()
			return nil, err
		}
		go drainRTCP(aSender)
	}

	entry := &peerEntry{
		pc:   pc,
		ccID: ccID,
		watchdog: time.AfterFunc(iceConnectTimeout, func() {
			if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
				log.Printf("[peer:%d] ICE handshake timed out after %s", id, iceConnectTimeout)
				h.removePeer(id)
			}
		}),
	}

	h.mu.Lock()
	if len(h.peers) >= h.maxViewers {
		h.mu.Unlock()
		entry.watchdog.Stop()
		_ = pc.Close()
		return nil, errMaxViewersReached
	}
	h.peers[id] = entry
	count := len(h.peers)
	h.mu.Unlock()

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("[peer:%d] state=%s", id, state.String())
		switch state {
		case webrtc.PeerConnectionStateConnected:
			h.mu.Lock()
			if e, ok := h.peers[id]; ok && e.watchdog != nil {
				e.watchdog.Stop()
			}
			ctrl := h.encCtrl
			h.mu.Unlock()
			ctrl.RequestKeyframe(fmt.Sprintf("peer:%d connected", id))
		case webrtc.PeerConnectionStateFailed,
			webrtc.PeerConnectionStateClosed,
			webrtc.PeerConnectionStateDisconnected:
			h.removePeer(id)
		}
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		h.removePeer(id)
		return nil, err
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		h.removePeer(id)
		return nil, err
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		h.removePeer(id)
		return nil, err
	}

	gatherTimer := time.NewTimer(iceGatherTimeout)
	defer gatherTimer.Stop()
	select {
	case <-gatherComplete:
	case <-ctx.Done():
		h.removePeer(id)
		return nil, ctx.Err()
	case <-gatherTimer.C:
		h.removePeer(id)
		return nil, errors.New("ICE candidate gathering timed out")
	}

	log.Printf("[peer:%d] connected viewer (active=%d)", id, count)
	return pc.LocalDescription(), nil
}

func (h *broadcastHub) handleVideoRTCP(id uint64, sender *webrtc.RTPSender) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication:
				h.mu.Lock()
				ctrl := h.encCtrl
				h.mu.Unlock()
				ctrl.RequestKeyframe(fmt.Sprintf("peer:%d PLI", id))
			case *rtcp.FullIntraRequest:
				h.mu.Lock()
				ctrl := h.encCtrl
				h.mu.Unlock()
				ctrl.RequestKeyframe(fmt.Sprintf("peer:%d FIR", id))
			}
		}
	}
}

func (h *broadcastHub) removePeer(id uint64) {
	h.mu.Lock()
	entry, ok := h.peers[id]
	var ctrl *encoderController
	var minBps int
	if ok {
		delete(h.peers, id)
		if entry.ccID != "" {
			delete(h.peerBps, entry.ccID)
		}
		ctrl, minBps = h.computeMinBitrateLocked()
	}
	h.mu.Unlock()

	if ok && entry != nil {
		if entry.watchdog != nil {
			entry.watchdog.Stop()
		}
		if entry.pc != nil {
			_ = entry.pc.Close()
		}
	}
	if ctrl != nil && minBps > 0 {
		ctrl.SetTargetBitrate(minBps)
	}
}

func (h *broadcastHub) Close() {
	h.mu.Lock()
	entries := make([]*peerEntry, 0, len(h.peers))
	for _, e := range h.peers {
		entries = append(entries, e)
	}
	h.peers = make(map[uint64]*peerEntry)
	h.peerBps = make(map[string]int)
	udpMux := h.udpMux
	h.udpMux = nil
	h.mu.Unlock()

	for _, e := range entries {
		if e.watchdog != nil {
			e.watchdog.Stop()
		}
		if e.pc != nil {
			_ = e.pc.Close()
		}
	}
	if udpMux != nil {
		_ = udpMux.Close()
	}
}

func drainRTCP(sender *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := sender.Read(buf); err != nil {
			return
		}
	}
}
