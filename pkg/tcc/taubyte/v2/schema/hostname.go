package schema

import (
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// The label a project occupies in a cloud's generated zone, derived from its id
// (engine.DeriveDNSLabel) so every cloud and client computes the same name:
//
//	<name>.<ProjectLabel(id)>.<cloud fqdn>
//	 db     tdw4ygm23gwgn      tau.somecloud.io

// ProjectLabelLength is the label's width; see engine.DeriveDNSLabel.
const ProjectLabelLength = 13

// ProjectLabel derives a project's label in a cloud's generated zone from its id.
// Panics only if the engine registry loses the derivation this package declares,
// which is a build-time contradiction rather than a runtime condition.
func ProjectLabel(projectID string) string {
	label, err := engine.Derive(engine.DeriveDNSLabel, projectID)
	if err != nil {
		panic("v2 schema declares " + engine.DeriveDNSLabel + " but the engine does not provide it: " + err.Error())
	}
	return label
}

// GeneratedHost spells out what a resource is reachable at, as far as the config can
// know it. The cloud's own fqdn is not in the config and is not guessed here — the
// caller that knows it appends the last segment.
//
//	GeneratedHost("db", "Qm…") == "db.tdw4ygm23gwgn"
//	GeneratedHost("",   "Qm…") == "tdw4ygm23gwgn"
func GeneratedHost(name, projectID string) string {
	label := ProjectLabel(projectID)
	if name == "" {
		return label
	}
	return strings.Join([]string{name, label}, ".")
}

// IsGeneratedHostOf is whether name is one GeneratedHost could spell for projectID:
// lower-case DNS labels, the last of them the project's.
func IsGeneratedHostOf(name, projectID string) bool {
	label := ProjectLabel(projectID)
	if name != label && !strings.HasSuffix(name, "."+label) {
		return false
	}
	for _, l := range strings.Split(name, ".") {
		if !isDNSLabel(l) {
			return false
		}
	}
	return true
}

func isDNSLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
