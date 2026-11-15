package service

import "strings"

// Zone is tau.<cloud>, the zone the cloud's own services are named under (D108):
// `<service>.tau.<cloud>` for each public one, empty for a node that names no cloud.
func Zone(cloud string) string {
	if cloud = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(cloud), ".")); cloud == "" {
		return ""
	}
	return "tau." + cloud
}
