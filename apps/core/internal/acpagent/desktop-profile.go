package acpagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const modelKeyLimit = 4096

// DesktopProfile edits one fixed file in the app's home. In-app API keys use
// a separate local credential file; YAML contains only its opaque reference.
type DesktopProfile struct{ Home string }

func (p DesktopProfile) path() string { return filepath.Join(p.Home, "supervisor.yaml") }
func (p DesktopProfile) keys() string { return filepath.Join(p.Home, "supervisor-keys") }

// Serializes first-read migration with desktop saves in the local Hub.
var desktopProfileMu sync.Mutex

func (p DesktopProfile) read() ([]byte, error) {
	desktopProfileMu.Lock()
	defer desktopProfileMu.Unlock()
	raw, err := p.readFile()
	if err != nil || raw == nil {
		return raw, err
	}
	m, err := parseModel(bytes.NewReader(raw))
	if err != nil || m.SlotID != "" {
		return raw, nil // Leave invalid files alone so the regular editor can replace them.
	}
	var node yaml.Node
	if err := yaml.Unmarshal(raw, &node); err != nil {
		return nil, err
	}
	fields := node.Content[0]
	for _, entry := range []struct{ key, tag, value string }{
		{"slot_id", "!!str", newDesktopSlotID()}, {"slot_revision", "!!int", "1"},
	} {
		found := false
		for i := 0; i < len(fields.Content); i += 2 {
			if fields.Content[i].Value == entry.key {
				fields.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: entry.tag, Value: entry.value}
				found = true
				break
			}
		}
		if !found {
			fields.Content = append(fields.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: entry.key},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: entry.tag, Value: entry.value})
		}
	}
	next, err := yaml.Marshal(&node)
	if err != nil || len(next) > modelFileLimit {
		return nil, errors.New("桌面模型额度槽无法保存")
	}
	if live, err := p.readFile(); err != nil || !bytes.Equal(live, raw) {
		return nil, errors.New("主管配置已在应用之外更改")
	}
	if err := replaceProfile(p.path(), next); err != nil {
		return nil, err
	}
	return next, nil
}

