package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// desktopPrefs are shell settings kept in SOUS_HOME/desktop-prefs.json. They
// hold no secrets: the Hub's data, keys and grants stay with the Hub.
type desktopPrefs struct {
	// Port is the loopback port of the last Hub run. Reusing it keeps the
	// WebView's per-origin storage (cookies, preferences) stable.
	Port int `json:"port,omitempty"`
	// RequireTouchID restores the system authentication prompt at startup.
	RequireTouchID bool `json:"require_touch_id,omitempty"`
	// BackgroundHintShown records the one-time "keeps working" notification.
	BackgroundHintShown bool `json:"background_hint_shown,omitempty"`
	// Projects maps project IDs to the folders this shell authorized, so
	// openPath can resolve an ID without accepting a path from the page.
	Projects map[string]string `json:"projects,omitempty"`
}

type prefsStore struct {
	path string
	mu   sync.Mutex
	v    desktopPrefs
}

const prefsFile = "desktop-prefs.json"

func openPrefs(home string) *prefsStore {
	s := &prefsStore{path: filepath.Join(home, prefsFile)}
	if st, err := os.Lstat(s.path); err == nil && st.Mode().IsRegular() && st.Size() <= 256<<10 {
		if raw, err := os.ReadFile(s.path); err == nil {
			var v desktopPrefs
			if json.Unmarshal(raw, &v) == nil {
				if v.Port < 1024 || v.Port > 65535 {
					v.Port = 0
				}
				s.v = v
			}
		}
	}
	return s
}

func (s *prefsStore) get() desktopPrefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.v
	v.Projects = make(map[string]string, len(s.v.Projects))
	for k, p := range s.v.Projects {
		v.Projects[k] = p
	}
	return v
}

// update applies change and writes the file atomically with mode 0600.
func (s *prefsStore) update(change func(*desktopPrefs)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.v
	next.Projects = make(map[string]string, len(s.v.Projects))
	for k, p := range s.v.Projects {
		next.Projects[k] = p
	}
	change(&next)
	if len(next.Projects) == 0 {
		next.Projects = nil
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".desktop-prefs-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(raw, '\n'))
	if err = errors.Join(err, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	s.v = next
	return nil
}
