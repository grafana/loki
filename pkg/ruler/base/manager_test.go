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

func TestGetRulesNotBlockedBySlowUpdate(t *testing.T) {
	dir := t.TempDir()

	var managers []*mockRulesManager
	var managersMu sync.Mutex
	factoryFn := func(_ context.Context, _ string, _ *notifier.Manager, _ log.Logger, _ prometheus.Registerer) RulesManager {
		m := &mockRulesManager{done: make(chan struct{})}
		managersMu.Lock()
		managers = append(managers, m)
		managersMu.Unlock()
		return m
	}

	m, err := NewDefaultMultiTenantManager(Config{RulePath: dir}, factoryFn, nil, log.NewNopLogger(), ruleLimits{}, constants.Loki)
	require.NoError(t, err)

	const user = "testUser"
	userRules := map[string]rulespb.RuleGroupList{
		user: {
			&rulespb.RuleGroupDesc{
				Name:      "group1",
				Namespace: "ns",
				Interval:  1 * time.Minute,
				User:      user,
			},
		},
	}

	// Initial sync creates the manager with a fast Update.
	m.SyncRuleGroups(context.Background(), userRules)
	managersMu.Lock()
	require.Len(t, managers, 1)
	mgr := managers[0]
	managersMu.Unlock()

	test.Poll(t, 1*time.Second, true, func() interface{} {
		return mgr.running.Load()
	})

	// Force a rule-file change so the next sync calls Update again.
	userRules[user][0].Name = "group1-renamed"

	updateStarted := make(chan struct{})
	unblockUpdate := make(chan struct{})
	mgr.updateGate = func() {
		close(updateStarted)
		<-unblockUpdate
	}

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		m.SyncRuleGroups(context.Background(), userRules)
	}()

	select {
	case <-updateStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Update to start")
	}

	getDone := make(chan struct{})
	go func() {
		defer close(getDone)
		_ = m.GetRules(user)
	}()

	select {
	case <-getDone:
	case <-time.After(2 * time.Second):
		t.Fatal("GetRules blocked while SyncRuleGroups held Update open")
	}

	close(unblockUpdate)
	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SyncRuleGroups to finish")
	}

	m.Stop()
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
	running    atomic.Bool
	done       chan struct{}
	updateGate func()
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
	if m.updateGate != nil {
		m.updateGate()
	}
	return nil
}

func (m *mockRulesManager) RuleGroups() []*promRules.Group {
	return nil
}
