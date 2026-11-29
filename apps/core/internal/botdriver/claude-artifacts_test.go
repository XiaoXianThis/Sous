package botdriver

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"testing"
)

func TestValidateClaudeArtifacts(t *testing.T) {
	pin := func(b []byte) ClaudeArtifact {
		return ClaudeArtifact{Data: bytes.NewReader(b), Size: int64(len(b)), SHA256: sha256.Sum256(b)}
	}
	cli := pin(claudeELFFixture(elf.EM_AARCH64, "/lib/ld-linux-aarch64.so.1\x00"))
	adapter := pin([]byte("opaque test package bytes, never extracted"))
	badDigest := cli
	badDigest.SHA256[0] ^= 1
	badAdapter := adapter
	badAdapter.SHA256[0] ^= 1
	trailing := cli
	trailing.Data = bytes.NewReader(append(claudeELFFixture(elf.EM_AARCH64, "/lib/ld-linux-aarch64.so.1\x00"), 0))
	short := cli
	short.Size++
	large := cli
	large.Size = maxClaudeArtifactSize + 1
	emptyPin := cli
	emptyPin.SHA256 = [sha256.Size]byte{}
	noELF := pin([]byte{0xcf, 0xfa, 0xed, 0xfe})
	badEntry := claudeELFFixture(elf.EM_AARCH64, "")
	binary.LittleEndian.PutUint64(badEntry[24:], 0)
	for _, tc := range []struct {
		name         string
		cli, adapter ClaudeArtifact
		ok           bool
	}{
		{"linux-arm64-gnu", cli, adapter, true},
		{"linux-arm64-static-shape", pin(claudeELFFixture(elf.EM_AARCH64, "")), adapter, true},
		{"missing-pin", emptyPin, adapter, false},
		{"wrong-cli-digest", badDigest, adapter, false},
		{"wrong-adapter-digest", cli, badAdapter, false},
		{"missing-adapter", cli, ClaudeArtifact{}, false},
		{"trailing-bytes", trailing, adapter, false},
		{"short-read", short, adapter, false},
		{"oversize", large, adapter, false},
		{"macos-not-elf", noELF, adapter, false},
		{"wrong-machine", pin(claudeELFFixture(elf.EM_X86_64, "")), adapter, false},
		{"wrong-loader", pin(claudeELFFixture(elf.EM_AARCH64, "/lib/ld-musl-aarch64.so.1\x00")), adapter, false},
		{"no-executable-entry", pin(badEntry), adapter, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateClaudeArtifacts(tc.cli, tc.adapter); (err == nil) != tc.ok {
				t.Fatalf("ValidateClaudeArtifacts = %v, want success=%t", err, tc.ok)
			}
		})
	}
}

// Build only the ELF header and program table in memory. The bytes are not a
// runnable CLI or a substitute for a real Guest version/handshake probe.
func claudeELFFixture(machine elf.Machine, loader string) []byte {
	const header, program, base = 64, 56, 0x400000
	count := uint16(1)
	if loader != "" {
		count++
	}
	b := make([]byte, header+int(count)*program+len(loader))
	copy(b, "\x7fELF\x02\x01\x01")
	put16, put32, put64 := binary.LittleEndian.PutUint16, binary.LittleEndian.PutUint32, binary.LittleEndian.PutUint64
	put16(b[16:], uint16(elf.ET_EXEC))
	put16(b[18:], uint16(machine))
	put32(b[20:], uint32(elf.EV_CURRENT))
	put64(b[24:], base)
	put64(b[32:], header)
	put16(b[52:], header)
	put16(b[54:], program)
	put16(b[56:], count)
	load := b[header:]
	put32(load, uint32(elf.PT_LOAD))
	put32(load[4:], uint32(elf.PF_R|elf.PF_X))
	put64(load[16:], base)
	put64(load[32:], uint64(len(b)))
	put64(load[40:], uint64(len(b)))
	if loader != "" {
		interp := b[header+program:]
		put32(interp, uint32(elf.PT_INTERP))
		put64(interp[8:], header+2*program)
		put64(interp[32:], uint64(len(loader)))
		put64(interp[40:], uint64(len(loader)))
		copy(b[header+2*program:], loader)
	}
	return b
}
