package querier

import (
	"context"
	"sync"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util"
)

type sampleHashQueryClient struct {
	logproto.Querier_QuerySampleClient
	cancel   context.CancelFunc
	once     sync.Once
	closeErr error
}

func (c *sampleHashQueryClient) CloseSend() error {
	c.once.Do(func() {
		c.closeErr = c.Querier_QuerySampleClient.CloseSend()
		c.cancel()
	})
	return c.closeErr
}

func querySampleWithHash(ctx context.Context, client logproto.QuerierClient, req *logproto.SampleQueryRequest) (logproto.Querier_QuerySampleClient, error) {
	if util.SampleHashVersionFromContext(ctx) != util.SampleHashV2 {
		return client.QuerySample(util.SampleHashOutgoingContext(ctx), req)
	}
	rpcCtx, cancel := context.WithCancel(util.SampleHashOutgoingContext(ctx))
	stream, err := client.QuerySample(rpcCtx, req)
	if err != nil {
		cancel()
		return nil, err
	}
	wrapped := &sampleHashQueryClient{Querier_QuerySampleClient: stream, cancel: cancel}
	if util.SampleHashVersionFromContext(ctx) == util.SampleHashV2 {
		header, err := stream.Header()
		if err == nil {
			err = util.CheckSampleHashVersion(ctx, header)
		}
		if err != nil {
			_ = wrapped.CloseSend()
			return nil, err
		}
	}
	return wrapped, nil
}
