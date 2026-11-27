//go:build sous_e2e && darwin

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const e2eWorkspaceMarker = ".sous-e2e"
const e2eBridgePath = "/desktop-bridge"

func init() { desktopTestMain = runDesktopE2E }

func runDesktopE2E() (bool, error) {
	if !slices.Contains(os.Args[1:], "--e2e") {
		return false, nil
	}
	return true, serveDesktopE2E()
}

func serveDesktopE2E() error {
	if version != "dev" || !nativeUnlockSupported || !supportsAutoWork() {
		return errors.New("E2E mode requires a dev macOS Apple Silicon bundle with helpers")
	}
	if slices.Contains(os.Args[1:], "--debug-login") {
		return errors.New("E2E mode cannot use --debug-login")
	}
	project := os.Getenv("SOUS_E2E_PROJECT")
	if !filepath.IsAbs(project) {
		return errors.New("SOUS_E2E_PROJECT must be an absolute directory path")
	}
	if st, err := os.Lstat(project); err != nil || !st.IsDir() {
		return errors.New("SOUS_E2E_PROJECT must select a real directory")
	}
	home, lock, err := openE2EHome(os.Getenv("SOUS_HOME"), project)
	if err != nil {
		return err
	}
	defer lock.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	prefs := openPrefs(home)
	hub := &LocalHub{Home: home, NativeAuth: true, Prefs: prefs}
	defer hub.Stop()
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := hub.Ensure(startup); err != nil {
		return err
	}
	desktop := &desktopWorkspace{hub: hub, prefs: prefs}
	var login desktopReply
	if err := desktop.handle(nil, desktopRequest{Action: "auto-login"}, &login); err != nil {
		return err
	}
	// Only this headless desktop skips the same project verification as debug.
	// The Hub itself uses normal native auth, not a debug session.
	desktop.debug = true
	desktopTestProject = func(d *desktopWorkspace) string {
		if d == desktop {
			return project
		}
		return ""
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(secret[:])
	server := &http.Server{
		Handler:     e2eBridge(desktop, listener.Addr().String(), token),
		ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 5 * time.Second,
	}
	defer server.Close()
	bridge := "http://" + listener.Addr().String() + e2eBridgePath
	bridgeFile := filepath.Join(home, "e2e-bridge.json")
	loginFile := filepath.Join(home, "e2e-login.json")
	defer os.Remove(bridgeFile)
	defer os.Remove(loginFile)
	if err := writeE2EFile(bridgeFile, map[string]string{"url": bridge, "token": token}); err != nil {
		return err
	}
	if err := writeE2EFile(loginFile, map[string]string{"origin": hub.Origin(), "grant": login.Grant}); err != nil {
		return err
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		return nil
	case <-hub.done:
		return errors.New("E2E Hub exited")
	case err := <-serveErr:
		return err
	}
}

func openE2EHome(dir, project string) (string, *os.File, error) {
	st, err := os.Lstat(dir)
	if !filepath.IsAbs(dir) || err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		return "", nil, errors.New("SOUS_HOME must be an existing private (0700) absolute directory")
	}
	home, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, err
	}
	project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return "", nil, err
	}
	overlaps := func(dir, other string) bool {
		rel, err := filepath.Rel(dir, other)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if overlaps(home, project) || overlaps(project, home) {
		return "", nil, errors.New("SOUS_HOME and the test project must be separate directories")
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return "", nil, err
	}
	marker := filepath.Join(home, e2eWorkspaceMarker)
	if len(entries) != 0 {
		st, err := os.Lstat(marker)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
			return "", nil, errors.New("SOUS_HOME must be empty or a previously initialized E2E workspace")
		}
	}
	lock, err := os.OpenFile(marker, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", nil, errors.New("E2E workspace is already in use")
	}
	// An unclean exit can leave stale credentials behind. Never advertise
	// them as readiness for the new process.
	for _, name := range []string{"e2e-login.json", "e2e-bridge.json"} {
		if err := os.Remove(filepath.Join(home, name)); err != nil && !os.IsNotExist(err) {
			lock.Close()
			return "", nil, err
		}
	}
	return home, lock, nil
}

func writeE2EFile(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".e2e-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(value)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func e2eBridge(desktop *desktopWorkspace, host, token string) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != e2eBridgePath || r.Method != http.MethodPost || r.Host != host || r.Header.Get("Origin") != "" {
			http.NotFound(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDesktopMessage))
		req, ok := parseDesktopRequest(string(body))
		if err != nil || !ok {
			http.Error(w, "invalid desktop message", http.StatusBadRequest)
			return
		}
		switch req.Action {
		case "pick-folder", "pick-bind", "auto-bind":
		default:
			http.NotFound(w, r)
			return
		}
		if !mu.TryLock() {
			http.Error(w, "desktop bridge is busy", http.StatusConflict)
			return
		}
		defer mu.Unlock()
		reply := desktopReply{ID: req.ID}
		if err := desktop.handle(nil, req, &reply); err != nil {
			reply.Error = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			return
		}
	})
}
