package streams

import "context"

type ignoreStartRowKey struct{}

// WithoutStartRow makes Open skip start_row so queries use stream IDs across object versions.
func WithoutStartRow(ctx context.Context) context.Context {
	return context.WithValue(ctx, ignoreStartRowKey{}, true)
}
