package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestASealOpensOnlyWithItsKeyNonceAndBinding(t *testing.T) {
	key, err := newKey()
	require.NoError(t, err)
	nonce, ciphertext, err := seal(key, []byte("v"), []byte("aad"))
	require.NoError(t, err)
	got, err := unseal(key, nonce, ciphertext, []byte("aad"))
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))

	_, err = unseal(key, nonce, ciphertext, []byte("elsewhere"))
	assert.Error(t, err)
	_, err = unseal(key, nonce[:4], ciphertext, []byte("aad"))
	assert.Error(t, err)
	other, err := newKey()
	require.NoError(t, err)
	_, err = unseal(other, nonce, ciphertext, []byte("aad"))
	assert.Error(t, err)
	_, _, err = seal([]byte("short"), []byte("v"), nil)
	assert.Error(t, err)
	_, err = unseal([]byte("short"), nonce, ciphertext, nil)
	assert.Error(t, err)
}
