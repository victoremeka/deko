package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

//go:embed gst_helper.py
var gstHelperScript string

const (
	keyframeMinInterval = 150 * time.Millisecond
	bitrateMinInterval  = 500 * time.Millisecond
	bitrateMinDeltaFrac = 0.12
	udpReadBufBytes     = 2 * 1024 * 1024
	rtpPacketBufSize    = 1600
	fanoutQueueDepth    = 256
	subprocessWaitDelay = 2 * time.Second
)

type captureConfig struct {
	Width      int
	Height     int
	FPS        int
	Bitrate    int
	MinBitrate int
	TestSrc    bool
	Portal     *portalSession
}

// encoderController sends rate-limited keyframe and bitrate commands to the encoder subprocess.
type encoderController struct {
	mu         sync.Mutex
	stdin      io.WriteCloser
	lastKF     time.Time
	lastBR     time.Time
	curBitrate int
	minBitrate int
	maxBitrate int
}

func newEncoderController(stdin io.WriteCloser, minKbps, maxKbps int) *encoderController {
	if minKbps < minBitrateFloorKbps {
		minKbps = minBitrateFloorKbps
	}
	if maxKbps < minKbps {
		maxKbps = minKbps
	}
	return &encoderController{
		stdin:      stdin,
		curBitrate: maxKbps,
		minBitrate: minKbps,
		maxBitrate: maxKbps,
	}
}

func (e *encoderController) RequestKeyframe(reason string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stdin == nil || time.Since(e.lastKF) < keyframeMinInterval {
		return
	}
	e.lastKF = time.Now()
	_, _ = io.WriteString(e.stdin, "KEYFRAME\n")
	log.Printf("[enc] forced instant IDR keyframe (%s)", reason)
}

func (e *encoderController) SetTargetBitrate(bps int) {
	if e == nil || bps <= 0 {
		return
	}
	kbps := bps / 1000
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stdin == nil {
		return
	}
	if kbps < e.minBitrate {
		kbps = e.minBitrate
	}
	if kbps > e.maxBitrate {
		kbps = e.maxBitrate
	}
	if time.Since(e.lastBR) < bitrateMinInterval {
		return
	}
	if e.curBitrate > 0 {
		delta := math.Abs(float64(kbps-e.curBitrate)) / float64(e.curBitrate)
		if delta < bitrateMinDeltaFrac {
			return
		}
	}
	e.curBitrate = kbps
	e.lastBR = time.Now()
	_, _ = fmt.Fprintf(e.stdin, "BITRATE %d\n", kbps)
	log.Printf("[gcc] adapted encoder bitrate -> %d kbps (cpb=%d kb)", kbps, max(kbps/10, 200))
}

func (e *encoderController) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stdin != nil {
		_, _ = io.WriteString(e.stdin, "QUIT\n")
		_ = e.stdin.Close()
		e.stdin = nil
	}
}

func findPython() (string, error) {
	candidates := []string{"python3", "python"}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/opt/homebrew/bin/python3", "/usr/local/bin/python3")
	}
	var firstFound string
	seen := map[string]bool{}
	for _, bin := range candidates {
		path, err := exec.LookPath(bin)
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		if firstFound == "" {
			firstFound = path
		}
		check := exec.Command(path, "-c", `import gi; gi.require_version("Gst", "1.0"); from gi.repository import GLib, Gst`)
		if check.Run() == nil {
			return path, nil
		}
	}
	if firstFound != "" {
		return firstFound, nil
	}
	return "", errors.New("missing python3 (required for GStreamer pipeline control)")
}

func preflightDependencies() error {
	if _, err := exec.LookPath("gst-inspect-1.0"); err != nil {
		return errors.New("missing gst-inspect-1.0 (install GStreamer 1.0)")
	}
	pyBin, err := findPython()
	if err != nil {
		return err
	}
	check := exec.Command(pyBin, "-c", `import gi; gi.require_version("Gst", "1.0"); from gi.repository import GLib, Gst`)
	if out, err := check.CombinedOutput(); err != nil {
		return fmt.Errorf("missing Python GStreamer bindings (pygobject / python3-gi): %v (%s)", err, string(out))
	}
	if !hasGstElement("rtph264pay") || !hasGstElement("udpsink") {
		return errors.New("missing GStreamer RTP/UDP elements (gst-plugins-good)")
	}
	encoders := []string{"vah264enc", "vtenc_h264_hw", "vtenc_h264", "mfh264enc", "nvh264enc", "x264enc"}
	hasEnc := false
	for _, enc := range encoders {
		if hasGstElement(enc) {
			hasEnc = true
			break
		}
	}
	if !hasEnc {
		return errors.New("no H.264 GStreamer encoder found (install gst-plugins-bad / gst-plugins-ugly)")
	}
	return nil
}

