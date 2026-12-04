package server

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

func TestInjectHTTPHeaderIntoGRPCRequest(t *testing.T) {
	for _, tt := range []struct {
		name, header       string
		md, expectMetadata metadata.MD
	}{
		{
			name:           "creates new metadata and sets header",
			header:         "true",
			expectMetadata: metadata.New(map[string]string{httpreq.LokiDisablePipelineWrappersHeader: "true"}),
		},
		{
			name:           "sets header on existing metadata",
			header:         "true",
			md:             metadata.New(map[string]string{"x-foo": "bar"}),
			expectMetadata: metadata.New(map[string]string{"x-foo": "bar", httpreq.LokiDisablePipelineWrappersHeader: "true"}),
		},
		{
			name:           "no header, leave metadata untouched",
			md:             metadata.New(map[string]string{"x-foo": "bar"}),
			expectMetadata: metadata.New(map[string]string{"x-foo": "bar"}),
		},
		{
			name:           "no header",
			expectMetadata: nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.header != "" {
				ctx = httpreq.InjectHeader(context.Background(), httpreq.LokiDisablePipelineWrappersHeader, tt.header)
			}

			if tt.md != nil {
				ctx = metadata.NewOutgoingContext(ctx, tt.md)
			}

			ctx = injectHTTPHeadersIntoGRPCRequest(ctx)
			md, _ := metadata.FromOutgoingContext(ctx)
			require.EqualValues(t, tt.expectMetadata, md)
		})
	}
}

func TestExtractHTTPHeaderFromGRPCRequest(t *testing.T) {
	for _, tt := range []struct {
		name         string
		md           metadata.MD
		expectedResp string
	}{
		{
			name:         "extracts header from metadata",
			md:           metadata.New(map[string]string{httpreq.LokiDisablePipelineWrappersHeader: "true"}),
			expectedResp: "true",
		},
		{
			name: "non-nil metadata without header",
			md:   metadata.New(map[string]string{"x-foo": "bar"}),
		},
		{
			name:         "mixed-case key",
			md:           metadata.MD{httpreq.LokiDisablePipelineWrappersHeader: {"true"}},
			expectedResp: "true",
		},
		{
			name: "nil metadata",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), tt.md)
			ctx = extractHTTPHeadersFromGRPCRequest(ctx)
			require.Equal(t, tt.expectedResp, httpreq.ExtractHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader))
		})
	}
}

func TestHTTPHeaderLowerHeaderName(t *testing.T) {
	require.Equal(t, strings.ToLower(httpreq.LokiDisablePipelineWrappersHeader), lowerDisablePipelineWrappersHeaderName)
}

func TestHTTPHeaderGRPCRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name string
		md   metadata.MD
	}{
		{name: "no outgoing metadata"},
		{name: "other outgoing keys", md: metadata.Pairs("x-foo", "bar")},
		{name: "existing outgoing key", md: metadata.Pairs(httpreq.LokiDisablePipelineWrappersHeader, "old")},
		{name: "existing mixed-case outgoing key", md: metadata.MD{httpreq.LokiDisablePipelineWrappersHeader: {"old"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := httpreq.InjectHeader(context.Background(), httpreq.LokiDisablePipelineWrappersHeader, "true")
			if tt.md != nil {
				ctx = metadata.NewOutgoingContext(ctx, tt.md)
			}

			out, _ := metadata.FromOutgoingContext(injectHTTPHeadersIntoGRPCRequest(ctx))
			require.Equal(t, []string{"true"}, out.Get(httpreq.LokiDisablePipelineWrappersHeader))
			if tt.md != nil && len(tt.md.Get("x-foo")) > 0 {
				require.Equal(t, []string{"bar"}, out.Get("x-foo"))
			}

			got := extractHTTPHeadersFromGRPCRequest(metadata.NewIncomingContext(context.Background(), out))
			require.Equal(t, "true", httpreq.ExtractHeader(got, httpreq.LokiDisablePipelineWrappersHeader))
		})
	}
}
