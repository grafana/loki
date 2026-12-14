package labelaccess

import (
	"context"
	"fmt"

	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v4/pkg/labelaccess/types"

	//"github.com/grafana/backend-enterprise-libs/enterprise/admin/types"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v4/pkg/storage"
	"github.com/grafana/loki/v4/pkg/util"
	util_log "github.com/grafana/loki/v4/pkg/util/log"
)

// WrapStore wraps a store so that the label names and values it serves are
// restricted to the streams allowed by the LBAC label policies present in the
// request context.
func WrapStore(wrapped storage.Store) storage.Store {
	w := StoreWrapper{
		Store: wrapped,
	}

	return &w
}

type StoreWrapper struct {
	storage.Store
}

func (w *StoreWrapper) LabelValuesForMetricName(ctx context.Context, orgID string, from, through model.Time, metricName string, labelName string, matchers ...*labels.Matcher) ([]string, error) {
	return queryPerPolicy(ctx, orgID, matchers, func(matchers []*labels.Matcher) ([]string, error) {
		return w.Store.LabelValuesForMetricName(ctx, orgID, from, through, metricName, labelName, matchers...)
	})
}

func (w *StoreWrapper) LabelNamesForMetricName(ctx context.Context, orgID string, from, through model.Time, metricName string, matchers ...*labels.Matcher) ([]string, error) {
	return queryPerPolicy(ctx, orgID, matchers, func(matchers []*labels.Matcher) ([]string, error) {
		return w.Store.LabelNamesForMetricName(ctx, orgID, from, through, metricName, matchers...)
	})
}

// queryPerPolicy runs a query per label policy and merges the results:
//   - Extracts the LBAC label policies applying to a request from the request context.
//   - If there aren't any, runs the query as normal with the request's matchers.
//   - Otherwise, runs a query for each policy, with the request's matchers and
//     policy's matchers.
//   - Merges the results, so that the output is anything that matches the
//     request's matchers and at least one of the policies.
func queryPerPolicy(ctx context.Context, orgID string, matchers []*labels.Matcher, query func([]*labels.Matcher) ([]string, error)) ([]string, error) {
	_ = level.Debug(util_log.Logger).Log("msg", "using store wrapper")
	instancePolicyMap, err := ExtractLabelMatchersContext(ctx)
	if err != nil {
		if err == errNoMatcherSource {
			// No lbac header, so run the query unfiltered
			return query(matchers)
		}
		_ = level.Debug(util_log.Logger).Log("msg", "unable to find instance policy map in context", "err", err)
		return nil, err
	}

	policies, exist := instancePolicyMap[orgID]
	if !exist {
		return query(matchers)
	}

	var result util.UniqueStrings
	for _, p := range policies {
		policyMatchers := make([]*labels.Matcher, len(p.Selector))
		for i, lm := range p.Selector {
			matcher, err := types.LabelMatcherToPromLabel(lm)
			policyMatchers[i] = matcher
			if err != nil {
				// This shouldn't happen: fail closed rather than query with a partial policy
				return nil, fmt.Errorf("converting label policy matcher: %w", err)
			}
		}
		policyMatchers = excludeInternalStreams(append(policyMatchers, matchers...))
		_ = level.Debug(util_log.Logger).Log("msg", "querying store with label policy", "org_id", orgID, "matchers", len(policyMatchers))

		values, err := query(policyMatchers)
		if err != nil {
			return nil, err
		}
		_ = level.Debug(util_log.Logger).Log("msg", "queried store with label policy", "org_id", orgID, "results", len(values))
		result.Add(values...)
	}

	return result.Strings(), nil
}
