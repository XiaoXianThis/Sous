//go:build !darwin

package hub

import (
	"errors"
	"os"
)

func renameAgentArtifact(_, _ *os.Root, _ string) error {
	return errors.New("atomic private artifact move is not supported on this host")
}
