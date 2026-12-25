//go:build linux

package main

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestExtractNodeID(t *testing.T) {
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
}
