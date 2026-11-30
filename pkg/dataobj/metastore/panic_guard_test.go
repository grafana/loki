package metastore

import (
	"errors"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
)

func TestRecoverPanic(t *testing.T) {
	t.Run("turns a panic of the function into its error", func(t *testing.T) {
		err := func() (err error) {
			defer recoverPanic(log.NewNopLogger(), "reading a section", &err)
			panic("boom")
		}()

		require.EqualError(t, err, "panic reading a section: boom")
	})

	t.Run("keeps the error of a function that does not panic", func(t *testing.T) {
		failure := errors.New("read failed")
		err := func() (err error) {
			defer recoverPanic(log.NewNopLogger(), "reading a section", &err)
			return failure
		}()

		require.ErrorIs(t, err, failure)
	})

	t.Run("returns no error for a function that succeeds", func(t *testing.T) {
		err := func() (err error) {
			defer recoverPanic(log.NewNopLogger(), "reading a section", &err)
			return nil
		}()

		require.NoError(t, err)
	})
}
