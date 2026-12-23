package main

import (
	"log"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

const playoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// playoutDelayFactory writes the RTP playout-delay header extension on outgoing video packets.
type playoutDelayFactory struct {
	maxDelayMs int
}

func (f *playoutDelayFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &playoutDelayInterceptor{maxDelayMs: f.maxDelayMs}, nil
}

type playoutDelayInterceptor struct {
	interceptor.NoOp
	maxDelayMs int
}

func encodePlayoutDelay(minMs, maxMs int) []byte {
	// 12-bit min, 12-bit max, in 10ms units.
	minUnits := minMs / 10
	maxUnits := (maxMs + 9) / 10
	if minUnits < 0 {
		minUnits = 0
	}
	if maxUnits < minUnits {
		maxUnits = minUnits
	}
	if maxUnits > 0xFFF {
		maxUnits = 0xFFF
	}
	return []byte{
		byte(minUnits >> 4),
		byte(((minUnits & 0x0F) << 4) | ((maxUnits >> 8) & 0x0F)),
		byte(maxUnits & 0xFF),
	}
}

func (p *playoutDelayInterceptor) BindLocalStream(
	info *interceptor.StreamInfo,
	writer interceptor.RTPWriter,
) interceptor.RTPWriter {
	var extID uint8
	for _, ext := range info.RTPHeaderExtensions {
		if ext.URI == playoutDelayURI {
			extID = uint8(ext.ID)
			break
		}
	}
	if extID == 0 {
		return writer
	}
	extBytes := encodePlayoutDelay(0, p.maxDelayMs)
	log.Printf("[webrtc] negotiated playout-delay RTP header extension (id=%d, min=0ms max=%dms)", extID, p.maxDelayMs)
	return interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attrs interceptor.Attributes) (int, error) {
		_ = header.SetExtension(extID, extBytes)
		return writer.Write(header, payload, attrs)
	})
}
