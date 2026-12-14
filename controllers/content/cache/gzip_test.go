package cache

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompressDecompress(t *testing.T) {
	contentJSON := []byte(`{"dummyField": "dummyData"}`)

	compressed, err := Gzip(contentJSON)
	require.NoError(t, err)

	decompressed, err := Gunzip(compressed)
	require.NoError(t, err)

	require.JSONEq(t, string(contentJSON), string(decompressed))
}

func TestGunzipContentAtMaxSize(t *testing.T) {
	content := make([]byte, maxsize)

	compressed, err := Gzip(content)
	require.NoError(t, err)

	result, err := Gunzip(compressed)
	require.NoError(t, err)

	require.Len(t, result, maxsize)
}

func TestGunzipContentOverMaxSize(t *testing.T) {
	content := make([]byte, maxsize+1)

	compressed, err := Gzip(content)
	require.NoError(t, err)

	_, err = Gunzip(compressed)
	require.Error(t, err)
}
