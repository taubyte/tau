package cmtest

import (
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/cm/client"
)

// Serve runs cm on in until the test ends, configured as cfg says. It seals the
// cloud's keys under the keyring, which a test runs where cm can find it.
func Serve(t testing.TB, in *servicetest.Instance, cfg client.HostConfig) {
	t.Helper()
	in.Configure(service.CM, func(into any) error {
		*into.(*client.HostConfig) = cfg
		return nil
	})
	s, err := cm.New(in.For(t, service.CM))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.CM, s)
}
