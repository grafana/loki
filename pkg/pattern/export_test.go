package pattern

import (
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/stretchr/testify/mock"

	"github.com/grafana/loki/v3/pkg/pattern/aggregation"
	"github.com/grafana/loki/v3/pkg/pattern/drain"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

// NewTestInstance exposes an instance to the external pattern_test package,
// which can import pkg/labelaccess without an import cycle.
func NewTestInstance(chunkFilter chunk.RequestChunkFilterer) (*instance, error) { //nolint:revive // test-only export
	ingesterID := "test"
	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(ring.ReplicationSet{
			Instances: []ring.InstanceDesc{{Id: ingesterID, Addr: ingesterID}},
		}, nil)

	return newInstance(
		"test",
		log.NewNopLogger(),
		newIngesterMetrics(nil, "test"),
		drain.DefaultConfig(),
		&fakeLimits{},
		&ringOwner{ringClient: &fakeRingClient{ring: fakeRing}, ingesterID: ingesterID},
		nil,
		nil,
		aggregation.NewMetrics(nil),
		10*time.Second,
		0.99,
		chunkFilter,
	)
}
