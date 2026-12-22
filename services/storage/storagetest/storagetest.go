// Package storagetest is storage on the network for the tests of services that keep
// objects: a real storage node, found by discovery as storage is. It reads the
// region's settings from cm, which a test runs where storage can find it.
package storagetest

import (
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/storage"
)

// Serve runs storage on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) {
	t.Helper()
	s, err := storage.New(in.For(t, service.Storage))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.Storage, s)
}
