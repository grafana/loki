package resolver

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

func TestRunOwnershipKey(t *testing.T) {
	t.Run("depends on the tenant and the path of an index object that is in no run", func(t *testing.T) {
		a := []metastore.IndexEntry{{Path: "index/a"}}
		b := []metastore.IndexEntry{{Path: "index/b"}}

		require.Equal(t, runOwnershipKey("t1", a), runOwnershipKey("t1", a))
		require.NotEqual(t, runOwnershipKey("t1", a), runOwnershipKey("t1", b))
		require.NotEqual(t, runOwnershipKey("t1", a), runOwnershipKey("t2", a))
	})

	t.Run("names a run by its ToC and its ID, so dropping index objects keeps the owner", func(t *testing.T) {
		full := []metastore.IndexEntry{
			{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7},
			{Path: "index/b", TableOfContentsPath: "tocs/1", RunID: 7},
		}
		pruned := full[1:]

		require.Equal(t, runOwnershipKey("t", full), runOwnershipKey("t", pruned))
	})

	t.Run("tells runs with the same ID in different ToCs apart", func(t *testing.T) {
		a := []metastore.IndexEntry{{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}}
		b := []metastore.IndexEntry{{Path: "index/a", TableOfContentsPath: "tocs/2", RunID: 7}}

		require.NotEqual(t, runOwnershipKey("t", a), runOwnershipKey("t", b))
	})
}

func TestOwnersRead(t *testing.T) {
	// newRing returns a running ring with one instance for each state. An instance is named by its
	// position, and its address is its name.
	newRing := func(t *testing.T, states ...ring.InstanceState) *ring.Ring {
		t.Helper()

		descs := make(map[string]ring.InstanceDesc, len(states))
		for i, state := range states {
			rnd := rand.New(rand.NewSource(int64(i)))
			tokens := make([]uint32, numTokens)
			for j := range tokens {
				tokens[j] = rnd.Uint32()
			}
			slices.Sort(tokens)

			id := fmt.Sprintf("resolver-%d", i)
			descs[id] = ring.InstanceDesc{
				Id:                  id,
				Addr:                id,
				State:               state,
				Timestamp:           time.Now().Unix(),
				RegisteredTimestamp: time.Now().Add(-10 * time.Minute).Unix(),
				Tokens:              tokens,
			}
		}

		kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
		t.Cleanup(func() { _ = closer.Close() })
		require.NoError(t, kvStore.CAS(t.Context(), "ring", func(any) (any, bool, error) {
			return &ring.Desc{Ingesters: descs}, true, nil
		}))

		r, err := ring.NewWithStoreClientAndStrategy(ring.Config{
			KVStore:           kv.Config{Mock: kvStore},
			HeartbeatTimeout:  time.Hour,
			ReplicationFactor: defaultReplicationFactor,
		}, "dataobj-resolver", "ring", kvStore, ring.NewIgnoreUnhealthyInstancesReplicationStrategy(), nil, log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), r))
		t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), r) })
		return r
	}
	ownersOf := func(t *testing.T, r *ring.Ring, key uint32) []string {
		t.Helper()

		bufDescs, bufHosts, bufZones := ring.MakeBuffersForGet()
		set, err := r.Get(key, ownersRead, bufDescs, bufHosts, bufZones)
		require.NoError(t, err)
		return set.GetAddresses()
	}

	t.Run("returns two instances for a run, and the same ones in the same order on every call", func(t *testing.T) {
		r := newRing(t, ring.ACTIVE, ring.ACTIVE, ring.ACTIVE)

		for key := uint32(0); key < 1<<30; key += 1 << 26 {
			owners := ownersOf(t, r, key)
			require.Len(t, owners, defaultReplicationFactor)
			require.NotEqual(t, owners[0], owners[1])
			require.Equal(t, owners, ownersOf(t, r, key))
		}
	})

	t.Run("returns only ACTIVE instances while another instance is JOINING or LEAVING", func(t *testing.T) {
		r := newRing(t, ring.ACTIVE, ring.ACTIVE, ring.JOINING, ring.LEAVING)

		for key := uint32(0); key < 1<<30; key += 1 << 26 {
			require.ElementsMatch(t, []string{"resolver-0", "resolver-1"}, ownersOf(t, r, key))
		}
	})
}
