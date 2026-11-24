package main

import (
	"net"
	"strconv"
)

const defaultPort = 8787

// portFree reports whether 127.0.0.1:port can be bound right now.
func portFree(port int) bool {
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// choosePort keeps the saved port when it is free (so the WebView origin and
// its storage stay the same), then tries 8787, then asks the system for one.
// avoid lists ports that just failed to bind.
func choosePort(saved int, free func(int) bool, avoid ...int) (int, error) {
	skip := func(p int) bool {
		for _, a := range avoid {
			if a == p {
				return true
			}
		}
		return false
	}
	for _, p := range []int{saved, defaultPort} {
		if p >= 1024 && p <= 65535 && !skip(p) && free(p) {
			return p, nil
		}
	}
	for range 8 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		p := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		if !skip(p) {
			return p, nil
		}
	}
	return 0, net.ErrClosed
}

func originFor(port int) string { return "http://localhost:" + strconv.Itoa(port) }
