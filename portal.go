//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	portalDest    = "org.freedesktop.portal.Desktop"
	portalPath    = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	portalIface   = "org.freedesktop.portal.ScreenCast"
	portalReqFace = "org.freedesktop.portal.Request"
)

type portalSession struct {
	conn   *dbus.Conn
	pwFile *os.File
	nodeID uint32
}

func randHandleToken(prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(b), nil
}

// startScreenCastPortal requests a Wayland screen capture stream via the XDG ScreenCast portal.
func startScreenCastPortal(ctx context.Context) (*portalSession, error) {
	log.Println("Opening desktop screen share picker...")
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect session dbus: %w", err)
	}

	names := conn.Names()
	if len(names) == 0 {
		_ = conn.Close()
		return nil, errors.New("dbus session bus returned no unique connection name")
	}
	sender := strings.ReplaceAll(strings.TrimPrefix(names[0], ":"), ".", "_")
	obj := conn.Object(portalDest, portalPath)

	callRequest := func(method string, invoke func(token string) *dbus.Call) (map[string]dbus.Variant, error) {
		tok, err := randHandleToken("deko")
		if err != nil {
			return nil, fmt.Errorf("generate portal token: %w", err)
		}
		reqPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", sender, tok))

		if err := conn.AddMatchSignal(
			dbus.WithMatchObjectPath(reqPath),
			dbus.WithMatchInterface(portalReqFace),
			dbus.WithMatchMember("Response"),
		); err != nil {
			return nil, err
		}
		defer func() {
			_ = conn.RemoveMatchSignal(
				dbus.WithMatchObjectPath(reqPath),
				dbus.WithMatchInterface(portalReqFace),
				dbus.WithMatchMember("Response"),
			)
		}()

		sigCh := make(chan *dbus.Signal, 4)
		conn.Signal(sigCh)
		defer conn.RemoveSignal(sigCh)

		if err := invoke(tok).Err; err != nil {
			return nil, fmt.Errorf("portal %s call: %w", method, err)
		}

		for {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("portal %s aborted: %w", method, ctx.Err())
			case sig, ok := <-sigCh:
				if !ok {
					return nil, fmt.Errorf("portal %s closed without response", method)
				}
				if sig.Path != reqPath || sig.Name != portalReqFace+".Response" {
					continue
				}
				if len(sig.Body) < 2 {
					return nil, fmt.Errorf("portal %s malformed response", method)
				}
				code, _ := sig.Body[0].(uint32)
				results, _ := sig.Body[1].(map[string]dbus.Variant)
				if code != 0 {
					return nil, fmt.Errorf("portal %s cancelled or failed (code=%d)", method, code)
				}
				return results, nil
			}
		}
	}

	sessTok, err := randHandleToken("sess")
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	res, err := callRequest("CreateSession", func(tok string) *dbus.Call {
		return obj.CallWithContext(ctx, portalIface+".CreateSession", 0, map[string]dbus.Variant{
			"handle_token":         dbus.MakeVariant(tok),
			"session_handle_token": dbus.MakeVariant(sessTok),
		})
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	sessHandleStr, ok := res["session_handle"].Value().(string)
	if !ok || sessHandleStr == "" {
		_ = conn.Close()
		return nil, errors.New("portal CreateSession returned empty session_handle")
	}
	sessHandle := dbus.ObjectPath(sessHandleStr)

	// types=1 (Monitor), cursor_mode=2 (Embedded)
	_, err = callRequest("SelectSources", func(tok string) *dbus.Call {
		return obj.CallWithContext(ctx, portalIface+".SelectSources", 0, sessHandle, map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(tok),
			"types":        dbus.MakeVariant(uint32(1)),
			"multiple":     dbus.MakeVariant(false),
			"cursor_mode":  dbus.MakeVariant(uint32(2)),
		})
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	res, err = callRequest("Start", func(tok string) *dbus.Call {
		return obj.CallWithContext(ctx, portalIface+".Start", 0, sessHandle, "", map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(tok),
		})
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	nodeID, err := extractNodeID(res["streams"])
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	var pwFD dbus.UnixFD
	if err := obj.CallWithContext(ctx, portalIface+".OpenPipeWireRemote", 0, sessHandle, map[string]dbus.Variant{}).Store(&pwFD); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("OpenPipeWireRemote: %w", err)
	}
	pwFile := os.NewFile(uintptr(pwFD), "pipewire-remote")
	if pwFile == nil {
		_ = conn.Close()
		return nil, errors.New("OpenPipeWireRemote returned invalid file descriptor")
	}

	return &portalSession{
		conn:   conn,
		pwFile: pwFile,
		nodeID: nodeID,
	}, nil
}

func extractNodeID(v dbus.Variant) (uint32, error) {
	raw := v.Value()
	switch s := raw.(type) {
	case [][]any:
		if len(s) > 0 && len(s[0]) > 0 {
			if id, ok := s[0][0].(uint32); ok {
				return id, nil
			}
		}
	case []any:
		if len(s) > 0 {
			if tuple, ok := s[0].([]any); ok && len(tuple) > 0 {
				if id, ok := tuple[0].(uint32); ok {
					return id, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("could not extract PipeWire node ID from streams variant (%T)", raw)
}

func (p *portalSession) Close() {
	if p == nil {
		return
	}
	if p.pwFile != nil {
		_ = p.pwFile.Close()
	}
	if p.conn != nil {
		_ = p.conn.Close()
	}
}
