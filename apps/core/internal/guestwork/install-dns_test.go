package guestwork

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

func TestInstallDNS(t *testing.T) {
	a, _ := AgentByID("codex")
	for _, tc := range []struct {
		name string
		ips  []string
		err  error
		fake bool
	}{
		{"fake lower boundary", []string{"198.18.0.0"}, nil, true},
		{"normal", []string{"198.17.255.255", "198.20.0.0", "104.16.24.34"}, nil, false},
		{"mixed", []string{"104.16.24.34", "198.19.255.255", "2606:4700::1"}, nil, true},
		{"IPv6", []string{"2606:4700::1"}, nil, false},
		{"mapped fake", []string{"::ffff:198.18.0.9"}, nil, true},
		{"lookup failure", nil, errors.New("NXDOMAIN"), false},
		{"partial answer", []string{"198.18.0.9"}, errors.New("resolver timeout"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckInstallDNS(t.Context(), a, func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if network != "ip" || host != "registry.npmjs.org" {
					t.Fatalf("unexpected DNS question %s %s", network, host)
				}
				var ips []netip.Addr
				for _, ip := range tc.ips {
					ips = append(ips, netip.MustParseAddr(ip))
				}
				return ips, tc.err
			})
			var fake *ProxyFakeIPError
			if tc.fake != errors.As(err, &fake) || tc.fake && fake.Host != "registry.npmjs.org" || !tc.fake && err != nil {
				t.Fatalf("unexpected preflight result: %v", err)
			}
		})
	}
}

func TestInstallDNSChecksInstallerOriginsAfterLookupFailure(t *testing.T) {
	a, _ := AgentByID("cursor")
	var visited []string
	err := CheckInstallDNS(t.Context(), a, func(_ context.Context, _, host string) ([]netip.Addr, error) {
		visited = append(visited, host)
		if len(visited) == 1 {
			return nil, errors.New("NXDOMAIN")
		}
		return []netip.Addr{netip.MustParseAddr("198.19.1.1")}, nil
	})
	var fake *ProxyFakeIPError
	if !reflect.DeepEqual(visited, []string{"cursor.com", "downloads.cursor.com"}) || !errors.As(err, &fake) || fake.Host != visited[1] {
		t.Fatalf("origins = %v, preflight = %v", visited, err)
	}
	for _, a := range Agents {
		if len(a.InstallHosts()) == 0 {
			t.Errorf("no installer origins for %s", a.ID)
		}
	}
}
