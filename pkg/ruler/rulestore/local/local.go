package local

import (
	"context"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	promRules "github.com/prometheus/prometheus/rules"

	"github.com/grafana/loki/v3/pkg/ruler/rulespb"
)

const (
	Name = "local"
)

type Config struct {
	Directory string `yaml:"directory"`
}

// RegisterFlags registers flags.
func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.StringVar(&cfg.Directory, prefix+"local.directory", "", "Directory to scan for rules")
}

// Client expects to load already existing rules located at:
//
//	cfg.Directory / userID / namespace
type Client struct {
	cfg    Config
	loader promRules.GroupLoader
	logger log.Logger

	// lastValid holds the rule groups of the last valid version of each rule file that this client loaded, by user and
	// namespace.
	lastValidMtx sync.Mutex
	lastValid    map[string]map[string]rulespb.RuleGroupList
}

// NewLocalRulesClient returns a rule store that reads rule files from the directory in cfg.
func NewLocalRulesClient(cfg Config, loader promRules.GroupLoader, logger log.Logger) (*Client, error) {
	if cfg.Directory == "" {
		return nil, errors.New("directory required for local rules config")
	}

	return &Client{
		cfg:       cfg,
		loader:    loader,
		logger:    logger,
		lastValid: map[string]map[string]rulespb.RuleGroupList{},
	}, nil
}

// ListAllUsers implements rules.RuleStore. It also forgets the last valid rules of users that no longer exist, because
// every rule sync lists the users first.
func (l *Client) ListAllUsers(_ context.Context) ([]string, error) {
	root := l.cfg.Directory
	dirEntries, err := os.ReadDir(root)
	if err != nil {
		return nil, errors.Wrapf(err, "unable to read dir %s", root)
	}

	var result []string
	for _, entry := range dirEntries {
		// After resolving link, entry.Name() may be different than user, so keep original name.
		user := entry.Name()

		// Skip dotfiles and dot-directories (e.g. Kubernetes ConfigMap
		// atomic-writer entries like "..data" or "..2022_*"). This runs
		// before symlink resolution so we never os.Stat a dangling
		// dot-symlink.
		if strings.HasPrefix(user, ".") {
			continue
		}

		var isDir bool

		if entry.Type()&os.ModeSymlink != 0 {
			// os.ReadDir only returns result of LStat. Calling Stat resolves symlink.
			fi, err := os.Stat(filepath.Join(root, entry.Name()))
			if err != nil {
				return nil, err
			}

			isDir = fi.IsDir()
		} else {
			isDir = entry.IsDir()
		}

		if isDir {
			result = append(result, user)
		}
	}

	l.lastValidMtx.Lock()
	defer l.lastValidMtx.Unlock()
	maps.DeleteFunc(l.lastValid, func(user string, _ map[string]rulespb.RuleGroupList) bool {
		return !slices.Contains(result, user)
	})

	return result, nil
}

// ListAllRuleGroups implements rules.RuleStore. This method also loads the rules.
func (l *Client) ListAllRuleGroups(ctx context.Context) (map[string]rulespb.RuleGroupList, error) {
	users, err := l.ListAllUsers(ctx)
	if err != nil {
		return nil, err
	}

	lists := make(map[string]rulespb.RuleGroupList)
	for _, user := range users {
		list, err := l.loadAllRulesGroupsForUser(ctx, user)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list rule groups for user %s", user)
		}

		lists[user] = list
	}

	return lists, nil
}

// ListRuleGroupsForUserAndNamespace implements rules.RuleStore. This method also loads the rules.
func (l *Client) ListRuleGroupsForUserAndNamespace(ctx context.Context, userID string, namespace string) (rulespb.RuleGroupList, error) {
	if namespace != "" {
		return l.loadAllRulesGroupsForUserAndNamespace(ctx, userID, namespace)
	}

	return l.loadAllRulesGroupsForUser(ctx, userID)
}

