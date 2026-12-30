package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// sealedAs is a secret sealed under one copy of a version of key.
func sealedAs(key string, v uint64, copyID string) sealedSecret {
	return sealedSecret{name: "s", sealed: &keyringv1.Sealed{Key: &keyringv1.KeyRef{Owner: "o", Name: []string{key}}, Version: v, Copy: copyID}}
}

// Two copies of one version are two keys: each held in memory under its own name,
// each sealing secrets that open under it alone, and a secret under the copy that is
// not the newest moves to it.
func TestTwoCopiesOfOneVersionAreTwoKeys(t *testing.T) {
	ref := &keyringv1.KeyRef{Owner: "o", Name: []string{"k"}}
	a := &keyringv1.StoredKey{Ref: ref, Version: 1, Copy: "aa", Ring: "r"}
	b := &keyringv1.StoredKey{Ref: ref, Version: 1, Copy: "bb", Ring: "r"}
	assert.NotEqual(t, hotNameOf(a), hotNameOf(b))
	assert.NotEqual(t, valueAAD("o", "s", a), valueAAD("o", "s", b))

	assert.True(t, moving(sealedAs("k", 1, "aa"), b), "a secret under another copy of the newest version stays")
	assert.False(t, moving(sealedAs("k", 1, "bb"), b))
	assert.True(t, moving(sealedAs("k", 0, ""), b))
	assert.True(t, moving(sealedAs("k", 1, "bb"), &keyringv1.StoredKey{Ref: ref, Version: 2, Copy: "bb"}))
	assert.False(t, moving(sealedAs("k", 2, "cc"), b), "a secret under a newer version moved back")

	s := &Secrets{clock: systemClock{}, hot: map[string]*hotKey{}}
	s.keep(a, []byte("a"))
	s.keep(b, []byte("b"))
	other := &keyringv1.StoredKey{Ref: ref, Version: 2, Copy: "aa"}
	s.keep(other, []byte("2"))
	below := &keyringv1.StoredKey{Ref: &keyringv1.KeyRef{Owner: "o", Name: []string{"k#1", "x"}}, Version: 1, Copy: "aa"}
	s.keep(below, []byte("below"))

	got, ok := s.hotKey(a)
	require.True(t, ok)
	assert.Equal(t, []byte("a"), got)
	got, ok = s.hotKey(b)
	require.True(t, ok)
	assert.Equal(t, []byte("b"), got)

	s.forgetVersion(ref, 1)
	for _, gone := range []*keyringv1.StoredKey{a, b} {
		_, ok := s.hotKey(gone)
		assert.False(t, ok, "copy %s of version 1 is still held", gone.GetCopy())
	}
	for _, kept := range []*keyringv1.StoredKey{other, below} {
		_, ok := s.hotKey(kept)
		assert.True(t, ok, "%v went with version 1 of another key", kept)
	}
}
