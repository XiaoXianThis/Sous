//go:build cgo

package localrun

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

const toolchainImageRecipe = "ext4-e2fsprogs-1.47.0-v1"

type toolchainImage struct {
	pin  toolchainPin
	file string
	sum  string
}

type toolchainImageBuilder func(context.Context, toolchainPin, io.Reader, io.Writer) error

func toolchainImageSize(p toolchainPin) int64 {
	if p.name == "go" {
		return 384 << 20
	}
	return 192 << 20
}

// cacheToolchainImage never extracts onto the host. The checksum is the last
// published file; incomplete state is rejected rather than trusted or reused.
func cacheToolchainImage(ctx context.Context, home string, p toolchainPin, download toolchainDownload, build toolchainImageBuilder) (toolchainImage, error) {
	var result toolchainImage
	if !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return result, errors.New("工具链缓存需要绝对的 Sous 状态目录")
	}
	cache := filepath.Join(home, "toolchains")
	if err := privateDir(cache); err != nil {
		return result, err
	}
	lock, err := lockFile(cache, ".cache.lock")
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		return result, err
	}
	result = toolchainImage{pin: p, file: filepath.Join(cache, p.key()+"-"+p.sha256[:12]+".img")}
	if _, err := os.Lstat(result.file + ".sha256"); err == nil {
		result.sum, err = readToolchainImageSum(result.file+".sha256", p.sha256)
		if err != nil {
			return toolchainImage{}, err
		}
		if err := result.verify(ctx); err != nil {
			return toolchainImage{}, err
		}
		return result, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return toolchainImage{}, err
	}
	if _, err := os.Lstat(result.file); !errors.Is(err, os.ErrNotExist) {
		return toolchainImage{}, errors.New("工具链镜像缺少校验记录")
	}
	stage, err := os.MkdirTemp(cache, ".image-")
	if err != nil {
		return toolchainImage{}, err
	}
	defer os.RemoveAll(stage)
	archive, err := os.OpenFile(filepath.Join(stage, "archive.tar.gz"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return toolchainImage{}, err
	}
	defer archive.Close()
	body, err := download(ctx, p.url)
	if err != nil {
		return toolchainImage{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(archive, h), io.LimitReader(body, maxToolchainDownload+1))
	if err = errors.Join(err, body.Close()); err != nil {
		return toolchainImage{}, err
	}
	if n > maxToolchainDownload || hex.EncodeToString(h.Sum(nil)) != p.sha256 {
		return toolchainImage{}, errors.New("工具链压缩包 SHA-256 校验失败或过大，已丢弃")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return toolchainImage{}, err
	}
	stagedImage := filepath.Join(stage, "toolchain.img")
	f, err := os.OpenFile(stagedImage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return toolchainImage{}, err
	}
	h.Reset()
	out := &toolchainImageWriter{w: io.MultiWriter(f, h), remaining: toolchainImageSize(p)}
	err = build(ctx, p, archive, out)
	if err == nil && out.remaining != 0 {
		err = errors.New("工具链镜像大小不匹配")
	}
	if err == nil {
		err = errors.Join(f.Chmod(0o400), f.Sync())
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return toolchainImage{}, err
	}
	result.sum = hex.EncodeToString(h.Sum(nil))
	stagedSum := filepath.Join(stage, "toolchain.sha256")
	if err := writeToolchainImageSum(stagedSum, p.sha256, result.sum); err != nil {
		return toolchainImage{}, err
	}
	if err := unix.RenameatxNp(unix.AT_FDCWD, stagedImage, unix.AT_FDCWD, result.file, unix.RENAME_EXCL); err != nil {
		return toolchainImage{}, err
	}
	if err := unix.RenameatxNp(unix.AT_FDCWD, stagedSum, unix.AT_FDCWD, result.file+".sha256", unix.RENAME_EXCL); err != nil {
		return toolchainImage{}, err
	}
	return result, syncAgentFenceDir(result.file)
}

type toolchainImageWriter struct {
	w         io.Writer
	remaining int64
}

func (w *toolchainImageWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("工具链镜像过大")
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func writeToolchainImageSum(file, archiveSum, sum string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, toolchainImageRecipe, helperDigest, archiveSum, sum)
	return errors.Join(err, f.Sync(), f.Close())
}

func openToolchainImageFile(file string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), file)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o400 {
		_ = f.Close()
		return nil, nil, errors.New("工具链镜像或校验记录权限无效")
	}
	return f, st, nil
}

func readToolchainImageSum(file, archiveSum string) (string, error) {
	f, _, err := openToolchainImageFile(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 256))
	fields := strings.Fields(string(b))
	if err != nil || len(b) >= 256 || len(fields) != 4 || fields[0] != toolchainImageRecipe || fields[1] != helperDigest || fields[2] != archiveSum {
		return "", errors.New("工具链镜像校验记录无效")
	}
	if raw, err := hex.DecodeString(fields[3]); err != nil || len(raw) != sha256.Size {
		return "", errors.New("工具链镜像 SHA-256 记录无效")
	}
	return fields[3], nil
}

