//go:build cgo && darwin && arm64

package localrun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Run the same synthetic npm fixtures on the actual Guest, including its
// Linux directory exchange and the unprivileged ACP probe. No npm registry,
// real helper, account, or model endpoint is involved.
func TestLiveNPMInstallIntegrity(t *testing.T) {
	if os.Getenv("SOUS_TEST_INSTALLER_GUEST") != "1" {
		t.Skip("requires pinned Apple Silicon workstation fixtures")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	fixture := filepath.Join(t.TempDir(), "install-tests")
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", fixture, "../guestwork")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build Linux installer fixture: %v\n%s", err, out)
	}
	runtimeHome, err := os.MkdirTemp("/private/tmp", "sous-npm-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtimeHome)
	w := Workstation{Home: runtimeHome, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"),
		ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(realTemp(t), "projects"), Network: NetworkLimited}
	s, err := w.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		s.Close()
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := w.Stop(cleanup); err != nil {
			t.Error(err)
		}
	}()
	in, err := os.Open(fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	const guestFixture = "/tmp/sous-install-tests"
	out, err := s.Box.FS().WriteStream(ctx, guestFixture)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close(ctx)); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	code, err := s.Stream(ctx, "root", "/", nil,
		[]string{"/bin/sh", "-c", `chmod 755 "$1" && exec "$1" -test.run '^TestNPMInstall' -test.v`, "sh", guestFixture}, nil, &log, 30*time.Second)
	if err != nil || code != 0 {
		t.Fatalf("offline Guest installer fixture: %d %v\n%s", code, err, log.String())
	}
	t.Log(log.String())
}
