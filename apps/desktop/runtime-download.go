package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Builds packaged with `-image-mode download` carry the pinned runtime in
// Resources/auto-runtime-base and this record instead of the ~400 MB helper
// image. On first launch the shell assembles SOUS_HOME/auto-runtime (where
// the runner also looks) and the runner verifies everything again before use.
const imageSourceFile = "auto-runtime-download.json"

type imageSource struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

const maxImageSize = 4 << 30

func (s imageSource) validate() error {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("helper image URL must be https")
	}
	if s.SHA256 != "" {
		if b, err := hex.DecodeString(s.SHA256); err != nil || len(b) != 32 {
			return errors.New("invalid helper image sha256")
		}
	}
	if s.Size < 0 || s.Size > maxImageSize {
		return errors.New("invalid helper image size")
	}
	return nil
}

func bundleResources() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "..", "Resources")
}

func regular(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular()
}

// prepareDownloadedRuntime runs once per launch in the background.
func prepareDownloadedRuntime(ctx context.Context, home string) {
	res := bundleResources()
	if res == "" || !supportsAutoWork() || regular(filepath.Join(res, "auto-runtime", "image.tar")) {
		return
	}
	raw, err := os.ReadFile(filepath.Join(res, imageSourceFile))
	if err != nil {
		return
	}
	var src imageSource
	if err := json.Unmarshal(raw, &src); err != nil || src.validate() != nil {
		log.Printf("runtime: invalid %s", imageSourceFile)
		return
	}
	dest := filepath.Join(home, "auto-runtime")
	if regular(filepath.Join(dest, "msb")) && regular(filepath.Join(dest, "libkrunfw.dylib")) && regular(filepath.Join(dest, "image.tar")) {
		return
	}
	if err := assembleRuntime(ctx, res, dest, src, http.DefaultClient); err != nil {
		log.Printf("runtime: helper image not prepared: %v", err)
		return
	}
	log.Printf("runtime: helper image prepared in %s", dest)
}

func assembleRuntime(ctx context.Context, res, dest string, src imageSource, client *http.Client) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dest, ".prepare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, f := range []struct {
		name string
		mode os.FileMode
	}{{"msb", 0o755}, {"libkrunfw.dylib", 0o644}} {
		if err := copyRegular(filepath.Join(res, "auto-runtime-base", f.name), filepath.Join(tmp, f.name), f.mode); err != nil {
			return err
		}
	}
	if err := downloadImage(ctx, client, src, filepath.Join(tmp, "image.tar")); err != nil {
		return err
	}
	// msb and libkrunfw come from the signed bundle. The image is checked
	// against the recorded SHA-256 when present, and the runner verifies the
	// pinned manifest and every blob when it imports the image.
	// The image goes last: the runner only uses the directory once all
	// three files exist.
	for _, name := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
		if err := os.Rename(filepath.Join(tmp, name), filepath.Join(dest, name)); err != nil {
			return err
		}
	}
	return nil
}

func downloadImage(ctx context.Context, client *http.Client, src imageSource, to string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return err
	}
	c := *client
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) > 5 {
			return errors.New("refusing non-HTTPS redirect")
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxImageSize+1))
	err = errors.Join(err, f.Close())
	switch {
	case err != nil:
		return err
	case n > maxImageSize || (src.Size > 0 && n != src.Size):
		return errors.New("unexpected helper image size")
	case src.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != strings.ToLower(src.SHA256):
		return errors.New("helper image sha256 mismatch")
	}
	return nil
}

func copyRegular(from, to string, mode os.FileMode) error {
	st, err := os.Lstat(from)
	if err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("missing bundled %s", filepath.Base(from))
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
