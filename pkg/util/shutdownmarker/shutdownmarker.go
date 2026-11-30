// Package shutdownmarker manages the file that marks an instance to release
// its resources on shutdown, because it is going to be scaled down. It
// survives a restart, so an instance that crashes before its shutdown keeps
// the preparation.
package shutdownmarker

import (
	"os"
	"path"
	"time"

	"github.com/grafana/dskit/multierror"
)

// FileName is the name of the shutdown marker in its directory.
const FileName = "shutdown-requested.txt"

// GetPath returns the path of the shutdown marker in dir.
func GetPath(dir string) string {
	return path.Join(dir, FileName)
}

// Create writes the shutdown marker at p, then syncs the file and its
// directory, so the marker is on disk when Create returns.
func Create(p string) error {
	// Write the file, fsync it, then fsync the containing directory in order to guarantee
	// it is persisted to disk. From https://man7.org/linux/man-pages/man2/fsync.2.html
	//
	// > Calling fsync() does not necessarily ensure that the entry in the
	// > directory containing the file has also reached disk.  For that an
	// > explicit fsync() on a file descriptor for the directory is also
	// > needed.
	file, err := os.Create(p)
	if err != nil {
		return err
	}

	merr := multierror.New()
	_, err = file.WriteString(time.Now().UTC().Format(time.RFC3339))
	merr.Add(err)
	merr.Add(file.Sync())
	merr.Add(file.Close())

	if err := merr.Err(); err != nil {
		return err
	}

	dir, err := os.OpenFile(path.Dir(p), os.O_RDONLY, 0o777)
	if err != nil {
		return err
	}

	merr.Add(dir.Sync())
	merr.Add(dir.Close())
	return merr.Err()
}

// Remove removes the shutdown marker at p if it exists, then syncs its
// directory.
func Remove(p string) error {
	err := os.Remove(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	dir, err := os.OpenFile(path.Dir(p), os.O_RDONLY, 0o777)
	if err != nil {
		return err
	}

	merr := multierror.New()
	merr.Add(dir.Sync())
	merr.Add(dir.Close())
	return merr.Err()
}

// Exists reports whether a shutdown marker exists at p.
func Exists(p string) (bool, error) {
	s, err := os.Stat(p)
	if err != nil && os.IsNotExist(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return s.Mode().IsRegular(), nil
}
