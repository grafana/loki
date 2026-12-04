package base

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/notifier"
	promRules "github.com/prometheus/prometheus/rules"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/ruler/rulespb"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/test"
)

func TestSyncRuleGroups(t *testing.T) {
	dir := t.TempDir()

	m, err := NewDefaultMultiTenantManager(Config{RulePath: dir}, factory, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	const user = "testUser"

	userRules := map[string]rulespb.RuleGroupList{
		user: {
			&rulespb.RuleGroupDesc{
				Name:      "group1",
				Namespace: "ns",
				Interval:  1 * time.Minute,
				User:      user,
				Limit:     10,
			},
		},
	}
	m.SyncRuleGroups(context.Background(), userRules)

	mgr := getManager(m, user)
	require.NotNil(t, mgr)

	test.Poll(t, 1*time.Second, true, func() interface{} {
		return mgr.(*mockRulesManager).running.Load()
	})

	// Verify that user rule groups are now cached locally.
	{
		users, err := m.mapper.users()
		require.NoError(t, err)
		require.Equal(t, []string{user}, users)
	}

	// Passing empty map / nil stops all managers.
	m.SyncRuleGroups(context.Background(), nil)
	require.Nil(t, getManager(m, user))

	// Make sure old manager was stopped.
	test.Poll(t, 1*time.Second, false, func() interface{} {
		return mgr.(*mockRulesManager).running.Load()
	})

	// Verify that local rule groups were removed.
	{
		users, err := m.mapper.users()
		require.NoError(t, err)
		require.Equal(t, []string(nil), users)
	}

	// Resync same rules as before. Previously this didn't restart the manager.
	m.SyncRuleGroups(context.Background(), userRules)

	newMgr := getManager(m, user)
	require.NotNil(t, newMgr)
	require.True(t, mgr != newMgr)

	test.Poll(t, 1*time.Second, true, func() interface{} {
		return newMgr.(*mockRulesManager).running.Load()
	})

	// Verify that user rule groups are cached locally again.
	{
		users, err := m.mapper.users()
		require.NoError(t, err)
		require.Equal(t, []string{user}, users)
	}

	m.Stop()

	test.Poll(t, 1*time.Second, false, func() interface{} {
		return newMgr.(*mockRulesManager).running.Load()
	})
}

// TestGetRulesDoesNotWaitForOtherTenantsUpdate checks that a slow Update for
// one tenant doesn't block GetRules for other tenants on the same ruler.
func TestGetRulesDoesNotWaitForOtherTenantsUpdate(t *testing.T) {
	const (
		slowUser = "slow"
		fastUser = "fast"
	)

	// The slow tenant's Update blocks until unblock is closed, like a rule
	// group that can't stop while it restores alert state.
	updateStarted := make(chan struct{})
	unblock := make(chan struct{})
	blockingFactory := func(_ context.Context, userID string, _ *notifier.Manager, _ log.Logger, _ prometheus.Registerer) RulesManager {
		mgr := &mockRulesManager{done: make(chan struct{})}
		if userID == slowUser {
			mgr.updateStarted = updateStarted
			mgr.unblockUpdate = unblock
		}
		return mgr
	}

	m, err := NewDefaultMultiTenantManager(Config{RulePath: t.TempDir()}, blockingFactory, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	// Sync the fast tenant first, so its manager exists before the slow
	// tenant's Update starts.
	m.SyncRuleGroups(context.Background(), map[string]rulespb.RuleGroupList{
		fastUser: testRuleGroups(fastUser),
	})

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		m.SyncRuleGroups(context.Background(), map[string]rulespb.RuleGroupList{
			fastUser: testRuleGroups(fastUser),
			slowUser: testRuleGroups(slowUser),
		})
	}()

	select {
	case <-updateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow tenant's Update didn't start")
	}

	// The fast tenant's rules can be read while the slow tenant updates.
	requireReturnsWithin(t, time.Second, func() { m.GetRules(fastUser) })
	// So can rules of a tenant that has no manager.
	requireReturnsWithin(t, time.Second, func() { m.GetRules("unknown") })

	// The slow tenant's own GetRules still waits, because RuleGroups takes
	// the tenant manager's lock, which Update holds. This is expected.
	slowGetRulesDone := make(chan struct{})
	go func() {
		defer close(slowGetRulesDone)
		m.GetRules(slowUser)
	}()
	select {
	case <-slowGetRulesDone:
		t.Fatal("GetRules for the slow tenant returned while its Update was running")
	case <-time.After(100 * time.Millisecond):
	}

	close(unblock)
	requireClosedWithin(t, 5*time.Second, slowGetRulesDone)
	requireClosedWithin(t, 5*time.Second, syncDone)

	require.NotNil(t, getManager(m, slowUser))
	require.NotNil(t, getManager(m, fastUser))

	m.Stop()
}

// TestStopDuringSyncStopsManagersOnce checks that a sync that is running when
// Stop is called doesn't stop a manager that Stop is already stopping.
func TestStopDuringSyncStopsManagersOnce(t *testing.T) {
	const (
		removedUser = "removed"
		slowUser    = "slow"
	)

	updateStarted := make(chan struct{})
	unblock := make(chan struct{})
	blockingFactory := func(_ context.Context, userID string, _ *notifier.Manager, _ log.Logger, _ prometheus.Registerer) RulesManager {
		mgr := &mockRulesManager{done: make(chan struct{})}
		if userID == slowUser {
			mgr.updateStarted = updateStarted
			mgr.unblockUpdate = unblock
		}
		return mgr
	}

	m, err := NewDefaultMultiTenantManager(Config{RulePath: t.TempDir()}, blockingFactory, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	m.SyncRuleGroups(context.Background(), map[string]rulespb.RuleGroupList{
		removedUser: testRuleGroups(removedUser),
	})
	removed := getManager(m, removedUser).(*mockRulesManager)

	// This sync drops removedUser, but blocks in the slow tenant's Update
	// before it gets to that.
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		m.SyncRuleGroups(context.Background(), map[string]rulespb.RuleGroupList{
			slowUser: testRuleGroups(slowUser),
		})
	}()
	requireClosedWithin(t, 5*time.Second, updateStarted)

	// Stop stops removedUser's manager while the sync is still running.
	m.Stop()
	require.Equal(t, int32(1), removed.stopCalls.Load())

	close(unblock)
	requireClosedWithin(t, 5*time.Second, syncDone)

	require.Never(t, func() bool { return removed.stopCalls.Load() > 1 }, 200*time.Millisecond, 10*time.Millisecond)
	require.Nil(t, getManager(m, removedUser))
	require.Nil(t, getManager(m, slowUser))
}

func TestSyncRuleGroupsAfterStop(t *testing.T) {
	const user = "testUser"

	m, err := NewDefaultMultiTenantManager(Config{RulePath: t.TempDir()}, factory, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	m.Stop()

	// A sync after Stop must not create, and leak, a new manager.
	m.SyncRuleGroups(context.Background(), map[string]rulespb.RuleGroupList{
		user: testRuleGroups(user),
	})
	require.Nil(t, getManager(m, user))
	require.Nil(t, m.GetRules(user))

	users, err := m.mapper.users()
	require.NoError(t, err)
	require.Empty(t, users)
}

func testRuleGroups(user string) rulespb.RuleGroupList {
	return rulespb.RuleGroupList{
		&rulespb.RuleGroupDesc{
			Name:      "group1",
			Namespace: "ns",
			Interval:  1 * time.Minute,
			User:      user,
		},
	}
}

func requireReturnsWithin(t *testing.T, timeout time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	requireClosedWithin(t, timeout, done)
}

func requireClosedWithin(t *testing.T, timeout time.Duration, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("didn't return within %s", timeout)
	}
}

func getManager(m *DefaultMultiTenantManager, user string) RulesManager {
	m.userManagerMtx.Lock()
	defer m.userManagerMtx.Unlock()

	return m.userManagers[user]
}

func factory(_ context.Context, _ string, _ *notifier.Manager, _ log.Logger, _ prometheus.Registerer) RulesManager {
	return &mockRulesManager{done: make(chan struct{})}
}

type mockRulesManager struct {
	running atomic.Bool
	done    chan struct{}

	// mtx mimics the Prometheus rules manager lock: Update holds it, and
	// RuleGroups takes it for reading.
	mtx sync.RWMutex
	// When set, Update closes updateStarted and then blocks until
	// unblockUpdate is closed.
	updateStarted chan struct{}
	unblockUpdate chan struct{}

	stopCalls atomic.Int32
	stopOnce  sync.Once
}

func (m *mockRulesManager) Run() {
	m.running.Store(true)
	<-m.done
}

func (m *mockRulesManager) Stop() {
	m.stopCalls.Inc()
	m.running.Store(false)
	// Prometheus's Manager.Stop panics when called twice, tests detect that
	// through stopCalls instead.
	m.stopOnce.Do(func() { close(m.done) })
}

func (m *mockRulesManager) Update(_ time.Duration, _ []string, _ labels.Labels, _ string, _ promRules.GroupEvalIterationFunc) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if m.unblockUpdate != nil {
		close(m.updateStarted)
		<-m.unblockUpdate
	}
	return nil
}

func (m *mockRulesManager) RuleGroups() []*promRules.Group {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	return nil
}
