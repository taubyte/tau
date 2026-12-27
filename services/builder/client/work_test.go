package client

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkCrossesTheWireWhole(t *testing.T) {
	w := Work{JobID: "j", RepositoryKey: "github.com/acme/app", Ref: "refs/heads/main", CommitSHA: "c",
		Before: "b", ProjectID: "QmP", Attempt: 3, Environment: "prod", Prelude: "said", Within: time.Minute, Configures: true}
	require.Equal(t, w, WorkOf(w.Proto()))
}
