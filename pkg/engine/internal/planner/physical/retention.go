package physical

import (
	"errors"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
)

// MinRetentionPeriod is the shortest retention period that a Retention task
// applies. A shorter period is more likely a typo than a choice, and it makes
// the task delete almost every ToC of the tenant.
const MinRetentionPeriod = 24 * time.Hour

// maxRetentionClockSkew is how far the clock of the planner can run ahead of
// the clock of the worker before the worker rejects a Retention task.
const maxRetentionClockSkew = time.Hour

// Retention is a plan node that finds the ToCs of one tenant whose windows
// hold no data that the tenant retains. It deletes them if Delete is true.
type Retention struct {
	NodeID ulid.ULID

	// Tenant selects the ToCs to delete. It must be a valid tenant ID. The
	// task does not touch ToCs of other tenants.
	Tenant string

	// Cutoff is the start of the time range that the tenant retains. The task
	// deletes the ToC of a window only if the window ends at or before
	// Cutoff. It must not be the zero time. [Retention.Validate] gives the
	// latest cutoff that a task accepts.
	Cutoff time.Time

	// Delete makes the task delete the expired ToCs. If Delete is false, the
	// task only logs a summary of them.
	Delete bool
}

// ID implements the Node interface.
func (n *Retention) ID() ulid.ULID { return n.NodeID }

// Type implements the Node interface.
func (*Retention) Type() NodeType { return NodeTypeRetention }

// Validate returns an error if n has no tenant or no cutoff, or if its cutoff
// is less than MinRetentionPeriod minus maxRetentionClockSkew before now.
//
// The cutoff check uses the clock of the caller, so a planner clock that runs
// ahead, or a corrupt plan, cannot delete the ToCs of recent windows. It
// allows the planner clock to run up to maxRetentionClockSkew ahead.
func (n *Retention) Validate(now time.Time) error {
	switch {
	case n.Tenant == "":
		return errors.New("malformed plan: empty tenant")
	case n.Cutoff.IsZero():
		return errors.New("malformed plan: no cutoff")
	}
	if latest := now.Add(-MinRetentionPeriod + maxRetentionClockSkew); n.Cutoff.After(latest) {
		return fmt.Errorf("malformed plan: cutoff %s is after the latest allowed cutoff %s", n.Cutoff.UTC().Format(time.RFC3339), latest.UTC().Format(time.RFC3339))
	}
	return nil
}
