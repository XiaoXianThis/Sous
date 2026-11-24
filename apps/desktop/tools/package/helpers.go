package main

import (
	"archive/tar"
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
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The official Microsandbox v0.7.16 release artifacts. These must equal the
// pins in apps/core/internal/localrun/runtime_darwin_arm64.go, which the
// runner (sous-sandbox verify-auto-assets) checks again during packaging.
const (
	microsandboxRelease = "https://github.com/superradcompany/microsandbox/releases/download/v0.7.16/"
	msbAsset            = "msb-darwin-aarch64"
	firmwareAsset       = "libkrunfw-darwin-aarch64.dylib"
	msbSHA256           = "5f21b45d23e5af599c56c97f0593ce7e8251deb86970e7b9d3bb21e42917fda6"
	firmwareSHA256      = "3421360f67cdc993b45f3bf9aec4c2d793407c38c710bd40ea279b6d51cc7b8f"
)

func exists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func fileSHA256(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// resolveHelpers fills defaults from the directory of the -sous binary and
// fails with a hint when a piece is missing.
func resolveHelpers(o helperOptions, coreDir string, fetch bool) helperOptions {
	pick := func(flagValue, env, fallback string) string {
		if flagValue != "" {
			return flagValue
		}
		if env != "" && os.Getenv(env) != "" {
			return os.Getenv(env)
		}
		return fallback
	}
	o.sandbox = pick(o.sandbox, "", filepath.Join(coreDir, "sous-sandbox"))
	o.guest = pick(o.guest, "", filepath.Join(coreDir, "sous-execution-agent-linux-arm64"))
	if o.runtimeDir == "" && os.Getenv("SOUS_SANDBOX_MSB") != "" && !fetch {
		// Legacy fixture variables point at individual files; stage them.
		dir, err := os.MkdirTemp("", "sous-runtime-")
		must(err)
		copyFile(os.Getenv("SOUS_SANDBOX_MSB"), filepath.Join(dir, "msb"), 0o755)
		copyFile(os.Getenv("SOUS_SANDBOX_FIRMWARE"), filepath.Join(dir, "libkrunfw.dylib"), 0o644)
		o.runtimeDir = dir
	}
	o.runtimeDir = pick(o.runtimeDir, "", filepath.Join(coreDir, "auto-runtime"))
	if o.imageMode == "bundle" && o.imageDigest == "" {
		img := pick(o.image, "SOUS_SANDBOX_IMAGE_ARCHIVE", filepath.Join(coreDir, "guest-image", "image.tar"))
		// guest-image/build.sh writes the pin next to the archive.
		var meta struct {
			Digest string `json:"digest"`
		}
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(img), "image.json")); err == nil && json.Unmarshal(raw, &meta) == nil {
			o.imageDigest = meta.Digest
		}
		if o.imageDigest == "" {
			log.Fatal("helper image digest unknown: pass -image-digest or keep image.json next to image.tar")
		}
	}
	if fetch {
		fetchRuntime(o.runtimeDir)
	}
	switch o.imageMode {
	case "bundle":
		o.image = pick(o.image, "SOUS_SANDBOX_IMAGE_ARCHIVE", filepath.Join(coreDir, "guest-image", "image.tar"))
	case "download":
		u, err := url.Parse(o.imageURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			log.Fatal("-image-mode download needs an https -image-url")
		}
		if o.imageSHA256 != "" {
			if b, err := hex.DecodeString(o.imageSHA256); err != nil || len(b) != 32 {
				log.Fatal("-image-sha256 must be 64 hex digits")
			}
		}
	default:
		log.Fatalf("unknown -image-mode %q (bundle or download)", o.imageMode)
	}
	for _, p := range []string{o.sandbox, o.guest, filepath.Join(o.runtimeDir, "msb"), filepath.Join(o.runtimeDir, "libkrunfw.dylib")} {
		if !exists(p) {
			log.Fatalf("missing helper piece %s\n  build it: wok run core build-sandbox / build-guest-agent; runtime: add -fetch-runtime; or pass -helpers=false", p)
		}
	}
	if o.imageMode == "bundle" && !exists(o.image) {
		log.Fatalf("missing helper image %s\n  build it: sh apps/core/guest-image/build.sh build/core/guest-image; or use -image-mode download -image-url ...; or -helpers=false", o.image)
	}
	if fileSHA256(filepath.Join(o.runtimeDir, "msb")) != msbSHA256 || fileSHA256(filepath.Join(o.runtimeDir, "libkrunfw.dylib")) != firmwareSHA256 {
		log.Fatalf("%s does not hold the pinned Microsandbox v0.7.16 msb and libkrunfw.dylib (try -fetch-runtime)", o.runtimeDir)
	}
	return o
}

