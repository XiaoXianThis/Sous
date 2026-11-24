//go:build cgo

package localrun

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
)

// This is a real hardware test, not a mock of the SDK contract.
func TestLiveOwnedWorkspaceAndAgentChannel(t *testing.T) {
	if os.Getenv("SOUS_TEST_MICROSANDBOX") != "1" {
		t.Skip("requires hardware virtualization and pinned fixtures")
	}
	home, err := os.MkdirTemp("/private/tmp", "s-av-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	o := GuestOptions{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_MSBOX_IMAGE_ARCHIVE")}
	unlock, err := prepare(ctx, o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err = importImage(ctx, home, o.ImageArchive); err != nil {
		t.Fatal(err)
	}
	id := namePrefix + "channel"
	if err = recordGuest(home, id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reclaim(ctx, home, id); err != nil {
			t.Error(err)
		}
	}()
	box, err := msb.CreateSandbox(ctx, id, msb.WithImage(image), msb.WithPullPolicy(msb.PullPolicyNever), msb.WithNetwork(msb.NetworkPolicy.None()), msb.WithMounts(map[string]msb.MountConfig{"/workspace": msb.Mount.Owned(msb.OwnedVolumeOptions{Kind: msb.VolumeKindDisk, SizeMiB: 128, Nodev: true, Nosuid: true})}), msb.WithMemory(512))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	if err := box.FS().Write(ctx, "/workspace/seed.txt", []byte("seed")); err != nil {
		t.Fatal(err)
	}
	run, err := box.ExecStream(ctx, "/bin/sh", []string{"-ec", `test "$(cat /workspace/seed.txt)" = seed; grep ' /workspace .* - ext4 ' /proc/self/mountinfo; read -r line; printf 'received:%s\n' "$line"`}, msb.WithExecStdinPipe())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	sink := run.TakeStdin()
	if sink == nil {
		t.Fatal("no stdin")
	}
	defer sink.Close()
	if _, err := sink.WriteCtx(ctx, []byte("control-frame\n")); err != nil {
		t.Fatal(err)
	}
	out, err := run.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.ExitCode() != 0 || !strings.Contains(string(out.Stdout()), "received:control-frame") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", out.ExitCode(), out.Stdout(), out.Stderr())
	}
	t.Logf("owned ext4 project mount and guest stdin/stdout confirmed: %s", out.Stdout())
}
