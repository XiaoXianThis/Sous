package cloudsvc

import (
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// limiter is an in-memory sliding-window counter per key. It is per process:
// the service runs as a single instance (one SQLite file).
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	now  func() time.Time
}

func newLimiter() *limiter {
	return &limiter{hits: map[string][]time.Time{}, now: func() time.Time { return nowFunc() }}
}

// allow records a hit for key and reports whether it is within max per window.
func (l *limiter) allow(key string, max int, window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	kept := l.hits[key][:0]
	for _, h := range l.hits[key] {
		if t.Sub(h) < window {
			kept = append(kept, h)
		}
	}
	if len(kept) >= max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, t)
	return true
}

// count reports hits within window without recording one.
func (l *limiter) count(key string, window time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, h := range l.hits[key] {
		if l.now().Sub(h) < window {
			n++
		}
	}
	return n
}

func (l *limiter) add(key string) {
	l.mu.Lock()
	l.hits[key] = append(l.hits[key], l.now())
	l.mu.Unlock()
}

func (l *limiter) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	for k, hs := range l.hits {
		if len(hs) == 0 || t.Sub(hs[len(hs)-1]) > 24*time.Hour {
			delete(l.hits, k)
		}
	}
}

// clientIP is the peer address, or the last X-Forwarded-For hop when the
// service runs behind a trusted proxy.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
