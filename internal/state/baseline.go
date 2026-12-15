package state

import (
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/billing"
)

// Baseline is what the bill said before the change, recorded so a later
// comparison has something to compare against.
//
// Four quantities are kept apart, because conflating them is how a tool claims
// savings it cannot support:
//
//   - allocation cost: what Burn's own model says the workload costs, from
//     requests and node prices. An estimate, always available.
//   - opportunity: what the plan says could be saved. An estimate about a
//     change that has not happened.
//   - observed cost: what the provider actually billed over a window. Not an
//     estimate, and often not available.
//   - realized saving: not represented here, because before the change there
//     is nothing to realize. ADR-004 refuses to call it verified even after.
//
// Nothing here recomputes a cost.
type Baseline struct {
	CapturedAt time.Time `json:"captured_at"`

	// Availability keeps "the bill was zero" apart from "there was no bill to
	// read", which a bare float cannot do.
	Availability Availability `json:"availability"`
	Reason       string       `json:"reason,omitempty"`

	// Provider is the billing source, empty when none was reached.
	Provider string `json:"provider,omitempty"`

	// Window is the period the observation covers, and Delay is how far behind
	// the present it necessarily sits.
	WindowStart    time.Time `json:"window_start,omitempty"`
	WindowEnd      time.Time `json:"window_end,omitempty"`
	DataDelayHours int       `json:"data_delay_hours,omitempty"`

	// Scope says what the figures are about. A cluster-wide reconciliation is not
	// a statement about one workload.
	Scope BaselineScope `json:"scope"`

	// Nil means not observed. Zero means observed to be zero: the distinction is
	// the point of the pointers.
	ObservedCost  *float64 `json:"observed_cost"`
	EstimatedCost *float64 `json:"estimated_cost"`

	// Completeness, carried verbatim so a later reader can judge the figures
	// rather than trust them.
	DaysQueried       int      `json:"days_queried,omitempty"`
	DaysFailed        int      `json:"days_failed,omitempty"`
	UnmatchedNodes    int      `json:"unmatched_nodes,omitempty"`
	UnmatchedCURItems int      `json:"unmatched_cur_items,omitempty"`
	MissingColumns    []string `json:"missing_columns,omitempty"`

	// CostBasis and DiscountNote are the reconciliation's own statements about
	// what the figures mean. Copying them keeps the pricing assumption with the
	// number.
	CostBasis    string `json:"cost_basis,omitempty"`
	DiscountNote string `json:"discount_note,omitempty"`

	// EvidenceID is the content address of the reconciliation record this was
	// taken from, so the baseline can be traced back to what Burn read.
	EvidenceID string `json:"evidence_id,omitempty"`
}

type Availability string

const (
	// AvailabilityObserved means the provider was read and the window is whole.
	AvailabilityObserved Availability = "observed"
	// AvailabilityPartial means the provider was read and something is missing:
	// failed days, unmatched items, absent columns. The figures are present and
	// must not be treated as complete.
	AvailabilityPartial Availability = "partial"
	// AvailabilityUnavailable means no billing evidence was reached at all.
	// There are no figures, and that is not a cost of zero.
	AvailabilityUnavailable Availability = "unavailable"
)

// BaselineScope records what the observation covers. Burn reconciles a
// cluster, not a workload.
type BaselineScope struct {
	Cluster   bool   `json:"cluster"`
	Namespace string `json:"namespace,omitempty"`
	Workload  string `json:"workload,omitempty"`
	Kind      string `json:"kind,omitempty"`
}

// UnavailableBaseline records that no billing evidence was reached. It is a
// positive statement: a run with no baseline and a run whose baseline says
// "unavailable" differ, and only the second says anyone looked.
func UnavailableBaseline(at time.Time, scope BaselineScope, reason string) *Baseline {
	return &Baseline{
		CapturedAt:   at.UTC(),
		Availability: AvailabilityUnavailable,
		Reason:       reason,
		Scope:        scope,
	}
}

// BaselineFrom records what a reconciliation observed. It copies; it does not
// recompute. Every figure already passed through billing's own validated
// arithmetic, and a second implementation here would be a second answer.
func BaselineFrom(rep *billing.ReconciliationReport, provider string, delayHours int,
	scope BaselineScope, evidenceID string, at time.Time) (*Baseline, error) {

	if rep == nil {
		return nil, fmt.Errorf("baseline needs a reconciliation report")
	}

	observed := rep.TotalActualCost
	estimated := rep.TotalEstimatedCost

	b := &Baseline{
		CapturedAt:        at.UTC(),
		Availability:      AvailabilityObserved,
		Provider:          provider,
		WindowStart:       rep.PeriodStart.UTC(),
		WindowEnd:         rep.PeriodEnd.UTC(),
		DataDelayHours:    delayHours,
		Scope:             scope,
		ObservedCost:      &observed,
		EstimatedCost:     &estimated,
		DaysQueried:       rep.DaysQueried,
		DaysFailed:        rep.DaysFailed,
		UnmatchedNodes:    rep.UnmatchedNodes,
		UnmatchedCURItems: rep.UnmatchedCURItems,
		MissingColumns:    rep.MissingCURColumns,
		CostBasis:         rep.CostBasis,
		DiscountNote:      rep.DiscountNote,
		EvidenceID:        evidenceID,
	}

	// The conditions the roadmap's outcome table calls inconclusive. They do not
	// withhold the figures; they say the figures are not the whole window.
	if reason := b.incompleteness(); reason != "" {
		b.Availability = AvailabilityPartial
		b.Reason = reason
	}
	return b, nil
}

func (b *Baseline) incompleteness() string {
	switch {
	case b.DaysFailed > 0:
		return fmt.Sprintf("%d of %d days could not be queried", b.DaysFailed, b.DaysQueried)
	case b.DaysQueried == 0:
		return "no days were queried"
	case len(b.MissingColumns) > 0:
		return fmt.Sprintf("%d billing columns were absent", len(b.MissingColumns))
	case b.UnmatchedNodes > 0:
		return fmt.Sprintf("%d nodes did not match a billing line", b.UnmatchedNodes)
	case b.UnmatchedCURItems > 0:
		return fmt.Sprintf("%d billing lines matched no node", b.UnmatchedCURItems)
	}
	return ""
}

// Observed reports whether the baseline carries a figure at all. Reading
// ObservedCost without it gives a nil pointer, which is the intended shape.
func (b *Baseline) Observed() bool {
	return b != nil && b.ObservedCost != nil
}

// Complete reports whether the window was whole. Partial figures are real
// observations and are not complete ones.
func (b *Baseline) Complete() bool {
	return b != nil && b.Availability == AvailabilityObserved
}

func (b *Baseline) validate() error {
	if b == nil {
		return nil
	}
	switch b.Availability {
	case AvailabilityObserved, AvailabilityPartial:
		if b.ObservedCost == nil {
			return fmt.Errorf("baseline says %s but carries no observed cost", b.Availability)
		}
		if b.WindowEnd.Before(b.WindowStart) {
			return fmt.Errorf("baseline window ends before it starts")
		}
	case AvailabilityUnavailable:
		if b.ObservedCost != nil {
			return fmt.Errorf("baseline says unavailable but carries a cost")
		}
	default:
		return fmt.Errorf("unknown baseline availability %q", b.Availability)
	}
	if !b.Scope.Cluster && b.Scope.Namespace == "" {
		return fmt.Errorf("baseline needs a scope")
	}
	return nil
}