// fetchRuntime downloads the pinned runtime files unless they are present.
func fetchRuntime(dir string) {
	must(os.MkdirAll(dir, 0o755))
	client := &http.Client{Timeout: 10 * time.Minute}
	for _, f := range []struct {
		asset, name, sum string
		mode             os.FileMode
	}{{msbAsset, "msb", msbSHA256, 0o755}, {firmwareAsset, "libkrunfw.dylib", firmwareSHA256, 0o644}} {
		dst := filepath.Join(dir, f.name)
		if fileSHA256(dst) == f.sum {
			continue
		}
		resp, err := client.Get(microsandboxRelease + f.asset)
		must(err)
		if resp.StatusCode != http.StatusOK {
			log.Fatalf("%s: HTTP %d", f.asset, resp.StatusCode)
		}
		tmp := dst + ".download"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, f.mode)
		must(err)
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		must(err)
		must(out.Close())
		if got := hex.EncodeToString(h.Sum(nil)); got != f.sum {
			os.Remove(tmp)
			log.Fatalf("%s: SHA-256 %s, want pinned %s", f.asset, got, f.sum)
		}
		must(os.Rename(tmp, dst))
		fmt.Println("fetched and verified", f.asset)
	}
}

func bundleHelpers(macos, res string, o helperOptions) {
	copyFile(o.sandbox, filepath.Join(macos, "sous-sandbox"), 0o755)
	copyFile(o.guest, filepath.Join(res, "sous-execution-agent-linux-arm64"), 0o644)
	dirName := "auto-runtime"
	if o.imageMode == "download" {
		// The runner only uses auto-runtime when all three files exist; the
		// shell assembles SOUS_HOME/auto-runtime from these on first launch.
		dirName = "auto-runtime-base"
	}
	dest := filepath.Join(res, dirName)
	must(os.MkdirAll(dest, 0o755))
	copyFile(filepath.Join(o.runtimeDir, "msb"), filepath.Join(dest, "msb"), 0o755)
	copyFile(filepath.Join(o.runtimeDir, "libkrunfw.dylib"), filepath.Join(dest, "libkrunfw.dylib"), 0o644)
	abs, err := filepath.Abs(dest)
	must(err)
	_ = abs
	if fileSHA256(filepath.Join(dest, "msb")) != msbSHA256 || fileSHA256(filepath.Join(dest, "libkrunfw.dylib")) != firmwareSHA256 {
		log.Fatal("bundled runtime does not match the pinned Microsandbox v0.7.16 files")
	}
	if o.imageMode == "bundle" {
		copyFile(o.image, filepath.Join(dest, "image.tar"), 0o644)
		must(verifyHelperImage(filepath.Join(dest, "image.tar"), o.imageDigest))
	} else {
		raw, err := json.MarshalIndent(map[string]any{"url": o.imageURL, "sha256": strings.ToLower(o.imageSHA256)}, "", "  ")
		must(err)
		must(os.WriteFile(filepath.Join(res, "auto-runtime-download.json"), append(raw, '\n'), 0o644))
	}
	must(os.WriteFile(filepath.Join(res, "THIRD-PARTY-NOTICES.txt"), []byte(thirdPartyNotices), 0o644))
}

const thirdPartyNotices = `Third-party components bundled with Sous
=========================================

libkrunfw.dylib (Contents/Resources/auto-runtime*/libkrunfw.dylib)
  libkrunfw packages a Linux kernel as a dynamic library. The kernel is
  licensed under the GNU General Public License, version 2 (GPL-2.0-only);
  the libkrunfw build code is licensed under LGPL-2.1 / GPL-2.0.
  This binary is the unmodified file "libkrunfw-darwin-aarch64.dylib" from
  the Microsandbox v0.7.16 release:
    https://github.com/superradcompany/microsandbox/releases/tag/v0.7.16
  Corresponding source code:
    https://github.com/containers/libkrunfw
    https://github.com/superradcompany/microsandbox/tree/v0.7.16
  You may obtain the complete corresponding source code for this binary,
  including the kernel configuration and patches, from those locations.
  The GPL-2.0 text: https://www.gnu.org/licenses/old-licenses/gpl-2.0.txt
  This program is distributed in the hope that it will be useful, but
  WITHOUT ANY WARRANTY; without even the implied warranty of
  MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.

msb (Contents/Resources/auto-runtime*/msb)
  The Microsandbox v0.7.16 runtime, "msb-darwin-aarch64", Apache License 2.0.
    https://github.com/superradcompany/microsandbox
`

const msbEntitlements = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>com.apple.security.hypervisor</key><true/>
	<key>com.apple.security.cs.disable-library-validation</key><true/>
</dict>
</plist>
`

// The Microsandbox SDK in sous-sandbox extracts and loads its own FFI dylib.
const sandboxEntitlements = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>com.apple.security.cs.disable-library-validation</key><true/>
</dict>
</plist>
`

