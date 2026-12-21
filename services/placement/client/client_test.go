package client

import (
	"testing"

	"github.com/stretchr/testify/require"

	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
)

// An answer is about the one resource asked, naming peers; anything else is an
// error, not advice.
func TestAnAnswerMustBeAboutTheResourceAsked(t *testing.T) {
	_, err := adviceOf(&placementv1.AdviseResponse{})
	require.Error(t, err)
	_, err = adviceOf(&placementv1.AdviseResponse{Advice: []*placementv1.Advice{{}, {}}})
	require.Error(t, err)
	_, err = adviceOf(&placementv1.AdviseResponse{Advice: []*placementv1.Advice{{Candidates: []*placementv1.Candidate{{Peer: "not a peer"}}}}})
	require.Error(t, err)
}
