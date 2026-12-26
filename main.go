package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

func getLANIPs() []string {
	var ips []string
	seen := map[string]bool{}
	add := func(ip string) {
		if ip != "" && !seen[ip] {
			seen[ip] = true
			ips = append(ips, ip)
		}
	}

	if conn, err := net.Dial("udp4", "8.8.8.8:80"); err == nil {
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			add(addr.IP.String())
		}
		_ = conn.Close()
	}

	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if strings.HasPrefix(iface.Name, "virbr") || strings.HasPrefix(iface.Name, "docker") {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				if ip4 := ipnet.IP.To4(); ip4 != nil {
					add(ip4.String())
				}
			}
		}
	}
	if len(ips) == 0 {
		ips = append(ips, "127.0.0.1")
	}
	return ips
}

func printBanner(cfg Config, encName string, ips []string, tlsEnabled bool) {
	tokenQS := ""
	if cfg.AuthRequired() {
		tokenQS = "/?token=" + cfg.Token
	}

	primaryURL := fmt.Sprintf("http://%s:%d%s", ips[0], cfg.Port, tokenQS)
	fmt.Printf("\ndeko %s — %d×%d @ %d fps (%s, %d–%d kbps)\n", version, cfg.Width, cfg.Height, cfg.FPS, encName, cfg.MinBitrate, cfg.Bitrate)
	fmt.Println("\nWebRTC (any browser):")
	for _, ip := range ips {
		fmt.Printf("  http://%s:%d%s\n", ip, cfg.Port, tokenQS)
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		fmt.Printf("  http://%s.local:%d%s\n", strings.ToLower(host), cfg.Port, tokenQS)
	}
	if tlsEnabled {
		fmt.Println("\nWebCodecs (lowest latency):")
		for _, ip := range ips {
			fmt.Printf("  https://%s:%d%s\n", ip, cfg.TLSPort, tokenQS)
		}
	}
	if cfg.AuthRequired() {
		fmt.Printf("\nToken: %s  (pass -no-auth on a trusted LAN)\n", cfg.Token)
	}
	if !cfg.NoQR {
		if qr, err := qrcode.New(primaryURL, qrcode.Low); err == nil {
			fmt.Println(qr.ToSmallString(false))
		}
	}
	fmt.Println("Press Ctrl+C to stop.")
}

func run(args []string) error {
	cfg, err := parseFlags(args, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if cfg.ShowVersion {
		fmt.Printf("deko %s\n", version)
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := preflightDependencies(); err != nil {
		return fmt.Errorf("dependency check failed: %w", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var portal *portalSession
	if cfg.TestSrc {
		log.Println("Using animated test pattern (-test)")
	} else {
		portal, err = startScreenCastPortal(ctx)
		if err != nil {
			return fmt.Errorf("screen capture portal failed: %w", err)
		}
		if portal != nil {
			defer portal.Close()
			log.Printf("Screen capture authorized (PipeWire node %d)", portal.nodeID)
		}
	}

	wantAudio := cfg.Audio && !cfg.TestSrc && runtime.GOOS != "darwin"
	hub, err := newBroadcastHub(wantAudio, cfg.MaxDelayMs, cfg.MinBitrate, cfg.Bitrate, cfg.MaxViewers)
	if err != nil {
		return fmt.Errorf("WebRTC hub init failed: %w", err)
	}
	defer hub.Close()

	frames := newFrameBroadcaster(cfg.MaxViewers)

	var wg sync.WaitGroup
	encName, encCtrl, err := startVideoCapture(ctx, &wg, captureConfig{
		Width:      cfg.Width,
		Height:     cfg.Height,
		FPS:        cfg.FPS,
		Bitrate:    cfg.Bitrate,
		MinBitrate: cfg.MinBitrate,
		TestSrc:    cfg.TestSrc,
		Portal:     portal,
	}, hub.videoTrack, frames)
	if err != nil {
		return fmt.Errorf("video capture failed: %w", err)
	}
	hub.SetEncoderController(encCtrl)
	frames.SetEncoderController(encCtrl)

	if wantAudio && hub.audioTrack != nil {
		if err := startAudioCapture(ctx, &wg, hub.audioTrack); err != nil {
			log.Printf("[audio] disabled: %v", err)
		}
	}

	ips := getLANIPs()
	var tlsCfg *tls.Config
	if cfg.TLSPort > 0 {
		tlsCfg, err = loadOrGenerateTLS(ips, cfg.TLSCertPath, cfg.TLSKeyPath)
		if err != nil {
			log.Printf("[tls] disabled: %v", err)
		}
	}

	var tlsLn net.Listener
	if tlsCfg != nil {
		rawLn, lerr := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.TLSPort))
		if lerr != nil {
			log.Printf("[tls] listen error on :%d: %v", cfg.TLSPort, lerr)
		} else {
			tlsLn = tls.NewListener(rawLn, tlsCfg)
		}
	}

	handler := newHTTPHandler(cfg, hub, frames, tlsLn != nil)
	httpSrv := newHardenedServer(fmt.Sprintf("0.0.0.0:%d", cfg.Port), handler)

	var tlsSrv *http.Server
	if tlsLn != nil {
		tlsSrv = newHardenedServer(fmt.Sprintf("0.0.0.0:%d", cfg.TLSPort), handler)
		tlsSrv.TLSConfig = tlsCfg
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tlsSrv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("[tls] server error: %v", err)
			}
		}()
	}

	printBanner(cfg, encName, ips, tlsSrv != nil)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = httpSrv.Shutdown(shutCtx)
		if tlsSrv != nil {
			_ = tlsSrv.Shutdown(shutCtx)
		}
	}()

	err = httpSrv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		cancel()
		<-shutdownDone
		wg.Wait()
		return fmt.Errorf("HTTP server error: %w", err)
	}

	cancel()
	<-shutdownDone
	wg.Wait()
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("%v", err)
	}
}
