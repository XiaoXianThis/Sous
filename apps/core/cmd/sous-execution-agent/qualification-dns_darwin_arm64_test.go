//go:build cgo && darwin && arm64

package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
)

// Probe the same limited-network VM as the install-only test without running
// an installer, starting an adapter, or reading provider credentials.
func TestLiveP3GuestDNS(t *testing.T) {
	if os.Getenv("SOUS_TEST_P3_GUEST_DNS") != "1" {
		t.Skip("set SOUS_TEST_P3_GUEST_DNS=1 to probe Guest DNS without a model")
	}
	ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
	defer stop()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "registry.npmjs.org")
	if err != nil || len(ips) == 0 {
		t.Fatal("host resolver returned no IPv4 address for the npm registry")
	}
	w, _ := qualificationWorkstation(t, qualificationPaths(t), "")
	s, err := w.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	args := []string{"python3", "-I", "-c", qualificationDNSProbe, ips[0].String()}
	// Optional independently resolved public A record for this same registry.
	if public := os.Getenv("SOUS_TEST_P3_REGISTRY_IPV4"); public != "" {
		args = append(args, public)
	}
	var out bytes.Buffer
	code, err := s.Stream(ctx, "root", "/", nil, args, nil, &out, 40*time.Second)
	t.Log(redact.Mask(strings.TrimSpace(out.String())))
	if err != nil || code != 0 {
		t.Fatalf("DNS diagnostic command did not complete: code=%d err=%v", code, err)
	}
}

const qualificationDNSProbe = `
import ipaddress
from pathlib import Path
import socket
import ssl
import struct
import subprocess
import sys

name = 'registry.npmjs.org'
conf = Path('/etc/resolv.conf').read_text()
print('/etc/resolv.conf:')
print(conf, end='' if conf.endswith('\n') else '\n')
try:
    result = subprocess.run(['getent', 'ahostsv4', name], capture_output=True, text=True, timeout=12)
    print('getent exit:', result.returncode)
    print(result.stdout.strip() or '(no IPv4 addresses)')
except subprocess.TimeoutExpired:
    print('getent: timed out')

# A real A query distinguishes a reachable UDP socket from a responding resolver.
query = struct.pack('!HHHHHH', 0x5353, 0x0100, 1, 0, 0, 0)
query += b''.join(bytes([len(label)]) + label.encode() for label in name.split('.')) + b'\0' + struct.pack('!HH', 1, 1)

def read_exact(sock, count):
    data = b''
    while len(data) < count:
        part = sock.recv(count - len(data))
        if not part:
            raise EOFError('connection closed')
        data += part
    return data

for line in conf.splitlines():
    fields = line.split()
    if len(fields) < 2 or fields[0] != 'nameserver':
        continue
    resolver = fields[1]
    family = socket.AF_INET6 if ipaddress.ip_address(resolver).version == 6 else socket.AF_INET
    for label, kind in [('UDP', socket.SOCK_DGRAM), ('TCP', socket.SOCK_STREAM)]:
        try:
            with socket.socket(family, kind) as sock:
                sock.settimeout(4)
                sock.connect((resolver, 53))
                if kind == socket.SOCK_STREAM:
                    print(f'{resolver}:53 TCP connected')
                    sock.sendall(struct.pack('!H', len(query)) + query)
                    response = read_exact(sock, struct.unpack('!H', read_exact(sock, 2))[0])
                else:
                    sock.send(query)
                    response = sock.recv(4096)
                ident, flags, _, count, _, _ = struct.unpack('!HHHHHH', response[:12])
                if ident != 0x5353 or not flags & 0x8000:
                    raise ValueError('not a response to this query')
                print(f'{resolver}:53 {label} rcode={flags & 15} answers={count}')
        except (OSError, EOFError, ValueError, struct.error) as err:
            print(f'{resolver}:53 {label}: {type(err).__name__}: {err}')

for source, value in zip(('host resolver', 'public A record'), sys.argv[1:]):
    address = ipaddress.IPv4Address(value)
    if source == 'public A record' and not address.is_global:
        raise ValueError('expected a public registry IPv4 address')
    destination = f'{name} by {source} IPv4 {address}:443'
    try:
        with socket.create_connection((str(address), 443), timeout=4) as conn:
            print(f'{destination} TCP connected')
            try:
                with ssl.create_default_context().wrap_socket(conn, server_hostname=name):
                    print(f'{destination} TLS certificate verified')
            except OSError as err:
                print(f'{destination} TLS: {type(err).__name__}: {err}')
    except OSError as err:
        print(f'{destination} TCP: {type(err).__name__}: {err}')
`
