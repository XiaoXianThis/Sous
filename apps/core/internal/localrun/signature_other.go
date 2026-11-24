//go:build !darwin

package localrun

func sameTeamSignature(string) bool { return false }
