package bucket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client/hedging"
)

// NewClientWithHedgedReads returns a bucket client whose reads of object contents and attributes
// are hedged with hedgingCfg: a read that has no response headers after hedgingCfg.At gets another
// request, and the first response wins. Writes, deletes, listings and existence checks are not
// hedged.
//
// Hedging only covers the wait for response headers. A response that stalls in its body is not
// hedged. Every read attempt is measured in readAttemptDuration and logged when slower than
// slowReadAttempt, whether hedging is on or not, so stalls stay visible.
//
// With hedging on, the bucket holds two clients, so it can hold twice the idle connections. Reads
// use only the hedged client. It returns one client when hedging is off (hedgingCfg.At is 0), and
// when the backend has no HTTP transport to hedge. Only S3, GCS, Azure and Swift have one.
func NewClientWithHedgedReads(ctx context.Context, backend string, cfg Config, name string, hedgingCfg hedging.Config, logger log.Logger) (objstore.Bucket, error) {
	observe := observeReadAttempts(logger)
	plain, err := NewClient(ctx, backend, cfg, name, logger, observe)
	if err != nil {
		return nil, fmt.Errorf("create bucket: %w", err)
	}
	if hedgingCfg.At == 0 || !supportsTransportWrapper(backend) {
		return plain, nil
	}

	hedged, err := newHedgedClient(ctx, backend, cfg, name, hedgingCfg, observe, logger)
	if err != nil {
		// The plain client holds idle connections, so close it. Its close error cannot add to err.
		_ = plain.Close()
		return nil, err
	}
	return &hedgedReadsBucket{Bucket: plain, hedged: hedged}, nil
}

// supportsTransportWrapper reports whether NewClient applies its transport wrapper for backend.
func supportsTransportWrapper(backend string) bool {
	switch backend {
	case S3, GCS, Azure, Swift:
		return true
	default:
		return false
	}
}

// newHedgedClient returns a bucket client whose HTTP transport hedges every request with
// hedgingCfg. hedgingCfg.At must not be 0. A non-nil wrapAttempt wraps the transport inside the
// hedging, so it sees each attempt.
func newHedgedClient(ctx context.Context, backend string, cfg Config, name string, hedgingCfg hedging.Config, wrapAttempt func(http.RoundTripper) http.RoundTripper, logger log.Logger) (objstore.InstrumentedBucket, error) {
	// NewClient takes a transport wrapper without an error return, and hedging can fail to build
	// its transport. NewClient calls the wrapper before it returns, so the error is kept here.
	var hedgeErr error
	wrapHedged := func(rt http.RoundTripper) http.RoundTripper {
		if wrapAttempt != nil {
			rt = wrapAttempt(rt)
		}
		hedgedRT, err := hedgingCfg.RoundTripperWithRegisterer(rt, prometheus.WrapRegistererWithPrefix("loki_", prometheus.DefaultRegisterer))
		if err != nil {
			hedgeErr = err
			return rt
		}
		return hedgedRT
	}

	hedged, err := NewClient(ctx, backend, cfg, name, logger, wrapHedged)
	if err != nil {
		return nil, fmt.Errorf("create hedged bucket: %w", err)
	}
	if hedgeErr != nil {
		_ = hedged.Close()
		return nil, fmt.Errorf("create hedged transport: %w", hedgeErr)
	}
	return hedged, nil
}

// hedgedReadsBucket sends Get, GetRange and Attributes to a client with a hedged transport, and
// every other method to a client without one. Both clients read the same bucket.
//
// Reads of object contents are idempotent and wait on object storage, so a second request cuts
// short a read that stalls. Writes must not be sent twice, and listings and existence checks are
// cheap, so they stay on the plain client.
type hedgedReadsBucket struct {
	objstore.Bucket
	hedged objstore.Bucket
}

func (b *hedgedReadsBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	return b.hedged.Get(ctx, name)
}

func (b *hedgedReadsBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	return b.hedged.GetRange(ctx, name, off, length)
}

func (b *hedgedReadsBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	return b.hedged.Attributes(ctx, name)
}

// Close closes both clients and returns their errors.
func (b *hedgedReadsBucket) Close() error {
	return errors.Join(b.Bucket.Close(), b.hedged.Close())
}
