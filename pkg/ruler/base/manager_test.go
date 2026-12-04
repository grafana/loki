package base

import (
	"context"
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

	requireClosedWithin(t, time.Second, updateStarted)

	// The fast tenant's rules can be read while the slow tenant updates.
	requireReturnsWithin(t, time.Second, func() { m.GetRules(fastUser) })
	// So can rules of a tenant that has no manager.
	requireReturnsWithin(t, time.Second, func() { m.GetRules("unknown") })

	close(unblock)
	requireClosedWithin(t, time.Second, syncDone)

	require.NotNil(t, getManager(m, slowUser))
	require.NotNil(t, getManager(m, fastUser))

	m.Stop()
}

func TestSyncRuleGroupsAfterStop(t *testing.T) {
	const user = "testUser"

	m, err := NewDefaultMultiTenantManager(Config{RulePath: t.TempDir()}, factory, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	m.Stop()

	// A sync after Stop must not create a new manager.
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

	// When set, Update closes updateStarted and then blocks until
	// unblockUpdate is closed.
	updateStarted chan struct{}
	unblockUpdate chan struct{}
}

func (m *mockRulesManager) Run() {
	m.running.Store(true)
	<-m.done
}

func (m *mockRulesManager) Stop() {
	m.running.Store(false)
	close(m.done)
}

func (m *mockRulesManager) Update(_ time.Duration, _ []string, _ labels.Labels, _ string, _ promRules.GroupEvalIterationFunc) error {
	if m.unblockUpdate != nil {
		close(m.updateStarted)
		<-m.unblockUpdate
	}
	return nil
}

func (m *mockRulesManager) RuleGroups() []*promRules.Group {
	return nil
}
