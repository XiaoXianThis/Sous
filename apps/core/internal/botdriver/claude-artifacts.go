package botdriver

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"errors"
	"io"
)

const maxClaudeArtifactSize = 512 << 20

// ClaudeArtifact describes already-open bytes, not a discovery or execution
// path. Size is the size of the whole artifact (for a file, from its handle).
// The reader must represent stable bytes. A future importer must verify the
// exact bytes it hands to the Guest, not reuse a path checked earlier.
// SHA256 must come from independently trusted release metadata. A hash picked
// from the input being checked does not authenticate its source.
type ClaudeArtifact struct {
	Data   io.ReaderAt
	Size   int64
	SHA256 [sha256.Size]byte
}

// ValidateClaudeArtifacts checks a fixed native CLI and a fixed ACP npm package
// tarball for the Debian arm64 qualification candidate. It neither opens a
// path nor runs, extracts, or installs anything. The adapter tarball is opaque:
// it does not authenticate installed dependencies or prove runtime compatibility.
// Neither digest proves a claimed version; verify those against upstream
// metadata and probe the actual CLI and ACP versions inside the Guest later.
// This function does not create a qualified Profile.
func ValidateClaudeArtifacts(cli, adapter ClaudeArtifact) error {
	if err := checkClaudeArtifact(cli); err != nil {
		return errors.New("Claude CLI artifact identity could not be verified")
	}
	if !claudeLinuxARM64Executable(io.NewSectionReader(cli.Data, 0, cli.Size)) {
		return errors.New("Claude CLI is not an AArch64 ELF executable for the Debian Guest")
	}
	if err := checkClaudeArtifact(adapter); err != nil {
		return errors.New("Claude ACP package identity could not be verified")
	}
	return nil
}

func checkClaudeArtifact(a ClaudeArtifact) error {
	if a.Data == nil || a.Size <= 0 || a.Size > maxClaudeArtifactSize || a.SHA256 == ([sha256.Size]byte{}) {
		return errors.New("missing or invalid artifact pin")
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.NewSectionReader(a.Data, 0, a.Size)); err != nil || n != a.Size || !bytes.Equal(h.Sum(nil), a.SHA256[:]) {
		return errors.New("artifact does not match the pin")
	}
	var extra [1]byte
	if n, err := a.Data.ReadAt(extra[:], a.Size); n != 0 || !errors.Is(err, io.EOF) {
		return errors.New("artifact size does not match")
	}
	return nil
}

func claudeLinuxARM64Executable(r *io.SectionReader) bool {
	f, err := elf.NewFile(r)
	if err != nil {
		return false
	}
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_AARCH64 ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
		return false
	}
	var executable, interpreter bool
	for _, p := range f.Progs {
		if p.Off > uint64(r.Size()) || p.Filesz > uint64(r.Size())-p.Off {
			return false
		}
		switch p.Type {
		case elf.PT_LOAD:
			if p.Flags&elf.PF_X != 0 && p.Filesz > 0 && p.Memsz >= p.Filesz && f.Entry >= p.Vaddr && f.Entry-p.Vaddr < p.Filesz {
				executable = true
			}
		case elf.PT_INTERP:
			const loader = "/lib/ld-linux-aarch64.so.1\x00"
			if interpreter || p.Filesz != uint64(len(loader)) {
				return false
			}
			var name [len(loader)]byte
			if _, err := io.ReadFull(p.Open(), name[:]); err != nil || string(name[:]) != loader {
				return false
			}
			interpreter = true
		}
	}
	return executable
}