func (p DesktopProfile) readFile() ([]byte, error) {
	raw, err := profileFile(p.path(), modelFileLimit, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

func newDesktopSlotID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (p DesktopProfile) View() hub.LocalModelView {
	raw, err := p.read()
	if err != nil {
		return hub.LocalModelView{Notice: "无法读取本机主管配置。"}
	}
	if raw == nil {
		return hub.LocalModelView{}
	}
	m, err := parseModel(bytes.NewReader(raw))
	if err != nil || m.Kind == "mock" {
		return hub.LocalModelView{Notice: "当前配置无法在这里显示。你可以填写并保存新的模型配置。"}
	}
	key, err := p.key(m)
	view := modelView(m, key != "")
	if err != nil {
		view.Notice = "无法读取已配置的 API 密钥。请重新输入密钥，或改用不需要密钥的模型。"
	}
	return view
}

func modelView(m Model, keySet bool) hub.LocalModelView {
	return hub.LocalModelView{Configured: true, Mode: modelMode(m), Kind: m.Kind, Model: m.ID, BaseURL: m.BaseURL, Effort: m.Effort, KeySet: keySet, HelperModel: m.Helper, AllowLAN: m.AllowLAN}
}

func modelMode(m Model) string {
	if m.Mode != "" {
		return m.Mode
	}
	if u, err := url.Parse(m.BaseURL); err == nil && loopback(u.Hostname()) {
		return "local"
	}
	return "remote"
}

func keyRefValid(ref string) bool {
	raw, err := hex.DecodeString(ref)
	return err == nil && len(raw) == 16 && hex.EncodeToString(raw) == ref
}

func validateAPIKey(key string) bool {
	return len(key) <= modelKeyLimit && !strings.ContainsAny(key, "\x00\r\n")
}

func (p DesktopProfile) key(m Model) (string, error) {
	if m.KeyRef == "" {
		if _, err := validateModelEnv(m, false); err != nil {
			return "", err
		}
		return os.Getenv(m.KeyEnv), nil
	}
	if !keyRefValid(m.KeyRef) || m.KeyEnv != "" {
		return "", errors.New("主管密钥引用无效")
	}
	if err := privateDir(p.keys()); err != nil {
		return "", err
	}
	raw, err := profileFile(filepath.Join(p.keys(), m.KeyRef), modelKeyLimit+4096, true)
	if err != nil || len(raw) == 0 {
		return "", errors.New("主管密钥不可用")
	}
	key, err := unprotectModelKey(raw)
	if err != nil || key == "" || !validateAPIKey(key) {
		return "", errors.New("主管密钥不可用")
	}
	return key, nil
}

func (p DesktopProfile) Module(d hub.AgentDeps) (hub.AgentModule, error) {
	raw, err := p.read()
	if err != nil {
		return hub.AgentModule{}, err
	}
	m, err := parseModel(bytes.NewReader(raw))
	if err != nil {
		return hub.AgentModule{}, err
	}
	key, err := p.key(m)
	if err != nil {
		return hub.AgentModule{}, err
	}
	factory, err := newFactory(m, key)
	if err != nil {
		return hub.AgentModule{}, err
	}
	return factory(d)
}

// AgentHelperModel loads the bound lead identity, slot and helper provider
// from one snapshot. An environment key is not a managed P3 credential.
func (p DesktopProfile) AgentHelperModel(bound string) (Model, provider.Provider, bool) {
	if bound == "" {
		return Model{}, nil, false
	}
	raw, err := p.read()
	if err != nil || raw == nil {
		return Model{}, nil, false
	}
	m, err := parseModel(bytes.NewReader(raw))
	if err != nil || m.KeyEnv != "" || m.SlotID == "" || m.SlotRevision <= 0 {
		return Model{}, nil, false
	}
	identity, err := fingerprint(m)
	if err != nil || identity != bound {
		return Model{}, nil, false
	}
	key, err := p.key(m)
	if err != nil {
		return Model{}, nil, false
	}
	if m.Helper != "" && m.Helper != m.ID {
		m.ID, m.Helper = m.Helper, ""
	}
	prov, err := newModelProvider(m, key)
	if err != nil {
		return Model{}, nil, false
	}
	return m, prov, true
}

func (p DesktopProfile) Prepare(in hub.LocalModelInput) (hub.PreparedLocalModel, error) {
	var prepared hub.PreparedLocalModel
	m := Model{Mode: in.Mode, Kind: in.Kind, ID: strings.TrimSpace(in.Model), BaseURL: provider.NormalizeBaseURL(in.Kind, in.BaseURL), Effort: in.Effort, Helper: strings.TrimSpace(in.HelperModel)}
	if m.Kind == "mock" {
		return prepared, errors.New("请选择受支持的模型协议")
	}
	if m.Helper == m.ID {
		m.Helper = ""
	}
	// The LAN confirmation is kept only where it changes what is allowed, so
	// it doesn't alter the identity of other configurations.
	if u, err := url.Parse(m.BaseURL); err == nil && u.Scheme == "http" && privateLAN(u.Hostname()) {
		m.AllowLAN = in.AllowInsecureLAN
	}
	if _, err := validateModel(m); err != nil {
		return prepared, err
	}
	previous, err := p.read()
	if err != nil {
		return prepared, errors.New("无法读取本机主管配置，尚未修改文件")
	}
	old, oldErr := parseModel(bytes.NewReader(previous))
	var key, newRef string
	switch {
	case in.APIKey != nil:
		key = strings.TrimSpace(*in.APIKey)
		if !validateAPIKey(*in.APIKey) {
			return prepared, errors.New("API 密钥格式无效")
		}
		if key != "" {
			var ref [16]byte
			_, _ = rand.Read(ref[:])
			newRef = hex.EncodeToString(ref[:])
			m.KeyRef = newRef
		}
	case oldErr == nil && m.Kind == old.Kind && m.BaseURL == provider.NormalizeBaseURL(old.Kind, old.BaseURL):
		// Changing endpoints or protocols never sends a previously stored
		// credential to the new destination, including during the probe.
		key, err = p.key(old)
		if err != nil {
			return prepared, errors.New("请重新输入 API 密钥，或明确清除现有密钥")
		}
		m.KeyEnv, m.KeyRef = old.KeyEnv, old.KeyRef
	}
	if oldErr != nil {
		m.SlotID, m.SlotRevision = newDesktopSlotID(), 1
	} else {
		m.SlotID, m.SlotRevision = old.SlotID, old.SlotRevision
		oldKey, keyErr := p.key(old)
		if m.Kind != old.Kind || m.BaseURL != provider.NormalizeBaseURL(old.Kind, old.BaseURL) || m.ID != old.ID || m.Helper != old.Helper || keyErr != nil || key != oldKey {
			if m.SlotRevision == math.MaxInt64 {
				return prepared, errors.New("桌面模型额度槽版本超出限制")
			}
			m.SlotRevision++
		}
	}
	factory, err := newFactory(m, key)
	if err != nil {
		return prepared, errors.New("无法准备 Sous ACP 主管")
	}
	payload, err := yaml.Marshal(m)
	if err != nil {
		return prepared, errors.New("无法生成主管配置")
	}
	var agentSlot store.PoolBinding
	if m.KeyEnv == "" {
		agentSlot = (hub.DesktopAgentModel{SlotID: m.SlotID, SlotRevision: m.SlotRevision}).PoolBinding()
	}
	probed := m
	return hub.PreparedLocalModel{
		View: modelView(m, key != ""), Factory: factory, AgentSlot: agentSlot,
		Probe: func(ctx context.Context) error {
			prov, err := newModelProvider(probed, key)
			if err != nil {
				return &ProbeError{Code: "unknown", Message: err.Error()}
			}
			if err := ProbeModel(ctx, prov, probed); err != nil {
				return err
			}
			if probed.Helper != "" {
				helper := probed
				helper.ID, helper.Helper = probed.Helper, ""
				return ProbeModel(ctx, prov, helper)
			}
			return nil
		},
		Save: func() (func(bool), error) {
			return p.save(previous, payload, old.KeyRef, m.KeyRef, newRef, key)
		},
	}, nil
}

func (p DesktopProfile) save(previous, payload []byte, oldRef, retainedRef, newRef, key string) (func(bool), error) {
	desktopProfileMu.Lock()
	defer desktopProfileMu.Unlock()
	current, err := p.readFile()
	if err != nil || (current == nil) != (previous == nil) || !bytes.Equal(current, previous) {
		return nil, errors.New("主管配置已在应用之外更改")
	}
	if newRef != "" {
		raw, err := protectModelKey(key)
		if err != nil {
			return nil, err
		}
		defer clear(raw)
		if err := os.Mkdir(p.keys(), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if err := privateDir(p.keys()); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(filepath.Join(p.keys(), newRef), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		_, writeErr := f.Write(raw)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			p.removeKey(newRef)
			return nil, err
		}
	}
	if err := replaceProfile(p.path(), payload); err != nil {
		p.removeKey(newRef)
		return nil, err
	}
	return func(success bool) {
		desktopProfileMu.Lock()
		defer desktopProfileMu.Unlock()
		if success {
			if oldRef != retainedRef {
				p.removeKey(oldRef)
			}
			return
		}
		if current, err := p.readFile(); err == nil && bytes.Equal(current, payload) {
			if previous == nil {
				err = os.Remove(p.path())
			} else {
				err = replaceProfile(p.path(), previous)
			}
			if err == nil {
				p.removeKey(newRef)
				return
			}
		}
		slog.Warn("supervisor profile rollback could not be completed; binding remains pinned")
	}, nil
}

func (p DesktopProfile) removeKey(ref string) {
	if keyRefValid(ref) && privateDir(p.keys()) == nil {
		_ = os.Remove(filepath.Join(p.keys(), ref))
	}
}

func privateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return errors.New("主管密钥目录不具备私有权限")
	}
	return nil
}

func profileFile(path string, limit int64, private bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (private && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, errors.New("主管配置文件类型或权限无效")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, errors.New("读取时主管配置文件已更改")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("无法读取主管配置或文件超出限制")
	}
	return raw, nil
}

func replaceProfile(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".supervisor-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
