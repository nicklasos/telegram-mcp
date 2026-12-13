package secret

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKey() []byte { return bytes.Repeat([]byte{7}, 32) }

func TestSealOpenRoundTrip(t *testing.T) {
	box, err := NewBox(testKey())
	require.NoError(t, err)

	ct, err := box.Seal([]byte("refresh-token"), []byte("sub-1"))
	require.NoError(t, err)
	assert.NotContains(t, string(ct), "refresh-token")

	pt, err := box.Open(ct, []byte("sub-1"))
	require.NoError(t, err)
	assert.Equal(t, "refresh-token", string(pt))
}

func TestOpenFailsForOtherRow(t *testing.T) {
	box, err := NewBox(testKey())
	require.NoError(t, err)
	ct, err := box.Seal([]byte("refresh-token"), []byte("sub-1"))
	require.NoError(t, err)

	_, err = box.Open(ct, []byte("sub-2"))
	assert.Error(t, err)
}

func TestOpenFailsWithOtherKey(t *testing.T) {
	box, _ := NewBox(testKey())
	other, _ := NewBox(bytes.Repeat([]byte{8}, 32))
	ct, err := box.Seal([]byte("x"), nil)
	require.NoError(t, err)

	_, err = other.Open(ct, nil)
	assert.Error(t, err)
}

func TestSealUsesFreshNonce(t *testing.T) {
	box, _ := NewBox(testKey())
	a, _ := box.Seal([]byte("same"), nil)
	b, _ := box.Seal([]byte("same"), nil)
	assert.NotEqual(t, a, b)
}

func TestNewBoxRejectsShortKey(t *testing.T) {
	_, err := NewBox([]byte("short"))
	assert.Error(t, err)
}