func hasGstElement(name string) bool {
	return exec.Command("gst-inspect-1.0", name).Run() == nil
}

func buildVideoSource(goos string, cfg captureConfig, hasElem func(string) bool) (string, error) {
	if cfg.TestSrc {
		return fmt.Sprintf("videotestsrc name=src is-live=true pattern=ball ! video/x-raw,framerate=%d/1", cfg.FPS), nil
	}
	switch goos {
	case "linux":
		if cfg.Portal == nil || cfg.Portal.pwFile == nil {
			return "", errors.New("missing ScreenCast portal session for screen capture")
		}
		// portal.pwFile is passed via cmd.ExtraFiles[0], which lands on FD 3.
		return fmt.Sprintf(
			"pipewiresrc name=src fd=3 path=%d min-buffers=4 do-timestamp=true keepalive-time=16 ! "+
				"queue max-size-buffers=3 leaky=downstream",
			cfg.Portal.nodeID,
		), nil
	case "darwin":
		if !hasElem("avfvideosrc") {
			return "", errors.New("missing avfvideosrc (install GStreamer gst-plugins-bad via Homebrew)")
		}
		return "avfvideosrc name=src capture-screen=true capture-screen-cursor=true ! queue max-size-buffers=3 leaky=downstream", nil
	case "windows":
		switch {
		case hasElem("d3d11screencapturesrc"):
			return "d3d11screencapturesrc name=src show-cursor=true ! d3d11download ! queue max-size-buffers=3 leaky=downstream", nil
		case hasElem("dx9screencapsrc"):
			return "dx9screencapsrc name=src cursor=true ! queue max-size-buffers=3 leaky=downstream", nil
		case hasElem("gdiscreencapsrc"):
			return "gdiscreencapsrc name=src cursor=true ! queue max-size-buffers=3 leaky=downstream", nil
		default:
			return "", errors.New("no Windows screen capture element found (install GStreamer complete runtime)")
		}
	default:
		return "", fmt.Errorf("screen capture is not supported on %s (use -test for pattern mode)", goos)
	}
}

func buildVideoEncoder(goos string, cfg captureConfig, hasElem func(string) bool) (encPart string, encoderName string) {
	keyInt := min(max(cfg.FPS*10, 300), 1024)
	cpbSize := max(cfg.Bitrate/10, 200)

	switch goos {
	case "linux":
		if hasElem("vapostproc") && hasElem("vah264enc") && !cfg.TestSrc {
			return fmt.Sprintf(
				"vapostproc ! videorate ! video/x-raw(memory:VAMemory),format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
					"queue max-size-buffers=2 leaky=downstream ! "+
					"vah264enc name=enc rate-control=cbr b-frames=0 ref-frames=1 target-usage=7 bitrate=%d cpb-size=%d key-int-max=%d",
				cfg.Width, cfg.Height, cfg.FPS, cfg.Bitrate, cpbSize, keyInt,
			), "Intel VA-API zero-copy"
		}
		if hasElem("vah264enc") {
			return fmt.Sprintf(
				"videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
					"queue max-size-buffers=2 leaky=downstream ! "+
					"vah264enc name=enc rate-control=cbr b-frames=0 ref-frames=1 target-usage=7 bitrate=%d cpb-size=%d key-int-max=%d",
				cfg.Width, cfg.Height, cfg.FPS, cfg.Bitrate, cpbSize, keyInt,
			), "Intel VA-API"
		}
	case "darwin":
		for _, vt := range []string{"vtenc_h264_hw", "vtenc_h264"} {
			if hasElem(vt) {
				return fmt.Sprintf(
					"videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
						"queue max-size-buffers=2 leaky=downstream ! "+
						"%s name=enc realtime=true allow-frame-reordering=false bitrate=%d max-keyframe-interval=%d",
					cfg.Width, cfg.Height, cfg.FPS, vt, cfg.Bitrate, keyInt,
				), "Apple VideoToolbox"
			}
		}
	case "windows":
		if hasElem("mfh264enc") {
			return fmt.Sprintf(
				"videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
					"queue max-size-buffers=2 leaky=downstream ! "+
					"mfh264enc name=enc low-latency=true rate-control=cbr bitrate=%d gop-size=%d",
				cfg.Width, cfg.Height, cfg.FPS, cfg.Bitrate, keyInt,
			), "Windows Media Foundation"
		}
		if hasElem("nvh264enc") {
			return fmt.Sprintf(
				"videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
					"queue max-size-buffers=2 leaky=downstream ! "+
					"nvh264enc name=enc rc-mode=cbr zerolatency=true bitrate=%d gop-size=%d",
				cfg.Width, cfg.Height, cfg.FPS, cfg.Bitrate, keyInt,
			), "NVIDIA NVENC"
		}
	}

	return fmt.Sprintf(
		"videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,width=%d,height=%d,framerate=%d/1 ! "+
			"queue max-size-buffers=2 leaky=downstream ! "+
			"x264enc name=enc tune=zerolatency speed-preset=ultrafast bframes=0 ref=1 bitrate=%d key-int-max=%d",
		cfg.Width, cfg.Height, cfg.FPS, cfg.Bitrate, keyInt,
	), "x264 CPU"
}

