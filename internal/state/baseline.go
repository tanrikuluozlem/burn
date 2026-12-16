package state

import (
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/billing"
)

// Baseline is what the bill said before the change.
//
// Four quantities are kept apart, because conflating them is how a tool claims
// savings it cannot support:
//
//   - allocation cost: Burn's own model, from requests and node prices. An
//     estimate, always available.
//   - opportunity: what the plan says could be saved. An estimate about a
//     change that has not happened.
//   - observed cost: what the provider billed over a window. Not an estimate,
//     and often not available.
//   - realized saving: absent. Nothing is realized before the change, and no
//     post-change billing comparison is implemented.
//
// Nothing here recomputes a cost.
type Baseline struct {
	CapturedAt time.Time `json:"captured_at"`

	// Availability separates "the bill was zero" from "there was no bill to read".
	Availability Availability `json:"availability"`
	Reason       string       `json:"reason,omitempty"`

	// Provider is the billing source, empty when none was reached.
	Provider string `json:"provider,omitempty"`

	// Window is the period observed; Delay is how far behind the present it sits.
	WindowStart    time.Time `json:"window_start,omitempty"`
	WindowEnd      time.Time `json:"window_end,omitempty"`
	DataDelayHours int       `json:"data_delay_hours,omitempty"`

	// Scope says what the figures cover; a cluster reconciliation is not a
	// statement about one workload.
	Scope BaselineScope `json:"scope"`

	// Nil means not observed; zero means observed to be zero.
	ObservedCost  *float64 `json:"observed_cost"`
	EstimatedCost *float64 `json:"estimated_cost"`

	// Completeness, carried verbatim so a reader can judge the figures.
	DaysQueried       int      `json:"days_queried,omitempty"`
	DaysFailed        int      `json:"days_failed,omitempty"`
	UnmatchedNodes    int      `json:"unmatched_nodes,omitempty"`
	UnmatchedCURItems int      `json:"unmatched_cur_items,omitempty"`
	MissingColumns    []string `json:"missing_columns,omitempty"`

	// CostBasis and DiscountNote keep the reconciliation's own pricing assumption
	// with the number.
	CostBasis    string `json:"cost_basis,omitempty"`
	DiscountNote string `json:"discount_note,omitempty"`

	// EvidenceID is the content address of the reconciliation this came from.
	EvidenceID string `json:"evidence_id,omitempty"`
}

type Availability string

const (
	// AvailabilityObserved means the provider was read and the window is whole.
	AvailabilityObserved Availability = "observed"
	// AvailabilityPartial means the provider was read and something is missing —
	// failed days, unmatched items, absent columns. The figures are not complete.
	AvailabilityPartial Availability = "partial"
	// AvailabilityUnavailable means no billing evidence was reached. There are no
	// figures, which is not a cost of zero.
	AvailabilityUnavailable Availability = "unavailable"
)

// BaselineScope records what the observation covers; Burn reconciles a cluster,
// not a workload.
type BaselineScope struct {
	Cluster   bool   `json:"cluster"`
	Namespace string `json:"namespace,omitempty"`
	Workload  string `json:"workload,omitempty"`
	Kind      string `json:"kind,omitempty"`
}

// UnavailableBaseline is a positive record that no billing evidence was
// reached: only it establishes that anyone looked.
func UnavailableBaseline(at time.Time, scope BaselineScope, reason string) *Baseline {
	return &Baseline{
		CapturedAt:   at.UTC(),
		Availability: AvailabilityUnavailable,
		Reason:       reason,
		Scope:        scope,
	}
}

// BaselineFrom copies what a reconciliation observed; it never recomputes,
// because a second implementation would be a second answer.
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

	// These conditions make the window incomplete without withholding the figures.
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

// Observed reports whether the baseline carries a figure; ObservedCost is nil
// when it does not.
func (b *Baseline) Observed() bool {
	return b != nil && b.ObservedCost != nil
}

// Complete reports whether the window was whole; partial figures are real
// observations, not complete ones.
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
