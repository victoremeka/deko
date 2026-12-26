package main

import (
	"encoding/binary"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	wsFrameQueueDepth  = 8
	wsWriteTimeout     = 2 * time.Second
	wsReadBufSize      = 1024
	wsWriteBufSize     = 128 * 1024
	wsFrameHeaderBytes = 9 // 1-byte flags (bit 0 = keyframe) + 8-byte big-endian timestamp (us)
)

var annexBStart = []byte{0x00, 0x00, 0x00, 0x01}

type rtpFrame struct {
	payload []byte
	marker  bool
}

type wsClient struct {
	ch           chan []byte
	needKeyframe bool // guarded strictly by frameBroadcaster.mu
}

// frameBroadcaster depacketizes H.264 RTP packets into Annex-B frames for WebSocket viewers.
type frameBroadcaster struct {
	mu          sync.Mutex
	maxViewers  int
	depack      codecs.H264Packet
	auBuf       []byte
	hasIDR      bool
	sps         []byte
	pps         []byte
	clients     map[*wsClient]struct{}
	clientCount atomic.Int32
	encCtrl     *encoderController
}

func (fb *frameBroadcaster) HasClients() bool {
	return fb != nil && fb.clientCount.Load() > 0
}

func newFrameBroadcaster(maxViewers int) *frameBroadcaster {
	if maxViewers < 1 {
		maxViewers = defaultMaxViewers
	}
	return &frameBroadcaster{
		maxViewers: maxViewers,
		clients:    make(map[*wsClient]struct{}),
	}
}

func (fb *frameBroadcaster) SetEncoderController(ctrl *encoderController) {
	fb.mu.Lock()
	fb.encCtrl = ctrl
	fb.mu.Unlock()
}

func (fb *frameBroadcaster) PushRTP(pkt *rtp.Packet) {
	if pkt == nil || len(pkt.Payload) == 0 {
		return
	}
	fb.PushRTPPayload(pkt.Payload, pkt.Marker)
}

func (fb *frameBroadcaster) PushRTPPayload(rtpPayload []byte, marker bool) {
	if len(rtpPayload) == 0 {
		return
	}

	fb.mu.Lock()

	nalData, err := fb.depack.Unmarshal(rtpPayload)
	if err != nil || len(nalData) == 0 {
		if marker {
			fb.auBuf = fb.auBuf[:0]
			fb.hasIDR = false
		}
		fb.mu.Unlock()
		return
	}

	fb.inspectNALs(nalData)
	fb.auBuf = append(fb.auBuf, nalData...)

	if !marker {
		fb.mu.Unlock()
		return
	}

	isKey := fb.hasIDR
	if len(fb.clients) == 0 {
		fb.auBuf = fb.auBuf[:0]
		fb.hasIDR = false
		fb.mu.Unlock()
		return
	}
	payload := fb.buildFramePayloadLocked(fb.auBuf, isKey)
	fb.auBuf = fb.auBuf[:0]
	fb.hasIDR = false

	fb.broadcastFrameLocked(payload, isKey)
}

// PushAnnexB broadcasts a complete Annex-B H.264 access unit directly without RTP depacketization.
func (fb *frameBroadcaster) PushAnnexB(annexB []byte, isKey bool) {
	if len(annexB) == 0 {
		return
	}

	fb.mu.Lock()
	fb.inspectNALs(annexB)
	if fb.hasIDR {
		isKey = true
	}
	fb.hasIDR = false
	if len(fb.clients) == 0 {
		fb.mu.Unlock()
		return
	}
	payload := fb.buildFramePayloadLocked(annexB, isKey)

	fb.broadcastFrameLocked(payload, isKey)
}

func (fb *frameBroadcaster) broadcastFrameLocked(payload []byte, isKey bool) {
	needRecoveryKF := false
	for cl := range fb.clients {
		if cl.needKeyframe {
			if !isKey {
				continue
			}
			cl.needKeyframe = false
		}
		select {
		case cl.ch <- payload:
		default:
			drainByteChannel(cl.ch)
			if isKey {
				select {
				case cl.ch <- payload:
				default:
					cl.needKeyframe = true
					needRecoveryKF = true
				}
			} else {
				cl.needKeyframe = true
				needRecoveryKF = true
			}
		}
	}
	ctrl := fb.encCtrl
	fb.mu.Unlock()

	if needRecoveryKF && ctrl != nil {
		go ctrl.RequestKeyframe("ws client overflow")
	}
}

