package aferofs_test

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/fsys/aferofs"
	"github.com/taubyte/tau/pkg/fsys/fsystest"
)

func TestAfero(t *testing.T) {
	fsystest.Run(t, func(*testing.T) fsys.FS { return aferofs.New(afero.NewMemMapFs()) })
}

func TestAferoOnDisk(t *testing.T) {
	fsystest.Run(t, func(t *testing.T) fsys.FS { return aferofs.New(afero.NewBasePathFs(afero.NewOsFs(), t.TempDir())) })
}
