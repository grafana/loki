package util

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestSampleIdentityVersions(t *testing.T) {
	for _, labels := range []string{`{job="test"}`, strings.Repeat("labels", 200)} {
		for _, line := range []string{"", "error", strings.Repeat("line", 1000)} {
			legacy := NewSampleHasher(context.Background())
			require.Equal(t, xxhash.Sum64String(labels+":"+line), legacy.Hash(labels, []byte(line)))
			v2 := NewSampleHasher(WithSampleHashVersion(context.Background(), SampleHashV2))
			require.Equal(t, v2.Hash(labels, []byte(line)), v2.HashFromBodyHash(labels, xxhash.Sum64String(line)))
			require.NotEqual(t, legacy.Hash(labels, []byte(line)), v2.Hash(labels, []byte(line)))
		}
	}
}

func TestSampleHashRPCNegotiation(t *testing.T) {
	base := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("tenant", "test"))
	v2 := SampleHashOutgoingContext(WithSampleHashVersion(base, SampleHashV2))
	md, _ := metadata.FromOutgoingContext(v2)
	require.Equal(t, []string{"2"}, md.Get(SampleHashVersionHeader))
	require.Equal(t, []string{"test"}, md.Get("tenant"))
	original, _ := metadata.FromOutgoingContext(base)
	require.Empty(t, original.Get(SampleHashVersionHeader))
	var ack metadata.MD
	server, err := AcceptSampleHashVersion(metadata.NewIncomingContext(context.Background(), md), func(h metadata.MD) error { ack = h; return nil })
	require.NoError(t, err)
	require.Equal(t, SampleHashV2, SampleHashVersionFromContext(server))
	require.NoError(t, CheckSampleHashVersion(v2, ack))
	require.ErrorIs(t, CheckSampleHashVersion(v2, nil), ErrSampleHashVersionUnsupported)
	retry := SampleHashOutgoingContext(WithSampleHashVersion(v2, SampleHashLegacy))
	retryMD, _ := metadata.FromOutgoingContext(retry)
	require.Empty(t, retryMD.Get(SampleHashVersionHeader))
	legacy, err := AcceptSampleHashVersion(metadata.NewIncomingContext(context.Background(), retryMD), func(metadata.MD) error { t.Fatal("legacy must not negotiate"); return nil })
	require.NoError(t, err)
	require.Equal(t, SampleHashLegacy, SampleHashVersionFromContext(legacy))
	for _, values := range [][]string{{"1"}, {"3"}, {"2", "2"}} {
		_, err := AcceptSampleHashVersion(metadata.NewIncomingContext(context.Background(), metadata.MD{SampleHashVersionHeader: values}), func(metadata.MD) error { return nil })
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	want := errors.New("send failed")
	_, err = AcceptSampleHashVersion(metadata.NewIncomingContext(context.Background(), md), func(metadata.MD) error { return want })
	require.ErrorIs(t, err, want)
}
