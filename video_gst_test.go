//go:build !darwin

package main

import (
	"strings"
	"testing"
)

func TestBuildVideoPipelinePerOS(t *testing.T) {
	cfg := captureConfig{Width: 1920, Height: 1080, FPS: 60, Bitrate: 4000, MinBitrate: 1500}

	has := func(allowed ...string) func(string) bool {
		set := make(map[string]bool, len(allowed))
		for _, a := range allowed {
			set[a] = true
		}
		return func(name string) bool { return set[name] }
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

func TestParseWpctlNodeName(t *testing.T) {
	sample := `id 56, type PipeWire:Interface:Node
    factory.id = "18"
  * node.name = "alsa_output.pci-0000_00_1f.3.analog-stereo"
    media.class = "Audio/Sink"
`
	if got := parseWpctlNodeName(sample); got != "alsa_output.pci-0000_00_1f.3.analog-stereo" {
		t.Fatalf("parseWpctlNodeName = %q", got)
	}
}
