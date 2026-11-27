package guestwork

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"
)

const (
	FailureProxyFakeIP  = "proxy_fake_ip"
	ProxyFakeIPTitle    = "本机代理拦住了助手安装"
	ProxyFakeIPExitCode = 76 // reserved by sous-sandbox, never a propagated Guest exit code
)

var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")

// InstallHosts lists the origins needed by each built-in installer. Keep this
// in sync with the fixed npm registry, Kiro archive and Cursor bootstrap and
// archive URLs. This does not authorize an origin in the network policy.
func (a Agent) InstallHosts() []string {
	if len(a.npmPackages) != 0 {
		return []string{"registry.npmjs.org"}
	}
	switch a.ID {
	case "kiro":
		return []string{"prod.download.cli.kiro.dev"}
	case "cursor":
		return []string{"cursor.com", "downloads.cursor.com"}
	default:
		return nil
	}
}

type ProxyFakeIPError struct{ Host string }

func (e *ProxyFakeIPError) Error() string { return ProxyFakeIPDetail(e.Host) }

func ProxyFakeIPDetail(host string) string {
	return fmt.Sprintf("代理正以 fake-IP 模式解析 %s。请在代理里把它设为直连解析：Clash/Mihomo 加到 fake-ip-filter，Surge 加到 always-real-ip，改完点重试。", host)
}

// CheckInstallDNS is diagnostic only. No alternate resolver, IP substitution
// or network-policy exceptions: the Guest must still pass the real checks.
func CheckInstallDNS(ctx context.Context, a Agent, lookup func(context.Context, string, string) ([]netip.Addr, error)) error {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	for _, host := range a.InstallHosts() {
		if err := ctx.Err(); err != nil {
			return err
		}
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		ips, _ := lookup(check, "ip", host)
		cancel()
		// Even a partial answer can positively identify fake-IP. An empty
		// answer or lookup error alone is not evidence of fake-IP.
		for _, ip := range ips {
			if fakeIPRange.Contains(ip.Unmap()) {
				return &ProxyFakeIPError{Host: host}
			}
		}
	}
	return ctx.Err()
}
