package guestwork

import (
	"regexp"
	"strings"
)

const PrivateCopyTree = ".sous"

const (
	legacyCopySegment = `[a-z0-9]{1,40}`
	ulidCopyPrefix    = "u-"
)

var (
	legacyCopyID = regexp.MustCompile(`^` + legacyCopySegment + `$`)
	upperCopyID  = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	copySegment  = regexp.MustCompile(`^(?:` + legacyCopySegment + `|` + ulidCopyPrefix + `[0-7][0-9a-hjkmnp-tv-z]{25})$`)
)

// PrivateCopySegment encodes a durable ID for a path on a case-insensitive
// host. Keep legacy lowercase paths unchanged and reserve a separate namespace
// for canonical ULIDs so an uppercase ID cannot alias a lowercase ID.
func PrivateCopySegment(id string) string {
	switch {
	case legacyCopyID.MatchString(id):
		return id
	case upperCopyID.MatchString(id):
		return ulidCopyPrefix + strings.ToLower(id)
	default:
		return ""
	}
}

func IsWritablePrivateCopyPath(cwd string) bool {
	rel, ok := strings.CutPrefix(cwd, ProjectRoot+"/"+PrivateCopyTree+"/")
	if !ok {
		return false
	}
	project, agent, ok := strings.Cut(rel, "/")
	return ok && copySegment.MatchString(project) && copySegment.MatchString(agent)
}
