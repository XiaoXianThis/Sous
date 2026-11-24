//go:build cgo && arm64 && (darwin || (linux && sous_linux_worker))

package localrun

// The helper image: the Debian-based Linux environment a helper task runs
// in (git, Python, Node, build tools, Codex CLI). Unlike the tiny Alpine
// image of the manual sandbox it is hundreds of megabytes, so it is
// verified by streaming: the manifest digest is pinned at build time
// (helper-pin_arm64.go, written by guest-image/build.sh), the manifest
// names every blob with its digest and size, and only those blobs are
// copied into a fresh archive the runtime loads. Nothing else in the
// supplied archive (names, index, extra entries) reaches the runtime.

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	msb "github.com/superradcompany/microsandbox/sdk/go"
)

const helperImage = "ghcr.io/xiaoxianthis/sous-helper@" + helperDigest

type ociManifest struct {
	MediaType string `json:"mediaType"`
	Config    ociDesc
	Layers    []ociDesc
}

type ociDesc struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

func sha256Hex(s string) (string, bool) {
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", false
	}
	return h, true
}

// HelperImageReady reports whether the runtime already holds the pinned
// helper image, so an archive need not be read again.
func helperCached(ctx context.Context) bool {
	cached, err := msb.Image.Get(ctx, helperImage)
	return err == nil && cached.ManifestDigest() == helperDigest && cached.Architecture() == runtime.GOARCH && cached.OS() == "linux"
}

// importHelperImage verifies archive against the pinned manifest and loads
// a rebuilt archive with only the verified blobs.
func importHelperImage(ctx context.Context, home, archive string) error {
	if helperCached(ctx) {
		return nil
	}
	manifestHex, _ := sha256Hex(helperDigest)
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	// Pass 1: find and verify the manifest.
	var manifestRaw []byte
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if strings.TrimPrefix(h.Name, "./") == "blobs/sha256/"+manifestHex {
			if h.Typeflag != tar.TypeReg || h.Size > 64<<10 {
				return errors.New("助手镜像清单无效")
			}
			manifestRaw, err = io.ReadAll(io.LimitReader(tr, 64<<10))
			if err != nil {
				return err
			}
			break
		}
	}
	if manifestRaw == nil || digest(manifestRaw) != manifestHex {
		return errors.New("助手镜像与本版本固定的清单不符")
	}
	var m ociManifest
	if err := json.Unmarshal(manifestRaw, &m); err != nil || len(m.Layers) == 0 || len(m.Layers) > 64 {
		return errors.New("助手镜像清单无效")
	}
	want := map[string]int64{}
	for _, d := range append([]ociDesc{m.Config}, m.Layers...) {
		h, ok := sha256Hex(d.Digest)
		if !ok || d.Size <= 0 || d.Size > 4<<30 {
			return errors.New("助手镜像清单引用无效")
		}
		want[h] = d.Size
	}
	// Pass 2: copy the referenced blobs into a fresh archive, hashing as we go.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(home, ".sous-helper-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	tw := tar.NewWriter(tmp)
	put := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := put("blobs/sha256/"+manifestHex, manifestRaw); err != nil {
		return err
	}
	tr = tar.NewReader(f)
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(strings.TrimPrefix(h.Name, "./"), "blobs/sha256/")
		size, needed := want[name]
		if !ok || !needed || seen[name] {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size != size {
			return fmt.Errorf("助手镜像层大小不符：%s", name[:12])
		}
		if err := tw.WriteHeader(&tar.Header{Name: "blobs/sha256/" + name, Mode: 0o600, Size: size, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		hash := sha256.New()
		if n, err := io.Copy(io.MultiWriter(tw, hash), io.LimitReader(tr, size)); err != nil || n != size {
			return errors.New("助手镜像层读取中断")
		}
		if hex.EncodeToString(hash.Sum(nil)) != name {
			return fmt.Errorf("助手镜像层校验失败：%s", name[:12])
		}
		seen[name] = true
	}
	if len(seen) != len(want) {
		return errors.New("助手镜像缺少清单引用的层")
	}
	index, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": []any{map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": helperDigest, "size": len(manifestRaw), "platform": map[string]string{"architecture": runtime.GOARCH, "os": "linux"}}}})
	if err := errors.Join(put("index.json", index), put("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)), tw.Close(), tmp.Close()); err != nil {
		return err
	}
	if _, err := msb.Image.Load(ctx, tmp.Name(), helperImage); err != nil {
		return fmt.Errorf("无法导入助手镜像：%w", err)
	}
	if !helperCached(ctx) {
		return errors.New("助手镜像导入后无法确认")
	}
	return nil
}

// VerifyHelperArchive checks a helper image archive without a runtime.
func VerifyHelperArchive(archive string) error {
	manifestHex, _ := sha256Hex(helperDigest)
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("助手镜像缺少固定清单")
		}
		if err != nil {
			return err
		}
		if strings.TrimPrefix(h.Name, "./") == "blobs/sha256/"+manifestHex {
			b, err := io.ReadAll(io.LimitReader(tr, 64<<10))
			if err != nil || digest(b) != manifestHex {
				return errors.New("助手镜像与本版本固定的清单不符")
			}
			return nil
		}
	}
}
