package main

// Model relays live on one ephemeral loopback port per process with a
// per-incarnation credential. No upstream address or credential enters Guest.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

// relay is only the legacy one-shot child's synchronous wire adapter.
type relay struct {
	mu    sync.Mutex
	in    *bufio.Scanner
	out   io.Writer
	count int
}

func (r *relay) roundTrip(_ context.Context, path string, body []byte) (*guestwork.HTTPReply, error) {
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
	if err != nil || reply.HTTP == nil || reply.Message != nil || reply.Goal != "" || reply.HTTP.Status < 200 || reply.HTTP.Status > 599 {
		return nil, errors.New("invalid relay reply")
	}
	return reply.HTTP, nil
}

func relayPath(wire, path string) bool {
	switch path {
	case "/v1/models":
		return true
	case "/v1/responses":
		return wire == "responses"
	case "/v1/chat/completions":
		return wire == "chat"
	case "/v1/messages", "/v1/messages/count_tokens":
		return wire == "messages"
	}
	return false
}

// serveRelay returns the actual URL, credential and close function for one
// agent. Even another agent in the same loopback namespace can't authenticate.
func serveRelay(wire string, roundTrip func(context.Context, string, []byte) (*guestwork.HTTPReply, error)) (string, string, func(), error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	var b [32]byte
	rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	slots := make(chan struct{}, 8)
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 &&
			(wire != "messages" || subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Api-Key")), []byte(token)) != 1) {
			http.Error(w, "invalid relay credential", http.StatusUnauthorized)
			return
		}
		path := req.URL.Path
		method := http.MethodPost
		if path == "/v1/models" {
			method = http.MethodGet
		}
		if req.Method != method || !relayPath(wire, path) {
			http.NotFound(w, req)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "relay busy", http.StatusServiceUnavailable)
			return
		}
		var body []byte
		if method == http.MethodPost {
			body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, guestwork.MaxFrame/2))
			if err != nil {
				http.Error(w, "invalid model body", http.StatusRequestEntityTooLarge)
				return
			}
			if len(body) == 0 {
				http.Error(w, "missing model body", http.StatusBadRequest)
				return
			}
			answerModel(w, req, roundTrip, path, body)
			return
		}
		answerModel(w, req, roundTrip, path, body)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, WriteTimeout: 3 * time.Minute, MaxHeaderBytes: 16 << 10}
	go srv.Serve(ln)
	return "http://" + ln.Addr().String(), token, func() { _ = srv.Close() }, nil
}

func answerModel(w http.ResponseWriter, req *http.Request, roundTrip func(context.Context, string, []byte) (*guestwork.HTTPReply, error), path string, body []byte) {
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Minute)
	defer cancel()
	resp, err := roundTrip(ctx, path, body)
	if err != nil {
		http.Error(w, "model relay unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", resp.Type)
	w.WriteHeader(resp.Status)
	io.WriteString(w, resp.Body)
}
