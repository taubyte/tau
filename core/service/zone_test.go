package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTheServicesZoneIsUnderTheCloud(t *testing.T) {
	require.Equal(t, "tau.example.com", Zone("Example.com."))
	require.Empty(t, Zone(""))
}
