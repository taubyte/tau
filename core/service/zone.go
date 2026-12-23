package service

import (
	"fmt"
	"strings"
)

// Zone is tau.<cloud>, the zone the cloud's own services are named under:
// `<service>.tau.<cloud>` for each public one, empty for a node that names no cloud.
func Zone(cloud string) string {
	if cloud = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(cloud), ".")); cloud == "" {
		return ""
	}
	return "tau." + cloud
}

// maxLabel and maxName are the longest label and name a resolver asks for.
const (
	maxLabel = 63
	maxName  = 253
)

// CheckCloud refuses a cloud whose zone is no domain name. A resolver refuses to
// ask for a name under it without sending a query, so none of the cloud's names
// would ever resolve.
func CheckCloud(cloud string) error {
	zone := Zone(cloud)
	if len(zone) > maxName {
		return fmt.Errorf("cloud %q: its zone %s is longer than %d characters", cloud, zone, maxName)
	}
	if zone == "" {
		return nil
	}
	for label := range strings.SplitSeq(zone, ".") {
		if !IsLabel(label) {
			return fmt.Errorf("cloud %q: %q is no DNS label: 1 to %d letters, digits and hyphens, with a hyphen at neither end", cloud, label, maxLabel)
		}
	}
	return nil
}

// IsLabel reports whether s is one DNS label, lower case.
func IsLabel(s string) bool {
	if s == "" || len(s) > maxLabel || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
