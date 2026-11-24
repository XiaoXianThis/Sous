package main

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Patterns that look like credentials. Diagnostics never need their values.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)((?:api[_-]?key|access[_-]?key|secret|token|password|passwd|authorization|cookie|grant|csrf)[A-Za-z0-9_-]*["']?\s*[:=]\s*["']?)[^\s"',;&]+`),
	regexp.MustCompile(`\b(sk|pk|rk)-[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,})`),
	regexp.MustCompile(`#token=[^\s"']+`),
	regexp.MustCompile(`(?i)(https?://)[^/\s:@]+:[^/\s@]+@`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}`),
}

// redactLine removes credentials and replaces the user's home directory so
// diagnostics do not reveal account names or keys.
func redactLine(s, home string) string {
	for i, re := range secretPatterns {
		switch i {
		case 0:
			s = re.ReplaceAllString(s, "$1 [redacted]")
		case 1:
			s = re.ReplaceAllString(s, "${1}[redacted]")
		case 5:
			s = re.ReplaceAllString(s, "${1}[redacted]@")
		default:
			s = re.ReplaceAllString(s, "[redacted]")
		}
	}
	if home != "" && len(home) > 1 {
		s = strings.ReplaceAll(s, home, "~")
	}
	return s
}

type diagInput struct {
	Logs     string // log directory
	Home     string // the user's home directory, replaced by ~
	SousHome string
	Versions map[string]string
	Summary  map[string]any
	Now      time.Time
}

// writeDiagnostics writes a zip of the shell and Hub logs (redacted), versions
// and a configuration summary. It never reads SOUS_HOME file contents or
// project folders: only the names and sizes of SOUS_HOME's top level.
func writeDiagnostics(w io.Writer, in diagInput) error {
	zw := zip.NewWriter(w)
	add := func(name string) (io.Writer, error) {
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: in.Now})
	}
	entries, _ := os.ReadDir(in.Logs)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.Contains(e.Name(), ".log") {
			continue
		}
		f, err := os.Open(filepath.Join(in.Logs, e.Name()))
		if err != nil {
			continue
		}
		out, err := add("logs/" + e.Name())
		if err != nil {
			f.Close()
			return err
		}
		sc := bufio.NewScanner(io.LimitReader(f, 64<<20))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if _, err := io.WriteString(out, redactLine(sc.Text(), in.Home)+"\n"); err != nil {
				f.Close()
				return err
			}
		}
		f.Close()
	}
	var v strings.Builder
	keys := make([]string, 0, len(in.Versions))
	for k := range in.Versions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&v, "%s: %s\n", k, redactLine(in.Versions[k], in.Home))
	}
	out, err := add("versions.txt")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(out, v.String()); err != nil {
		return err
	}
	summary := map[string]any{}
	for k, x := range in.Summary {
		summary[k] = x
	}
	var listing []map[string]any
	if entries, err := os.ReadDir(in.SousHome); err == nil {
		for _, e := range entries {
			item := map[string]any{"name": e.Name(), "dir": e.IsDir()}
			if info, err := e.Info(); err == nil && !e.IsDir() {
				item["size"] = info.Size()
			}
			listing = append(listing, item)
		}
	}
	summary["sous_home_entries"] = listing
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	out, err = add("config-summary.json")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(out, redactLine(string(raw), in.Home)+"\n"); err != nil {
		return err
	}
	return zw.Close()
}

func commandLine(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "unavailable"
	}
	s := strings.TrimSpace(string(out))
	if len(s) > 400 {
		s = s[:400]
	}
	return s
}

func fileState(p string) any {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return map[string]any{"size": st.Size(), "modified": st.ModTime().UTC().Format(time.RFC3339)}
}

// collectDiagnostics gathers what writeDiagnostics needs for this process.
func (d *desktopWorkspace) collectDiagnostics() diagInput {
	home, _ := os.UserHomeDir()
	versions := map[string]string{
		"desktop": version,
		"go":      runtime.Version(),
		"os":      runtime.GOOS + "/" + runtime.GOARCH,
	}
	if bin, err := sousBinary(); err == nil {
		versions["sous"] = commandLine(bin, "version")
	}
	if runtime.GOOS == "darwin" {
		versions["macos"] = commandLine("/usr/bin/sw_vers", "-productVersion")
	}
	p := d.prefs.get()
	summary := map[string]any{
		"port":                p.Port,
		"hub_running":         d.hub.Origin() != "",
		"require_touch_id":    p.RequireTouchID,
		"native_auth":         d.hub.NativeAuth,
		"debug_workspace":     d.debug,
		"authorized_projects": len(p.Projects),
		"sandbox_runner":      sandboxBinary() != "",
		"auto_work":           supportsAutoWork(),
		"proxy_env": map[string]bool{
			"https_proxy": os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "",
			"http_proxy":  os.Getenv("HTTP_PROXY") != "" || os.Getenv("http_proxy") != "",
			"no_proxy":    os.Getenv("NO_PROXY") != "" || os.Getenv("no_proxy") != "",
		},
	}
	if exe, err := os.Executable(); err == nil {
		res := filepath.Join(filepath.Dir(exe), "..", "Resources")
		summary["bundle"] = map[string]any{
			"guest_agent":    fileState(filepath.Join(res, "sous-execution-agent-linux-arm64")),
			"runtime_msb":    fileState(filepath.Join(res, "auto-runtime", "msb")),
			"runtime_fw":     fileState(filepath.Join(res, "auto-runtime", "libkrunfw.dylib")),
			"runtime_image":  fileState(filepath.Join(res, "auto-runtime", "image.tar")),
			"image_download": fileState(filepath.Join(res, imageSourceFile)),
			"user_runtime":   fileState(filepath.Join(d.hub.Home, "auto-runtime", "image.tar")),
		}
	}
	return diagInput{Logs: logDir(), Home: home, SousHome: d.hub.Home, Versions: versions, Summary: summary, Now: time.Now()}
}
