//go:build cgo

package localrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
)

func TestToolchainDeclaration(t *testing.T) {
	pins, err := parseToolchains(strings.NewReader("# tools\r\nnode 22.12.0\r\ngo 1.27.4\r\n"))
	if err != nil || len(pins) != 2 || pins[0].name != "node" || pins[1].name != "go" {
		t.Fatalf("pins = %v, %v", pins, err)
	}
	pins, err = parseToolchains(strings.NewReader("\n# no tools\n"))
	if err != nil || len(pins) != 0 {
		t.Fatalf("empty declaration = %v, %v", pins, err)
	}
	for _, input := range []string{"go latest", "go 1.27.4\ngo 1.27.4", "go 1.27.4 https://example.org", "ruby 1.0", strings.Repeat(" ", maxToolchainDeclaration+1)} {
		if got, err := parseToolchains(strings.NewReader(input)); err == nil || got != nil {
			t.Fatal("invalid declaration accepted")
		}
	}
}

func TestToolchainImageCache(t *testing.T) {
	archive := []byte("fixture archive")
	p := toolchainPins[1]
	home := t.TempDir()
	downloads, builds := 0, 0
	download := func(_ context.Context, url string) (io.ReadCloser, error) {
		downloads++
		if url != p.url {
			t.Fatalf("unexpected download URL %q", url)
		}
		return io.NopCloser(bytes.NewReader(archive)), nil
	}
	build := func(_ context.Context, pin toolchainPin, r io.Reader, out io.Writer) error {
		builds++
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, archive) {
			return fmt.Errorf("wrong verified archive: %v", err)
		}
		chunk := make([]byte, 1<<20)
		for n := int64(0); n < toolchainImageSize(pin); n += int64(len(chunk)) {
			if _, err := out.Write(chunk); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := cacheToolchainImage(t.Context(), home, p, download, build); err == nil || !strings.Contains(err.Error(), "SHA-256") || downloads != 1 || builds != 0 {
		t.Fatalf("invalid archive: downloads=%d builds=%d err=%v", downloads, builds, err)
	}
	entries, err := os.ReadDir(filepath.Join(home, "toolchains"))
	if err != nil || len(entries) != 1 || entries[0].Name() != ".cache.lock" {
		t.Fatalf("invalid archive left material: %v, %v", entries, err)
	}
	p.sha256 = fmt.Sprintf("%x", sha256.Sum256(archive))
	im, err := cacheToolchainImage(t.Context(), home, p, download, build)
	if err != nil || filepath.Base(im.file) != p.key()+"-"+p.sha256[:12]+".img" {
		t.Fatalf("cache publish: %v, %v", im, err)
	}
	if got, err := cacheToolchainImage(t.Context(), home, p, download, build); err != nil || got != im || downloads != 2 || builds != 1 {
		t.Fatalf("cache hit: %v, %v, downloads=%d builds=%d", got, err, downloads, builds)
	}
	if err := os.Chmod(im.file, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(im.file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{1}, 1234); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(im.file, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, _, err := im.mount(t.Context()); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered image accepted at mount: %v", err)
	}
	if _, err := cacheToolchainImage(t.Context(), home, p, download, build); err == nil || downloads != 2 || builds != 1 {
		t.Fatalf("tampered cache reused or repaired silently: %v", err)
	}
}

type writeToolchainProbe func([]byte) (int, error)

func (f writeToolchainProbe) Write(b []byte) (int, error) { return f(b) }

func TestLiveToolchainPinnedImages(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" || os.Getenv("SOUS_TEST_TOOLCHAIN_DOWNLOAD") != "1" {
		t.Skip("requires the pinned local workstation image and upstream toolchain archives")
	}
	home, err := os.MkdirTemp("/private/tmp", "sous-img-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	w := Workstation{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE")}
	for _, p := range toolchainPins {
		t.Run(p.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			im, err := cacheToolchainImage(ctx, realTemp(t), p, downloadToolchain, func(ctx context.Context, p toolchainPin, r io.Reader, out io.Writer) error {
				f, err := os.Create(filepath.Join(t.TempDir(), "first.img"))
				if err != nil {
					return err
				}
				defer f.Close()
				first := sha256.New()
				if err := w.buildToolchainImage(ctx, p, r, io.MultiWriter(out, first, f)); err != nil {
					return err
				}
				if _, err := r.(io.Seeker).Seek(0, io.SeekStart); err != nil {
					return err
				}
				second := sha256.New()
				var offset int64
				var diffs []string
				cmp := writeToolchainProbe(func(b []byte) (int, error) {
					if len(diffs) < 40 {
						a := make([]byte, len(b))
						if _, err := f.ReadAt(a, offset); err != nil {
							return 0, err
						}
						for i := range b {
							if a[i] != b[i] && len(diffs) < 40 {
								diffs = append(diffs, fmt.Sprintf("%x:%02x/%02x", offset+int64(i), a[i], b[i]))
							}
						}
					}
					offset += int64(len(b))
					return len(b), nil
				})
				if err := w.buildToolchainImage(ctx, p, r, io.MultiWriter(second, cmp)); err != nil {
					return err
				}
				if !bytes.Equal(first.Sum(nil), second.Sum(nil)) {
					return fmt.Errorf("identical pinned archive yielded different image bytes: %x != %x (%v)", first.Sum(nil), second.Sum(nil), diffs)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("deterministic ext4: %s", im.sum)
			dst, mount, err := im.mount(ctx)
			if err != nil {
				t.Fatal(err)
			}
			box, err := msb.CreateSandbox(ctx, wsName+"-pin-"+p.name, msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever),
				msb.WithNetwork(&msb.NetworkConfig{DefaultEgress: msb.PolicyActionDeny}), msb.WithMounts(map[string]msb.MountConfig{dst: mount}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := box.Destroy(closeCtx, msb.WithDestroyForce()); err != nil {
					t.Error(err)
				}
				_ = box.Close()
			}()
			s := Session{Box: box}
			const check = `set -eu
opts=,$(findmnt -n -o OPTIONS --mountpoint "$TOOL_DIR"),
for flag in ro nosuid nodev; do case "$opts" in *,$flag,*) ;; *) exit 1 ;; esac; done
[ "$(ls -A /sous/toolchains)" = "${TOOL_DIR##*/}" ]
if touch "$TOOL_DIR/should-not-write" 2>/dev/null; then exit 1; fi`
			env := map[string]string{"TOOL_DIR": dst, "GOTOOLCHAIN": "local"}
			if code, out, err := s.Run(ctx, "root", "/", env, check, nil); err != nil || code != 0 {
				t.Fatalf("mount isolation: exit=%d err=%v output=%s", code, err, out)
			}
			command := `"$TOOL_DIR/` + p.binary + `" --version`
			if p.name == "go" {
				command = `"$TOOL_DIR/bin/go" version`
			}
			if p.name == "python" {
				command = `"$TOOL_DIR/bin/python3.12" -I -c 'import ssl, sys, sysconfig; print(sys.version, sysconfig.get_platform())'`
			}
			if code, out, err := s.Run(ctx, "helper", "/", env, command, nil); err != nil || code != 0 || !strings.Contains(out, p.version) {
				t.Fatalf("tool execution: exit=%d err=%v output=%s", code, err, out)
			}
		})
	}
}
