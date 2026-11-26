// package builds the desktop app with the local Hub and WebUI inside:
//
//	macOS:   <out>/sous.app (Contents/MacOS/{sous-desktop,sous[,sous-sandbox]}),
//	         a zip and a DMG. Signed with the local "Sous Dev Signing"
//	         identity when present, or with -developer-id (hardened runtime).
//	Windows: <out>/sous-desktop_<version>_windows_<arch>.zip with both .exe
//
// On darwin/arm64 the helper pieces are included by default, found next to
// the -sous binary (build/core): sous-sandbox, sous-execution-agent-linux-arm64,
// auto-runtime/{msb,libkrunfw.dylib} (Microsandbox v0.7.16; -fetch-runtime
// downloads and verifies them) and guest-image/image.tar. -image-mode download
// ships a download record instead of the image. -helpers=false leaves them out.
//
// Usage (in apps/desktop):
//
//	go run ./tools/package -goos darwin -sous ../../build/core/sous -web-dir ../../build/web -out ../../build/desktop -version v0.3.0
package main

import (
	"archive/zip"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type helperOptions struct {
	sandbox, guest, runtimeDir, image string
	imageMode, imageURL, imageSHA256  string
	imageDigest                       string
	developerID, keychain             string
	dmg                               bool
}

func main() {
	if err := checkPackagingBuild("."); err != nil {
		log.Fatal(err)
	}
	goos := flag.String("goos", runtime.GOOS, "darwin or windows")
	goarch := flag.String("goarch", runtime.GOARCH, "target architecture")
	sous := flag.String("sous", "", "the sous binary for the same target")
	out := flag.String("out", "", "output directory")
	ver := flag.String("version", "dev", "version")
	debugLogin := flag.Bool("debug-login", false, "allow isolated debug login in alpha builds")
	web := flag.String("web-dir", os.Getenv("SOUS_WEB_DIR"), "built WebUI directory to bundle")
	helpers := flag.Bool("helpers", true, "darwin/arm64: include the sandbox runner, Guest agent, runtime and helper image")
	var o helperOptions
	flag.StringVar(&o.sandbox, "sandbox", "", "built sous-sandbox (default: next to -sous)")
	flag.StringVar(&o.guest, "guest-agent", "", "built Linux ARM64 Guest agent (default: next to -sous)")
	flag.StringVar(&o.runtimeDir, "runtime-dir", "", "directory with Microsandbox v0.7.16 msb and libkrunfw.dylib (default: $SOUS_SANDBOX_MSB/$SOUS_SANDBOX_FIRMWARE, else <sous dir>/auto-runtime)")
	fetch := flag.Bool("fetch-runtime", false, "download msb and libkrunfw.dylib from the official Microsandbox v0.7.16 release into -runtime-dir and verify the pinned SHA-256")
	flag.StringVar(&o.image, "image", "", "helper image OCI archive (default: $SOUS_SANDBOX_IMAGE_ARCHIVE, else <sous dir>/guest-image/image.tar)")
	flag.StringVar(&o.imageMode, "image-mode", "bundle", "bundle: put image.tar in the app; download: fetch it on first launch from -image-url")
	flag.StringVar(&o.imageURL, "image-url", "", "HTTPS URL of the helper image archive for -image-mode download")
	flag.StringVar(&o.imageDigest, "image-digest", "", "pinned helper image manifest digest (default: digest in image.json next to the archive)")
	flag.StringVar(&o.imageSHA256, "image-sha256", "", "optional SHA-256 of that archive (the runner always checks the pinned manifest)")
	flag.StringVar(&o.developerID, "developer-id", os.Getenv("SOUS_DEVELOPER_ID"), "Developer ID Application identity: sign with hardened runtime for notarization")
	flag.StringVar(&o.keychain, "developer-id-keychain", os.Getenv("SOUS_DEVELOPER_ID_KEYCHAIN"), "keychain holding the Developer ID identity")
	flag.BoolVar(&o.dmg, "dmg", true, "macOS: also build a DMG with hdiutil")
	bundleRuntime := flag.Bool("bundle-local-runtime", false, "deprecated: the runtime is bundled by default")
	flag.Parse()
	_ = bundleRuntime
	if *sous == "" || *out == "" || *web == "" {
		log.Fatal("need -sous, -out and -web-dir (build web first)")
	}
	if st, err := os.Stat(filepath.Join(*web, "index.html")); err != nil || !st.Mode().IsRegular() {
		log.Fatal("WebUI build missing index.html; build web first")
	}
	if *debugLogin && !strings.Contains(*ver, "-alpha") {
		log.Fatal("debug login opt-in is only supported by alpha release builds")
	}
	withHelpers := *helpers && *goos == "darwin" && *goarch == "arm64"
	if !withHelpers && (o.sandbox != "" || o.guest != "") {
		log.Fatal("the sandbox runner and Guest agent are only for Apple Silicon macOS with -helpers")
	}
	if withHelpers {
		o = resolveHelpers(o, filepath.Dir(*sous), *fetch)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}
	ldflags := fmt.Sprintf("-s -w -X main.version=%s", *ver)
	if *debugLogin {
		ldflags += " -X main.debugLoginBuild=on"
	}
	switch *goos {
	case "darwin":
		mac(*out, *sous, *goarch, *ver, ldflags, *web, withHelpers, o)
	case "windows":
		windows(*out, *sous, *goarch, *ver, ldflags, *web)
	default:
		log.Fatalf("unsupported -goos %q", *goos)
	}
}

func build(goos, goarch, out, ldflags string) {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", out, ".")
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch)
	if goos == "darwin" {
		cmd.Env = append(cmd.Env, "CGO_ENABLED=1", "MACOSX_DEPLOYMENT_TARGET=11.0")
	} else {
		cmd.Env = append(cmd.Env, "CGO_ENABLED=0")
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatal("go build: ", err)
	}
}

