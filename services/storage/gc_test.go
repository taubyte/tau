package storage

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEveryGateClosesByName(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	long := now.Add(-48 * time.Hour)
	grace := 24 * time.Hour

	require.NoError(t, Gates{SupersededAt: long}.Open(Superseded, now, grace, 0))
	require.NoError(t, Gates{AbsentAt: long, AbsentNow: true}.Open(Abandoned, now, grace, 0))
	require.NoError(t, Gates{ProvenHolders: 3, Handed: true}.Open(Misplaced, now, grace, 3))
	require.NoError(t, Gates{Bare: true, Handed: true}.Open(Misplaced, now, grace, 3))

	type testCase struct {
		name    string
		gates   Gates
		purpose Purpose
		holders int
		says    string
	}
	for _, c := range []testCase{
		{"never superseded", Gates{}, Superseded, 0, "no barrier of index holders"},
		{"superseded within grace", Gates{SupersededAt: now.Add(-time.Hour)}, Superseded, 0, "grace is"},
		{"never absent", Gates{AbsentNow: true}, Abandoned, 0, "holds its row, or did not answer"},
		{"absent before, not now", Gates{AbsentAt: long}, Abandoned, 0, "holds its row, or did not answer"},
		{"absent within grace", Gates{AbsentAt: now.Add(-time.Hour), AbsentNow: true}, Abandoned, 0, "grace is"},
		{"no holders", Gates{ProvenHolders: 3, Handed: true}, Misplaced, 0, "names no holder"},
		{"not handed", Gates{ProvenHolders: 3}, Misplaced, 3, "has not taken every reference"},
		{"unproven", Gates{ProvenHolders: 2, Handed: true}, Misplaced, 3, "2 of 3 holders proved"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.gates.Open(c.purpose, now, grace, c.holders)
			require.ErrorIs(t, err, ErrGateClosed)
			require.Contains(t, err.Error(), c.says)
			require.Contains(t, err.Error(), c.purpose.String())
		})
	}

	err := Gates{}.Open(Purpose(99), now, grace, 3)
	require.ErrorIs(t, err, ErrGateClosed)
	require.Contains(t, err.Error(), "purpose(99)")
}

func TestThePurposesAskDifferentQuestions(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	grace := 24 * time.Hour

	// A version superseded long ago, on a node that proved nothing, is collected
	// as superseded and not dropped as misplaced.
	g := Gates{SupersededAt: now.Add(-48 * time.Hour)}
	require.NoError(t, g.Open(Superseded, now, grace, 3))
	require.ErrorIs(t, g.Open(Misplaced, now, grace, 3), ErrGateClosed)
	require.ErrorIs(t, g.Open(Abandoned, now, grace, 3), ErrGateClosed)

	// A copy every holder proved and took is dropped as misplaced, never as dead.
	g = Gates{ProvenHolders: 3, Handed: true}
	require.NoError(t, g.Open(Misplaced, now, grace, 3))
	require.ErrorIs(t, g.Open(Superseded, now, grace, 3), ErrGateClosed)
	require.ErrorIs(t, g.Open(Abandoned, now, grace, 3), ErrGateClosed)
}

func TestGraceIsMeasuredFromLocalObservation(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	grace := 24 * time.Hour

	// Exactly at the window it opens; one nanosecond short it does not.
	require.NoError(t, Gates{SupersededAt: now.Add(-grace)}.Open(Superseded, now, grace, 0))
	require.ErrorIs(t, Gates{SupersededAt: now.Add(-grace + time.Nanosecond)}.Open(Superseded, now, grace, 0), ErrGateClosed)
	require.NoError(t, Gates{AbsentAt: now.Add(-grace), AbsentNow: true}.Open(Abandoned, now, grace, 0))
	require.ErrorIs(t, Gates{AbsentAt: now.Add(-grace + time.Nanosecond), AbsentNow: true}.Open(Abandoned, now, grace, 0), ErrGateClosed)
}

func TestBlocksHasNoDoorForEnumeratingOrDeleting(t *testing.T) {
	tp := reflect.TypeOf((*Blocks)(nil)).Elem()
	var methods []string
	for i := 0; i < tp.NumMethod(); i++ {
		methods = append(methods, tp.Method(i).Name)
	}
	sort.Strings(methods)
	require.Equal(t, []string{"Block", "Has", "Links"}, methods,
		"Blocks may not grow AllKeysChan, a delete or any other enumeration: the node's "+
			"blockstore holds every service's blocks, and only the node's collector deletes one")
}

func TestPurposeNamesItself(t *testing.T) {
	require.Equal(t, "superseded", Superseded.String())
	require.Equal(t, "abandoned", Abandoned.String())
	require.Equal(t, "misplaced", Misplaced.String())
	require.Equal(t, "purpose(7)", Purpose(7).String())
}
