package main

import (
	"testing"
	"time"
)

func TestNewSlotMonitorCommandCode(t *testing.T) {
	cfg := SlotConfig{
		ID:           "cc-slot-1",
		Harness:      "opencode",
		AuthProvider: "commandcode",
		Label:        "CommandCode Slot",
		Home:         t.TempDir(),
	}
	mon := NewSlotMonitor(cfg, 10*time.Second, 30*time.Second, 60*time.Second, 5*time.Second)
	if mon == nil {
		t.Fatal("expected non-nil SlotMonitor")
	}
	if mon.cfg.AuthProvider != "commandcode" {
		t.Fatalf("expected auth_provider 'commandcode', got %q", mon.cfg.AuthProvider)
	}
	snap := mon.Get()
	if snap.AccountID != "cc-slot-1" || snap.Status != "loading" {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}
}
