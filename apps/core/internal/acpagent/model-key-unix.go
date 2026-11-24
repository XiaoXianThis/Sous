//go:build !windows

package acpagent

// Desktop credentials are stored in a 0600 file under a 0700 directory.
func protectModelKey(key string) ([]byte, error)   { return []byte(key), nil }
func unprotectModelKey(raw []byte) (string, error) { return string(raw), nil }