func (l *Client) LoadRuleGroups(_ context.Context, _ map[string]rulespb.RuleGroupList) error {
	// This Client already loads the rules in its List methods, there is nothing left to do here.
	return nil
}

// GetRuleGroup implements RuleStore
func (l *Client) GetRuleGroup(_ context.Context, _, _, _ string) (*rulespb.RuleGroupDesc, error) {
	return nil, errors.New("GetRuleGroup unsupported in rule local store")
}

// SetRuleGroup implements RuleStore
func (l *Client) SetRuleGroup(_ context.Context, _, _ string, _ *rulespb.RuleGroupDesc) error {
	return errors.New("SetRuleGroup unsupported in rule local store")
}

// DeleteRuleGroup implements RuleStore
func (l *Client) DeleteRuleGroup(_ context.Context, _, _ string, _ string) error {
	return errors.New("DeleteRuleGroup unsupported in rule local store")
}

// DeleteNamespace implements RulerStore
func (l *Client) DeleteNamespace(_ context.Context, _, _ string) error {
	return errors.New("DeleteNamespace unsupported in rule local store")
}

// loadAllRulesGroupsForUser loads all rule files of a user. A file that fails to load must not stop the other files and
// users, so its last valid version is used instead, or the file is skipped if there is none.
func (l *Client) loadAllRulesGroupsForUser(ctx context.Context, userID string) (rulespb.RuleGroupList, error) {
	var allLists rulespb.RuleGroupList

	l.lastValidMtx.Lock()
	defer l.lastValidMtx.Unlock()

	// Build a new map, so that files that no longer exist are forgotten.
	valid := map[string]rulespb.RuleGroupList{}

	root := filepath.Join(l.cfg.Directory, userID)
	dirEntries, err := os.ReadDir(root)
	if err != nil {
		return nil, errors.Wrapf(err, "unable to read rule dir %s", root)
	}

	for _, entry := range dirEntries {
		// After resolving link, entry.Name() may be different than namespace, so keep original name.
		namespace := entry.Name()

		// Skip dotfiles (e.g. vim ".alerts.yml.swp" swap files) and
		// dot-directories (Kubernetes ConfigMap atomic-writer entries like
		// "..data" or "..2022_*"). This runs before symlink resolution so
		// we never os.Stat a dangling dot-symlink.
		if strings.HasPrefix(namespace, ".") {
			continue
		}

		var isDir bool

		if entry.Type()&os.ModeSymlink != 0 {
			// os.ReadDir only returns result of LStat. Calling Stat resolves symlink.
			path := filepath.Join(root, entry.Name())
			fi, err := os.Stat(path)
			if err != nil {
				return nil, errors.Wrapf(err, "unable to stat rule file %s", path)
			}
			isDir = fi.IsDir()
		} else {
			isDir = entry.IsDir()
		}

		if isDir {
			continue
		}

		list, err := l.loadAllRulesGroupsForUserAndNamespace(ctx, userID, namespace)
		if err != nil {
			lastValid, ok := l.lastValid[userID][namespace]
			level.Error(l.logger).Log("msg", "failed to load rule file", "user", userID, "namespace", namespace, "using_last_valid_version", ok, "err", err)
			if !ok {
				continue
			}
			list = lastValid
		}
		valid[namespace] = list

		allLists = append(allLists, list...)
	}
	l.lastValid[userID] = valid

	return allLists, nil
}

func (l *Client) loadAllRulesGroupsForUserAndNamespace(_ context.Context, userID string, namespace string) (rulespb.RuleGroupList, error) {
	filename := filepath.Join(l.cfg.Directory, userID, namespace)

	rulegroups, allErrors := l.loader.Load(filename, true, model.UTF8Validation)
	if len(allErrors) > 0 {
		return nil, errors.Wrapf(allErrors[0], "error parsing %s", filename)
	}

	var list rulespb.RuleGroupList

	for _, group := range rulegroups.Groups {
		desc := rulespb.ToProto(userID, namespace, group)
		list = append(list, desc)
	}

	return list, nil
}