func mac(out, sous, goarch, ver, ldflags, web string, helpers bool, o helperOptions) {
	app := filepath.Join(out, "sous.app")
	os.RemoveAll(app)
	macos := filepath.Join(app, "Contents", "MacOS")
	res := filepath.Join(app, "Contents", "Resources")
	must(os.MkdirAll(macos, 0o755))
	must(os.MkdirAll(res, 0o755))
	must(copyDir(web, filepath.Join(res, "web")))
	build("darwin", goarch, filepath.Join(macos, "sous-desktop"), ldflags)
	copyFile(sous, filepath.Join(macos, "sous"), 0o755)
	if helpers {
		bundleHelpers(macos, res, o)
	}
	icns(filepath.Join(res, "icon.icns"))
	plist := strings.NewReplacer("{{VERSION}}", strings.TrimPrefix(ver, "v")).Replace(infoPlist)
	must(os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644))
	if o.developerID != "" {
		signDeveloperID(app, o)
	} else {
		sign(app)
	}
	base := fmt.Sprintf("sous-desktop_%s_darwin_%s", strings.TrimPrefix(ver, "v"), goarch)
	zipName := filepath.Join(out, base+".zip")
	os.Remove(zipName)
	run("ditto", "-c", "-k", "--keepParent", app, zipName)
	fmt.Println(app)
	fmt.Println(zipName)
	if o.dmg {
		dmg := filepath.Join(out, base+".dmg")
		makeDMG(app, dmg, o)
		fmt.Println(dmg)
	}
}

// icns turns assets/icon.png into the bundle icon (macOS tools only).
func icns(dst string) {
	set := filepath.Join(filepath.Dir(dst), "icon.iconset")
	must(os.MkdirAll(set, 0o755))
	defer os.RemoveAll(set)
	for _, n := range []int{16, 32, 64, 128, 256} {
		run("sips", "-z", fmt.Sprint(n), fmt.Sprint(n), "assets/icon.png", "--out", filepath.Join(set, fmt.Sprintf("icon_%dx%d.png", n, n)))
	}
	run("iconutil", "-c", "icns", set, "-o", dst)
}

