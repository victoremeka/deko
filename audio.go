//go:build !darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/pion/webrtc/v4"
)

// defaultAudioMonitor returns the default system audio sink monitor, if available.
func defaultAudioMonitor() string {
	if out, err := exec.Command("pactl", "get-default-sink").Output(); err == nil {
		if sink := strings.TrimSpace(string(out)); sink != "" {
			return sink + ".monitor"
		}
	}
	if out, err := exec.Command("wpctl", "inspect", "@DEFAULT_AUDIO_SINK@").Output(); err == nil {
		if nodeName := parseWpctlNodeName(string(out)); nodeName != "" {
			return nodeName + ".monitor"
		}
	}
	return ""
}

func parseWpctlNodeName(out string) string {
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if !strings.HasPrefix(trimmed, "node.name") {
			continue
		}
		_, rhs, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(rhs), `"`)
		if val != "" {
			return val
		}
	}
	return ""
}

func buildAudioSourceArgs(goos string, hasElem func(string) bool) (args []string, label string, err error) {
	switch goos {
	case "linux":
		if !hasElem("pulsesrc") {
			return nil, "", errors.New("pulsesrc GStreamer element not installed")
		}
		mon := defaultAudioMonitor()
		if mon == "" {
			return nil, "", errors.New("could not detect default PulseAudio/PipeWire monitor")
		}
		return []string{"pulsesrc", fmt.Sprintf("device=%s", mon)}, mon, nil
	case "windows":
		if !hasElem("wasapi2src") {
			return nil, "", errors.New("wasapi2src GStreamer element not installed")
		}
		return []string{"wasapi2src", "loopback=true"}, "WASAPI loopback", nil
	case "darwin":
		return nil, "", errors.New("system audio loopback is not built in on macOS")
	default:
		return nil, "", fmt.Errorf("audio capture unsupported on %s", goos)
	}
}

func startAudioCapture(ctx context.Context, wg *sync.WaitGroup, track *webrtc.TrackLocalStaticRTP) error {
	if !hasGstElement("opusenc") || !hasGstElement("rtpopuspay") {
		return errors.New("opusenc/rtpopuspay not installed")
	}
	srcArgs, srcLabel, err := buildAudioSourceArgs(runtime.GOOS, hasGstElement)
	if err != nil {
		return err
	}

	udpAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return err
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port

	args := []string{"-q"}
	args = append(args, srcArgs...)
	args = append(args,
		"!", "audioconvert",
		"!", "audioresample",
		"!", "audio/x-raw,channels=2,rate=48000",
		"!", "opusenc", "bitrate=128000", "frame-size=10", "audio-type=restricted-lowdelay",
		"!", "rtpopuspay", "pt=111",
		"!", "udpsink", "host=127.0.0.1", fmt.Sprintf("port=%d", port), "sync=false", "async=false",
	)

	cmd := exec.CommandContext(ctx, "gst-launch-1.0", args...)
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = subprocessWaitDelay
	cmd.Cancel = func() error {
		return terminateProcess(cmd.Process)
	}
	if err := cmd.Start(); err != nil {
		_ = conn.Close()
		return fmt.Errorf("start gst-launch-1.0 audio: %w", err)
	}

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	wg.Add(1)
	go func() {
		defer func() {
			_ = conn.Close()
			_ = cmd.Wait()
			wg.Done()
		}()
		buf := make([]byte, rtpPacketBufSize)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = track.Write(buf[:n])
		}
	}()

	log.Printf("[audio] streaming system audio from %s (Opus 48kHz)", srcLabel)
	return nil
}
