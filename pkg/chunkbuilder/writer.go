package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

// A chunkWriter uploads encoded chunks.
type chunkWriter interface {
	PutChunks(ctx context.Context, chunks []chunk.Chunk) error
}

// A periodWriter uploads each chunk with the chunk client of every schema
// period that it overlaps, as the ingesters' store puts a chunk in each. The
// builder finalizes a chunk before an entry of another period, but encoding
// rounds its through up to the millisecond, which can be the start of the
// next period, whose index tables then hold the chunk too.
type periodWriter struct {
	// starts holds the start of each period in ascending order, and clients
	// the client of each.
	starts  []model.Time
	clients []client.Client
}

// newPeriodWriter returns a writer with the client of each schema period, by
// the start of the period. Every period needs a client.
func newPeriodWriter(schemaCfg config.SchemaConfig, clients map[config.DayTime]client.Client) (*periodWriter, error) {
	if len(schemaCfg.Configs) == 0 {
		return nil, errors.New("the schema config has no periods")
	}
	periods := append([]config.PeriodConfig(nil), schemaCfg.Configs...)
	sort.Slice(periods, func(i, j int) bool { return periods[i].From.Before(periods[j].From) })

	w := &periodWriter{}
	for _, p := range periods {
		c, ok := clients[p.From]
		if !ok {
			return nil, fmt.Errorf("no chunk client for the schema period from %s", p.From)
		}
		w.starts = append(w.starts, p.From.Time)
		w.clients = append(w.clients, c)
	}
	return w, nil
}

// clientFor returns the client of the period that holds from.
func (w *periodWriter) clientFor(from model.Time) (int, error) {
	// The first period that starts after from, minus one, holds it.
	i := sort.Search(len(w.starts), func(i int) bool { return w.starts[i] > from }) - 1
	if i < 0 {
		return 0, fmt.Errorf("no schema period holds the chunk from %s", from.Time().UTC())
	}
	return i, nil
}

// PutChunks implements chunkWriter. It uploads the chunks in order, each with
// the client of every period from the one that holds its from to the last
// that starts at or before its through, as the ingesters' store does.
func (w *periodWriter) PutChunks(ctx context.Context, chunks []chunk.Chunk) error {
	for i := range chunks {
		first, err := w.clientFor(chunks[i].From)
		if err != nil {
			return err
		}
		through := max(chunks[i].Through, chunks[i].From)
		last := sort.Search(len(w.starts), func(j int) bool { return w.starts[j] > through }) - 1
		for k := first; k <= last; k++ {
			if err := w.clients[k].PutChunks(ctx, chunks[i:i+1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// stop stops the client of every period.
func (w *periodWriter) stop() {
	for _, c := range w.clients {
		c.Stop()
	}
}
