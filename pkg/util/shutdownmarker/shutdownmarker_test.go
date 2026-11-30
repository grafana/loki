package shutdownmarker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShutdownMarker(t *testing.T) {
	p := GetPath(t.TempDir())
	require.Equal(t, FileName, filepath.Base(p))

	exists, err := Exists(p)
	require.NoError(t, err)
	require.False(t, exists)

	require.NoError(t, Create(p))
	exists, err = Exists(p)
	require.NoError(t, err)
	require.True(t, exists)

	require.NoError(t, Remove(p))
	exists, err = Exists(p)
	require.NoError(t, err)
	require.False(t, exists)

	require.NoError(t, Remove(p), "removing a marker that does not exist is not an error")
}

func TestExists_ReportsADirectoryAsNoMarker(t *testing.T) {
	p := GetPath(t.TempDir())
	require.NoError(t, os.Mkdir(p, 0o750))

	exists, err := Exists(p)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestCreate_FailsWithoutTheDirectory(t *testing.T) {
	require.Error(t, Create(GetPath(filepath.Join(t.TempDir(), "missing"))))
}
