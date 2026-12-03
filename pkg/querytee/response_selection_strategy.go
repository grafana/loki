package querytee

import "fmt"

// Values of -proxy.response-selection-strategy.
const (
	responseStrategyPrimary   = "primary"
	responseStrategySecondary = "secondary"
	responseStrategyFastest   = "fastest"
)

var responseStrategies = []string{responseStrategyPrimary, responseStrategySecondary, responseStrategyFastest}

// ResponseSelectionStrategy picks the backend result whose response the proxy returns to the client.
type ResponseSelectionStrategy interface {
	// Pick returns the result to return to the client, or nil when it needs more results.
	//
	// The collected results are in order of arrival, with at most one result per backend. A strategy
	// other than the primary one needs a request that the secondary backend received.
	Pick(collected []*backendResult) *backendResult
}

// newResponseSelectionStrategy returns the strategy with the given name.
func newResponseSelectionStrategy(name string) (ResponseSelectionStrategy, error) {
	switch name {
	case responseStrategyPrimary:
		return primaryResponseStrategy{}, nil
	case responseStrategySecondary:
		return secondaryResponseStrategy{}, nil
	case responseStrategyFastest:
		return fastestResponseStrategy{}, nil
	default:
		return nil, fmt.Errorf("unknown response selection strategy %q", name)
	}
}

// primaryResponseStrategy picks the primary backend's result, whether it succeeded or failed.
type primaryResponseStrategy struct{}

func (primaryResponseStrategy) Pick(collected []*backendResult) *backendResult {
	return findResult(collected, (*ProxyBackend).isPrimary)
}

// secondaryResponseStrategy picks the secondary backend's result, whether it succeeded or failed.
// It never falls back to the primary backend's result.
type secondaryResponseStrategy struct{}

func (secondaryResponseStrategy) Pick(collected []*backendResult) *backendResult {
	return findResult(collected, (*ProxyBackend).isSecondary)
}

// fastestResponseStrategy picks the first success of the primary or the secondary backend, in
// order of arrival. When both failed, it picks the primary backend's failure. It picks nothing
// while a backend can still succeed.
type fastestResponseStrategy struct{}

func (fastestResponseStrategy) Pick(collected []*backendResult) *backendResult {
	var failed int
	for _, r := range collected {
		if !r.backend.isPrimary() && !r.backend.isSecondary() {
			continue
		}
		if r.err == nil {
			return r
		}
		failed++
	}

	if failed < 2 {
		return nil
	}
	return findResult(collected, (*ProxyBackend).isPrimary)
}

// findResult returns the first result whose backend matches, or nil.
func findResult(results []*backendResult, match func(*ProxyBackend) bool) *backendResult {
	for _, r := range results {
		if match(r.backend) {
			return r
		}
	}
	return nil
}
