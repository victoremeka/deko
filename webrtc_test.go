package main

import (
	"context"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestWebRTCTWCCAndPlayoutDelay(t *testing.T) {
	hub, err := newBroadcastHub(false, 50, 1500, 4000, 4)
	if err != nil {
		t.Fatalf("newBroadcastHub: %v", err)
	}
	defer hub.Close()

	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	_ = m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutDelayURI}, webrtc.RTPCodecTypeVideo)
	_ = m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"}, webrtc.RTPCodecTypeVideo)

	rxSE := webrtc.SettingEngine{}
	rxSE.SetIncludeLoopbackCandidate(true)
	rxPC, err := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(rxSE)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer rxPC.Close()

	_, err = rxPC.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	})
	if err != nil {
		t.Fatal(err)
	}

	gotPkt := make(chan *rtp.Packet, 10)
	rxPC.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		p, _, err := tr.ReadRTP()
		if err == nil {
			gotPkt <- p
		}
	})

	offer, err := rxPC.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gather := webrtc.GatheringCompletePromise(rxPC)
	if err := rxPC.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gather

	ans, err := hub.handleOffer(context.Background(), *rxPC.LocalDescription())
	if err != nil {
		t.Fatalf("handleOffer: %v", err)
	}
	if err := rxPC.SetRemoteDescription(*ans); err != nil {
		t.Fatalf("SetRemoteDescription: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := uint16(1); i <= 40; i++ {
			select {
			case <-ctx.Done():
				return
			default:
			}
			_ = hub.videoTrack.WriteRTP(&rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    96,
					SequenceNumber: i,
					Timestamp:      uint32(i) * 3000,
					SSRC:           0x12345678,
					Marker:         true,
				},
				Payload: []byte{0x65, 0x88, 0x84, 0x21},
			})
			time.Sleep(15 * time.Millisecond)
		}
	}()

	select {
	case p := <-gotPkt:
		if len(p.Header.Extensions) < 2 {
			t.Fatalf("expected playout-delay + TWCC header extensions (>=2), got %d", len(p.Header.Extensions))
		}
		t.Logf("SUCCESS: received RTP seq=%d with %d header extensions (playout-delay + TWCC)", p.SequenceNumber, len(p.Header.Extensions))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RTP packet through GCC pacer + TWCC")
	}
}