func buildVideoPipeline(cfg captureConfig, udpPort int) (pipelineDesc string, encoderName string, err error) {
	return buildVideoPipelineForOS(runtime.GOOS, cfg, udpPort, hasGstElement)
}

func buildVideoPipelineForOS(goos string, cfg captureConfig, udpPort int, hasElem func(string) bool) (string, string, error) {
	srcPart, err := buildVideoSource(goos, cfg, hasElem)
	if err != nil {
		return "", "", err
	}
	encPart, encoderName := buildVideoEncoder(goos, cfg, hasElem)

	pipelineDesc := fmt.Sprintf(
		"%s ! %s ! video/x-h264,profile=constrained-baseline,stream-format=byte-stream,alignment=au ! "+
			"rtph264pay name=pay pt=96 mtu=1200 config-interval=-1 aggregate-mode=zero-latency ! "+
			"udpsink host=127.0.0.1 port=%d sync=false async=false",
		srcPart, encPart, udpPort,
	)
	return pipelineDesc, encoderName, nil
}

func startVideoCapture(
	ctx context.Context,
	wg *sync.WaitGroup,
	cfg captureConfig,
	track *webrtc.TrackLocalStaticRTP,
	frames *frameBroadcaster,
) (string, *encoderController, error) {
	udpAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return "", nil, err
	}
	_ = conn.SetReadBuffer(udpReadBufBytes)
	port := conn.LocalAddr().(*net.UDPAddr).Port

	pipelineDesc, encoderName, err := buildVideoPipeline(cfg, port)
	if err != nil {
		_ = conn.Close()
		return "", nil, err
	}

	pyBin, err := findPython()
	if err != nil {
		_ = conn.Close()
		return "", nil, err
	}

	cmd := exec.CommandContext(ctx, pyBin, "-u", "-c", gstHelperScript, pipelineDesc)
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = subprocessWaitDelay
	if !cfg.TestSrc && cfg.Portal != nil && cfg.Portal.pwFile != nil {
		cmd.ExtraFiles = []*os.File{cfg.Portal.pwFile}
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = conn.Close()
		return "", nil, err
	}

	ctrl := newEncoderController(stdin, cfg.MinBitrate, cfg.Bitrate)
	cmd.Cancel = func() error {
		ctrl.Close()
		return terminateProcess(cmd.Process)
	}

	if err := cmd.Start(); err != nil {
		ctrl.Close()
		_ = conn.Close()
		return "", nil, fmt.Errorf("start GStreamer helper: %w", err)
	}

	webrtcCh := make(chan rtp.Packet, fanoutQueueDepth)
	webcodecsCh := make(chan rtpFrame, fanoutQueueDepth)

	wg.Add(3)
	go func() {
		defer wg.Done()
		for pkt := range webrtcCh {
			p := pkt
			if err := track.WriteRTP(&p); err != nil && ctx.Err() == nil {
				log.Printf("[video] rtp write error: %v", err)
			}
		}
	}()

	go func() {
		defer wg.Done()
		for f := range webcodecsCh {
			if frames != nil {
				frames.PushRTPPayload(f.payload, f.marker)
			}
		}
	}()

	go func() {
		<-ctx.Done()
		ctrl.Close()
		_ = conn.Close()
	}()

	go func() {
		defer func() {
			close(webrtcCh)
			close(webcodecsCh)
			_ = conn.Close()
			_ = cmd.Wait()
			wg.Done()
		}()
		buf := make([]byte, rtpPacketBufSize)
		var pkts uint64
		lastLog := time.Now()
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				if !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
					log.Printf("[video] udp read error: %v", err)
				}
				return
			}
			rawCopy := make([]byte, n)
			copy(rawCopy, buf[:n])
			var pkt rtp.Packet
			if err := pkt.Unmarshal(rawCopy); err != nil {
				continue
			}

			if frames != nil && len(pkt.Payload) > 0 {
				wcPayload := make([]byte, len(pkt.Payload))
				copy(wcPayload, pkt.Payload)
				select {
				case webcodecsCh <- rtpFrame{payload: wcPayload, marker: pkt.Marker}:
				default:
				}
			}

			select {
			case webrtcCh <- pkt:
			default:
			}

			pkts++
			if time.Since(lastLog) >= 5*time.Second {
				log.Printf("[video] %d RTP packets forwarded", pkts)
				lastLog = time.Now()
			}
		}
	}()

	return encoderName, ctrl, nil
}