func drainByteChannel(ch chan []byte) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (fb *frameBroadcaster) buildFramePayloadLocked(au []byte, isKey bool) []byte {
	var payload []byte
	flags := byte(0)
	if isKey {
		flags = 1
		payload = make([]byte, wsFrameHeaderBytes, wsFrameHeaderBytes+len(fb.sps)+len(fb.pps)+len(au)+8)
		if len(fb.sps) > 0 && !containsNALType(au, 7) {
			payload = append(payload, annexBStart...)
			payload = append(payload, fb.sps...)
		}
		if len(fb.pps) > 0 && !containsNALType(au, 8) {
			payload = append(payload, annexBStart...)
			payload = append(payload, fb.pps...)
		}
		payload = append(payload, au...)
	} else {
		payload = make([]byte, wsFrameHeaderBytes+len(au))
		copy(payload[wsFrameHeaderBytes:], au)
	}
	payload[0] = flags
	binary.BigEndian.PutUint64(payload[1:wsFrameHeaderBytes], uint64(time.Now().UnixMicro()))
	return payload
}

func (fb *frameBroadcaster) inspectNALs(data []byte) {
	for _, nal := range splitAnnexBNALs(data) {
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 0x1f {
		case 5:
			fb.hasIDR = true
		case 7:
			fb.sps = append(fb.sps[:0], nal...)
		case 8:
			fb.pps = append(fb.pps[:0], nal...)
		}
	}
}

func splitAnnexBNALs(data []byte) [][]byte {
	n := len(data)
	var nals [][]byte
	i := 0
	for i+2 < n {
		startLen := annexBStartCodeLen(data, i)
		if startLen == 0 {
			i++
			continue
		}
		nalStart := i + startLen
		nalEnd := n
		for j := nalStart; j+2 < n; j++ {
			if annexBStartCodeLen(data, j) > 0 {
				nalEnd = j
				break
			}
		}
		if nalStart < nalEnd {
			nals = append(nals, data[nalStart:nalEnd])
		}
		i = nalEnd
	}
	return nals
}

func annexBStartCodeLen(data []byte, i int) int {
	n := len(data)
	if i+2 >= n || data[i] != 0 || data[i+1] != 0 {
		return 0
	}
	if data[i+2] == 1 {
		return 3
	}
	if i+3 < n && data[i+2] == 0 && data[i+3] == 1 {
		return 4
	}
	return 0
}

func containsNALType(data []byte, target byte) bool {
	for _, nal := range splitAnnexBNALs(data) {
		if len(nal) > 0 && (nal[0]&0x1f) == target {
			return true
		}
	}
	return false
}

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  wsReadBufSize,
	WriteBufferSize: wsWriteBufSize,
	CheckOrigin:     checkSameOrigin,
}

func (fb *frameBroadcaster) handleWS(w http.ResponseWriter, r *http.Request) {
	fb.mu.Lock()
	full := len(fb.clients) >= fb.maxViewers
	fb.mu.Unlock()
	if full {
		http.Error(w, "maximum viewers reached", http.StatusServiceUnavailable)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[ws] upgrade error: %v", err)
		return
	}
	defer conn.Close()

	tuneTCPSocket(conn.UnderlyingConn())

	cl := &wsClient{ch: make(chan []byte, wsFrameQueueDepth), needKeyframe: true}
	fb.mu.Lock()
	if len(fb.clients) >= fb.maxViewers {
		fb.mu.Unlock()
		return
	}
	fb.clients[cl] = struct{}{}
	count := len(fb.clients)
	fb.clientCount.Store(int32(count))
	ctrl := fb.encCtrl
	fb.mu.Unlock()

	log.Printf("[ws] viewer connected (%s, active=%d)", r.RemoteAddr, count)
	defer func() {
		fb.mu.Lock()
		delete(fb.clients, cl)
		fb.clientCount.Store(int32(len(fb.clients)))
		fb.mu.Unlock()
		log.Printf("[ws] viewer disconnected (%s)", r.RemoteAddr)
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	if ctrl != nil {
		go ctrl.RequestKeyframe("ws viewer connected")
	}

	for {
		select {
		case <-done:
			return
		case frame := <-cl.ch:
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		}
	}
}
