package main

// The model relay: an agent inside the Guest talks a model API to a
// loopback endpoint, and every request is relayed, as one frame, to the
// host over this process's stdin/stdout. The host answers with the user's
// chosen model. No key, no upstream address and no host capability is ever
// inside the Guest.

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

const shimAddr = "127.0.0.1:18080"

type relay struct {
	mu    sync.Mutex
	in    *bufio.Scanner
	out   io.Writer
	count int
}

func (r *relay) roundTrip(path string, body []byte) (*guestwork.HTTPReply, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	if r.count > guestwork.MaxHTTPRequests {
		return nil, errors.New("model request budget exhausted")
	}
	if err := guestwork.Encode(r.out, guestwork.Request{Kind: "http", Path: path, Body: string(body)}); err != nil {
		return nil, err
	}
	reply, err := next(r.in)
	if err != nil || reply.HTTP == nil || reply.Message != nil || reply.Goal != "" {
		return nil, errors.New("invalid relay reply")
	}
	return reply.HTTP, nil
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet && req.URL.Path == "/v1/models" {
		r.answer(w, "/v1/models", nil)
		return
	}
	if req.Method != http.MethodPost || !guestwork.HTTPPath(req.URL.Path) {
		http.NotFound(w, req)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, guestwork.MaxFrame/2))
	if err != nil || len(body) >= guestwork.MaxFrame/2 {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	r.answer(w, req.URL.Path, body)
}

func (r *relay) answer(w http.ResponseWriter, path string, body []byte) {
	resp, err := r.roundTrip(path, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", resp.Type)
	w.WriteHeader(resp.Status)
	io.WriteString(w, resp.Body)
}

// serveRelay starts the loopback endpoint; the returned func stops it.
func serveRelay(in *bufio.Scanner, out io.Writer) (func(), error) {
	ln, err := net.Listen("tcp", shimAddr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: &relay{in: in, out: out}, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	return func() { _ = srv.Close() }, nil
}
