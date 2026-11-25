package hub

import (
	"os"

	"golang.org/x/sys/unix"
)

func renameAgentArtifact(src, dst *os.Root, name string) error {
	from, err := src.Open(".")
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := dst.Open(".")
	if err != nil {
		return err
	}
	defer to.Close()
	return unix.RenameatxNp(int(from.Fd()), name, int(to.Fd()), name, unix.RENAME_EXCL|unix.RENAME_NOFOLLOW_ANY)
}
