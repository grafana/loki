package sharding

import (
	"errors"

	"github.com/grafana/loki/v3/pkg/logproto"
)

// ChunkCursor walks one file in order by fingerprint, start time, end time,
// and checksum. At returns a value that remains valid after the next call
// to Next.
type ChunkCursor interface {
	Next() bool
	At() logproto.ChunkRefWithSizingInfo
	Err() error
	Close() error
}

// CloseChunkCursors releases all the supplied cursors.
func CloseChunkCursors(cursors []ChunkCursor) error {
	var err error
	for _, cursor := range cursors {
		if cursor != nil {
			err = errors.Join(err, cursor.Close())
		}
	}
	return err
}
