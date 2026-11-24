package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

const (
	logMaxSize  = 5 << 20 // bytes per file
	logMaxFiles = 5       // the current file plus four rotated ones
)

// logDir is ~/Library/Logs/Sous on macOS and %LOCALAPPDATA%\Sous\logs on
// Windows. SOUS_LOG_DIR overrides it (tests, isolated runs).
func logDir() string {
	if d := os.Getenv("SOUS_LOG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Logs", "Sous")
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "Sous", "logs")
		}
		return filepath.Join(home, "AppData", "Local", "Sous", "logs")
	default:
		if d := os.Getenv("XDG_STATE_HOME"); d != "" {
			return filepath.Join(d, "sous", "logs")
		}
		return filepath.Join(home, ".local", "state", "sous", "logs")
	}
}

// rotatingLog appends to <dir>/<name>.log and, before a write would pass
// max bytes, shifts name.log → name.log.1 → … keeping files in total.
type rotatingLog struct {
	path  string
	max   int64
	files int
	mu    sync.Mutex
	f     *os.File
	size  int64
}

func openLog(dir, name string) (*rotatingLog, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	l := &rotatingLog{path: filepath.Join(dir, name+".log"), max: logMaxSize, files: logMaxFiles}
	return l, l.open()
}

func (l *rotatingLog) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.f, l.size = f, st.Size()
	return nil
}

func (l *rotatingLog) rotate() error {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, l.files-1))
	for i := l.files - 2; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1))
	}
	if l.files > 1 {
		_ = os.Rename(l.path, l.path+".1")
	} else {
		_ = os.Remove(l.path)
	}
	return l.open()
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil || (l.size > 0 && l.size+int64(len(p)) > l.max) {
		if err := l.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
