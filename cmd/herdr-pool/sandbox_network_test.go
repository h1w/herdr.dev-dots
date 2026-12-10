package main

import (
	"strings"
	"testing"
)

func TestBuildBwrapArgsPassesThroughTunOnlyInHostMode(t *testing.T) {
	home := t.TempDir()
	const tunBind = "--dev-bind-try /dev/net/tun /dev/net/tun"
	for _, mode := range []string{NetModeHost, NetModeIsolated, NetModeOffline} {
		t.Run(mode, func(t *testing.T) {
			args := buildBwrapArgs(home, Paths{}, WorkspaceResolution{Cwd: home, SpaceKey: home},
				mode, &SandboxLayout{}, nil, nil, nil, []string{"/bin/true"})
			joined := strings.Join(args, " ")
			wantHost := mode == NetModeHost
			if strings.Contains(joined, tunBind) != wantHost || strings.Contains(joined, "/dev/net/tun") != wantHost {
				t.Fatalf("expected optional TUN mount only for Host mode, got %v", args)
			}
			if strings.Contains(joined, "--cap-add") {
				t.Fatalf("TUN passthrough must not grant capabilities, got %v", args)
			}
		})
	}
}