func (im toolchainImage) verify(ctx context.Context) error {
	f, st, err := openToolchainImageFile(im.file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var n int64
	if st.Size() != toolchainImageSize(im.pin) {
		return errors.New("工具链镜像大小不匹配")
	}
	for n < st.Size() {
		if err := ctx.Err(); err != nil {
			return err
		}
		read, err := f.Read(buf)
		n += int64(read)
		_, _ = h.Write(buf[:read])
		if err != nil {
			return err
		}
	}
	current, err := os.Lstat(im.file)
	if err != nil || !os.SameFile(st, current) || current.Size() != n || hex.EncodeToString(h.Sum(nil)) != im.sum {
		return errors.New("工具链镜像 SHA-256 校验失败")
	}
	return nil
}

func (im toolchainImage) mount(ctx context.Context) (string, msb.MountConfig, error) {
	if err := im.verify(ctx); err != nil {
		return "", msb.MountConfig{}, err
	}
	return "/sous/toolchains/" + im.pin.key(), msb.Mount.Disk(im.file, msb.DiskOptions{
		Format: "raw", Fstype: "ext4", Readonly: true, Nosuid: true, Nodev: true,
	}), nil
}

// Only the verified upstream archive enters this disposable, offline Guest.
// No host paths, project code, credentials, or writable attachments enter it.
func (w Workstation) buildToolchainImage(ctx context.Context, p toolchainPin, archive io.Reader, out io.Writer) (err error) {
	if err := w.runtimeEnv(); err != nil {
		return err
	}
	lock, err := lockFile(w.Home, ".ws-life.lock")
	if err != nil {
		return err
	}
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		lock.Close()
		return err
	}
	err = importHelperImage(ctx, w.Home, w.ImageArchive)
	lock.Close()
	if err != nil {
		return err
	}
	box, err := msb.CreateSandbox(ctx, wsName+"-tool-build-"+strings.ToLower(rand.Text()[:10]), msb.WithImage(helperImage),
		msb.WithPullPolicy(msb.PullPolicyNever), msb.WithCPUs(1), msb.WithMemory(1024),
		msb.WithNetwork(&msb.NetworkConfig{DefaultEgress: msb.PolicyActionDeny}))
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = errors.Join(err, box.Destroy(closeCtx, msb.WithDestroyForce()), box.Close())
	}()
	const input = "/tmp/sous-tool-source.tar.gz"
	const output = "/tmp/sous-tool-output.img"
	f, err := box.FS().WriteStream(ctx, input)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, archive)
	if err = errors.Join(err, f.Close(ctx)); err != nil {
		return err
	}
	// mkdir/extract and mke2fs operate as the fixed image's non-root helper.
	const build = `set -eu
umask 022
export E2FSPROGS_FAKE_TIME=1700000000 LC_ALL=C
[ "$(id -u)" -eq 1000 ]
/usr/sbin/mke2fs -V 2>&1 | grep -q '^mke2fs 1\.47\.0 '
[ "$(sha256sum "$1" | cut -d' ' -f1)" = "$6" ]
mkdir /tmp/sous-tool-root
tar -xzf "$1" --no-same-owner --no-same-permissions -C /tmp/sous-tool-root
root=/tmp/sous-tool-root/$3
[ -d "$root" ] && [ ! -L "$root" ] && [ -x "$root/$4" ]
find -P "$root" -exec touch -h -a -m -d @1700000000 {} +
truncate -s "$5" "$2"
uuid=d9e187b9-6c3c-449d-a68a-79aa0f60ba47
/usr/sbin/mke2fs -q -t ext4 -m 0 -O ^has_journal -U "$uuid" -E root_owner=0:0,lazy_itable_init=0,hash_seed="$uuid" -d "$root" "$2"
# mke2fs copies st_ctime from the extraction filesystem, even with a fake
# clock. Normalize it in the image; touch cannot set a host inode's ctime.
/usr/bin/python3 -I - "$root" >/tmp/sous-tool-inodes <<'PY'
import os, sys
root = sys.argv[1]
for parent, dirs, files in os.walk(root, followlinks=False):
    for name in sorted(dirs + files):
        target = '/' + os.path.relpath(os.path.join(parent, name), root)
        if any(ord(c) < 32 or c in '\\"' for c in target):
            raise ValueError('unsafe debugfs path')
        for field in ('ctime', 'atime'):
            print(f'set_inode_field "{target}" {field} @1700000000')
# This counter describes how the image was built, not its filesystem contents.
print('set_super_value kbytes_written 0')
PY
/usr/sbin/debugfs -w -f /tmp/sous-tool-inodes "$2" >/dev/null 2>/tmp/sous-tool-debugfs
[ "$(wc -l </tmp/sous-tool-debugfs)" -eq 1 ] || { tail -10 /tmp/sous-tool-debugfs >&2; exit 1; }`
	s := Session{Box: box}
	var logs strings.Builder
	code, err := s.Stream(ctx, "helper", "/tmp", nil, []string{"/bin/sh", "-c", build, "sh", input, output, p.archiveRoot, p.binary, fmt.Sprint(toolchainImageSize(p)), p.sha256}, nil, &logs, 5*time.Minute)
	if err != nil || code != 0 {
		return errors.Join(fmt.Errorf("工具链镜像生成失败：退出 %d，%s", code, clip(logs.String())), err)
	}
	r, err := box.FS().ReadStream(ctx, output)
	if err != nil {
		return err
	}
	defer r.Close()
	n, err := r.CopyTo(ctx, out)
	if err != nil || n != toolchainImageSize(p) {
		return errors.Join(fmt.Errorf("工具链镜像传输失败：%d 字节", n), err)
	}
	return nil
}
