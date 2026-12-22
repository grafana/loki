package xcap

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

type ctxKeyType string

const (
	captureKey ctxKeyType = "capture"
	regionKey  ctxKeyType = "region"
)

// CaptureFromContext returns the Capture from the context, or nil if no Capture
// is present.
func CaptureFromContext(ctx context.Context) *Capture {
	v, ok := ctx.Value(captureKey).(*Capture)
	if !ok {
		return nil
	}
	return v
}

// contextWithCapture returns a new context with the given Capture.
func contextWithCapture(ctx context.Context, capture *Capture) context.Context {
	return context.WithValue(ctx, captureKey, capture)
}

// RegionFromContext returns the current Region from the context, or nil if no Region
// is present.
func RegionFromContext(ctx context.Context) *Region {
	v, ok := ctx.Value(regionKey).(*Region)
	if !ok {
		return nil
	}
	return v
}

// ContextWithRegion returns a new context with the given Region.
func ContextWithRegion(ctx context.Context, region *Region) context.Context {
	return context.WithValue(ctx, regionKey, region)
}

// ContextWithoutCapture returns a copy of ctx that holds no Capture, but keeps
// the Region of ctx. Work that runs with the copy starts no Regions, and
// records all its observations in the Region of ctx.
//
// Use it for long work that starts many Regions. A Capture holds every Region
// that starts in it until the Capture is dropped, so that work grows the
// Capture for its whole lifetime. With the copy, the Capture still sees the
// totals of the work through the Region of ctx, but not the statistics of
// each Region that the work would start.
func ContextWithoutCapture(ctx context.Context) context.Context {
	return contextWithCapture(ctx, nil)
}

// ContextWithSpan injects span into ctx via [trace.ContextWithSpan].
// If span is an [*Span] with a linked [Region], the Region is also
// injected so that [RegionFromContext] returns it downstream.
func ContextWithSpan(ctx context.Context, span trace.Span) context.Context {
	ctx = trace.ContextWithSpan(ctx, span)
	if s, ok := span.(*Span); ok && s.region != nil {
		ctx = ContextWithRegion(ctx, s.region)
	}
	return ctx
}
