package forgetest

import "github.com/taubyte/tau/pkg/clients/git/forgetest/hermetic"

// Every binary running this suite reads source under hermetic's environment,
// set once for the process.
func init() { hermetic.Pin() }