// signDeveloperID signs inside-out with the hardened runtime and a secure
// timestamp, as notarization requires. Re-signing msb and libkrunfw.dylib
// changes their bytes, so they no longer match the runner's upstream
// SHA-256 pins; verification above happens before signing.
func signDeveloperID(app string, o helperOptions) {
	tmp, err := os.MkdirTemp("", "sous-entitlements-")
	must(err)
	defer os.RemoveAll(tmp)
	msbEnt, sbEnt := filepath.Join(tmp, "msb.plist"), filepath.Join(tmp, "sandbox.plist")
	must(os.WriteFile(msbEnt, []byte(msbEntitlements), 0o644))
	must(os.WriteFile(sbEnt, []byte(sandboxEntitlements), 0o644))
	cs := func(path, identifier, entitlements string) {
		args := []string{"--force", "--sign", o.developerID, "--options", "runtime", "--timestamp", "--identifier", identifier}
		if o.keychain != "" {
			args = append(args, "--keychain", o.keychain)
		}
		if entitlements != "" {
			args = append(args, "--entitlements", entitlements)
		}
		run("codesign", append(args, path)...)
	}
	res := filepath.Join(app, "Contents", "Resources")
	macos := filepath.Join(app, "Contents", "MacOS")
	for _, d := range []string{"auto-runtime", "auto-runtime-base"} {
		if exists(filepath.Join(res, d, "libkrunfw.dylib")) {
			cs(filepath.Join(res, d, "libkrunfw.dylib"), "cc.wxian.sous.libkrunfw", "")
		}
		if exists(filepath.Join(res, d, "msb")) {
			cs(filepath.Join(res, d, "msb"), "cc.wxian.sous.msb", msbEnt)
		}
	}
	if exists(filepath.Join(macos, "sous-sandbox")) {
		cs(filepath.Join(macos, "sous-sandbox"), "cc.wxian.sous-sandbox", sbEnt)
	}
	cs(filepath.Join(macos, "sous"), "cc.wxian.sous", "")
	cs(app, "cc.wxian.sous.desktop", "")
	run("codesign", "--verify", "--deep", "--strict", app)
}

// makeDMG builds a compressed disk image with the app and an Applications link.
func makeDMG(app, dmg string, o helperOptions) {
	stage, err := os.MkdirTemp("", "sous-dmg-")
	must(err)
	defer os.RemoveAll(stage)
	run("ditto", app, filepath.Join(stage, "sous.app"))
	must(os.Symlink("/Applications", filepath.Join(stage, "Applications")))
	os.Remove(dmg)
	cmd := exec.Command("hdiutil", "create", "-volname", "Sous", "-srcfolder", stage, "-ov", "-format", "UDZO", "-fs", "HFS+", dmg)
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	must(cmd.Run())
	if o.developerID != "" {
		args := []string{"--force", "--sign", o.developerID, "--timestamp"}
		if o.keychain != "" {
			args = append(args, "--keychain", o.keychain)
		}
		run("codesign", append(args, dmg)...)
	}
}

type ociDesc struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// verifyHelperImage checks that archive holds the manifest with digest and
// every blob it references, each matching its digest and size. The runner
// checks the same pin again when it imports the image.
func verifyHelperImage(archive, digest string) error {
	want, ok := strings.CutPrefix(digest, "sha256:")
	if b, err := hex.DecodeString(want); !ok || err != nil || len(b) != 32 {
		return fmt.Errorf("invalid helper image digest %q", digest)
	}
	walk := func(visit func(name string, r io.Reader, size int64) error) error {
		f, err := os.Open(archive)
		if err != nil {
			return err
		}
		defer f.Close()
		tr := tar.NewReader(f)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if h.Typeflag == tar.TypeReg {
				if err := visit(strings.TrimPrefix(h.Name, "./"), tr, h.Size); err != nil {
					return err
				}
			}
		}
	}
	var manifest []byte
	if err := walk(func(name string, r io.Reader, size int64) error {
		if name == "blobs/sha256/"+want && size <= 64<<10 {
			manifest, _ = io.ReadAll(r)
		}
		return nil
	}); err != nil {
		return err
	}
	if sum := sha256.Sum256(manifest); manifest == nil || hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("helper image %s does not contain the pinned manifest %s", archive, digest)
	}
	var m struct {
		Config ociDesc
		Layers []ociDesc
	}
	if err := json.Unmarshal(manifest, &m); err != nil || len(m.Layers) == 0 {
		return errors.New("helper image manifest is invalid")
	}
	need := map[string]int64{}
	for _, d := range append([]ociDesc{m.Config}, m.Layers...) {
		need["blobs/sha256/"+strings.TrimPrefix(d.Digest, "sha256:")] = d.Size
	}
	if err := walk(func(name string, r io.Reader, size int64) error {
		n, ok := need[name]
		if !ok {
			return nil
		}
		h := sha256.New()
		got, err := io.Copy(h, r)
		if err != nil || got != n || "blobs/sha256/"+hex.EncodeToString(h.Sum(nil)) != name {
			return fmt.Errorf("helper image blob %s does not match its digest", name)
		}
		delete(need, name)
		return nil
	}); err != nil {
		return err
	}
	if len(need) != 0 {
		return fmt.Errorf("helper image is missing %d blobs", len(need))
	}
	return nil
}