// sign signs the bundle with the same self-signed identity core uses
// (decision 0026). The sous binary inside is copied already signed by core's
// build, so its identifier and macOS privacy permissions stay the same.
// Without the identity the bundle is ad-hoc signed.
func sign(app string) {
	home, _ := os.UserHomeDir()
	kc := os.Getenv("SOUS_SIGN_KEYCHAIN")
	if kc == "" {
		kc = filepath.Join(home, "Library", "Keychains", "sous-signing.keychain-db")
	}
	hash := ""
	if out, err := exec.Command("security", "find-identity", "-p", "codesigning", kc).Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) > 2 && strings.Contains(line, `"Sous Dev Signing"`) {
				hash = f[1]
				break
			}
		}
	}
	if hash == "" {
		if os.Getenv("SOUS_SIGN") == "require" {
			log.Fatal("Sous Dev Signing identity unavailable; cannot sign a release app")
		}
		log.Print("没有找到 Sous Dev Signing 身份，改用 ad-hoc 签名（每次更新后 macOS 的隐私授权可能要重新给）")
		run("codesign", "--force", "-s", "-", "-i", "cc.wxian.sous.desktop", app)
		return
	}
	// codesign finds an identity only in a keychain on the search list.
	raw, err := exec.Command("security", "list-keychains", "-d", "user").Output()
	must(err)
	var list []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		list = append(list, strings.Trim(strings.TrimSpace(l), `"`))
	}
	added := !contains(list, kc)
	if added {
		run("security", append([]string{"list-keychains", "-d", "user", "-s"}, append(list, kc)...)...)
		defer run("security", append([]string{"list-keychains", "-d", "user", "-s"}, list...)...)
	}
	run("codesign", "--force", "--sign", hash, "--keychain", kc, "--identifier", "cc.wxian.sous.desktop", "--timestamp=none", app)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func windows(out, sous, goarch, ver, ldflags, web string) {
	dir, err := os.MkdirTemp("", "sous-desktop-win")
	must(err)
	defer os.RemoveAll(dir)
	exe := filepath.Join(dir, "sous-desktop.exe")
	build("windows", goarch, exe, ldflags+" -H windowsgui")
	zipName := filepath.Join(out, fmt.Sprintf("sous-desktop_%s_windows_%s.zip", strings.TrimPrefix(ver, "v"), goarch))
	f, err := os.Create(zipName)
	must(err)
	zw := zip.NewWriter(f)
	add := func(name, src string) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		r, err := os.Open(src)
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.Copy(w, r)
		return err
	}
	must(add("sous/sous-desktop.exe", exe))
	must(add("sous/sous.exe", sous))
	must(filepath.WalkDir(web, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected WebUI entry: %s", path)
		}
		rel, err := filepath.Rel(web, path)
		if err != nil {
			return err
		}
		return add("sous/web/"+filepath.ToSlash(rel), path)
	}))
	must(zw.Close())
	must(f.Close())
	fmt.Println(zipName)
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(to, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected WebUI entry: %s", path)
		}
		return copyFileErr(path, to, info.Mode().Perm())
	})
}

func copyFileErr(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in)
	closeErr := out.Close()
	if cpErr != nil {
		return cpErr
	}
	return closeErr
}

func copyFile(src, dst string, mode os.FileMode) {
	must(copyFileErr(src, dst, mode))
	must(os.Chmod(dst, mode))
}

func run(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatalf("%s: %v", name, err)
	}
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

const infoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>sous</string>
	<key>CFBundleDisplayName</key><string>sous</string>
	<key>CFBundleIdentifier</key><string>cc.wxian.sous.desktop</string>
	<key>CFBundleExecutable</key><string>sous-desktop</string>
	<key>CFBundleIconFile</key><string>icon</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleShortVersionString</key><string>{{VERSION}}</string>
	<key>CFBundleVersion</key><string>{{VERSION}}</string>
	<key>LSMinimumSystemVersion</key><string>11.0</string>
	<key>NSHighResolutionCapable</key><true/>
</dict>
</plist>
`
