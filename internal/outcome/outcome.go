// Package outcome reports what happened to a run, as two separate reports:
// operational progress and financial knowledge. A merged pull request and a
// healthy rollout say nothing about a bill.
//
// There is no "verified" financial state: Burn does not read the bill after a
// change, so a saving is never more than an estimate against an observed
// baseline.
package outcome

import (
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// Operational is how far the change got. The names are the lifecycle's own,
// so the report cannot drift from the record it describes.
type Operational string

const (
	OpRecorded     Operational = "recorded"
	OpApproved     Operational = "approved"
	OpDispatched   Operational = "dispatched"
	OpMerged       Operational = "merged"
	OpDeploying    Operational = "deploying"
	OpDeployed     Operational = "deployed"
	OpRollingBack  Operational = "rolling_back"
	OpRolledBack   Operational = "rolled_back"
	OpAbandoned    Operational = "abandoned"
	OpInconclusive Operational = "inconclusive"
)

// Financial is the approved set, and only that set. There is deliberately no
// "verified" value.
type Financial string

const (
	// FinEstimated means the plan was validated, every figure traceable, and
	// the change deployed and healthy. It is not a realization claim.
	FinEstimated Financial = "estimated"
	// FinInconclusive means something is missing: billing evidence, a whole
	// window, a finished rollout, an identifiable object.
	FinInconclusive Financial = "inconclusive"
	// FinRegressed is reserved for a post-change comparison that shows cost
	// rose. Nothing here can produce it.
	FinRegressed Financial = "regressed"
)

// Each field is set by one piece of evidence: a proposal is not a merge, a
// merge is not a cluster change, a healthy workload is not a saving, and an
// estimated saving is not money off a bill.
type Facts struct {
	// Proposed: a pull request carrying this run's change exists.
	Proposed bool
	// Merged: that request was merged into the base branch, read from the
	// run's own transitions.
	Merged bool
	// MergeObserved: a reconciliation saw that request merged, at a moment the
	// record carries. Distinct from Merged because a recorded transition is an
	// assertion and an observation is evidence with an instant.
	MergeObserved bool
	// ChangeObserved: the intended workload's spec carries this operation's
	// values, confirmed against its uid, generation and container.
	ChangeObserved bool
	Healthy        bool
	// SavingsEstimated: the plan's figures were validated against evidence
	// and a complete pre-change billing window was recorded.
	SavingsEstimated bool
	// SavingsVerified is always false: comparing the bill after the change is
	// not implemented, and the state is refused rather than deferred.
	SavingsVerified bool
}

type Report struct {
	RunID string
	At    time.Time

	Operational Operational
	OpReason    string

	Financial    Financial
	FinReason    string
	BaselineNote string

	Facts Facts

	// PullRequestURL and RevertURL are identifiers, never credentials.
	PullRequestURL string
	RevertURL      string

	// Unattributed names a verification that was supplied and not used, with the
	// reason. Ignoring one silently would hide it.
	Unattributed string
}

// Describe builds the report from the run and, when taken, the rollout
// verification for this run's change. v may be nil. A verification about a
// different run, operation, object or container is named in Unattributed and
// otherwise ignored.
func Describe(r *state.Run, v *rollout.Verification, now time.Time) (*Report, error) {
	if r == nil {
		return nil, fmt.Errorf("no run to describe")
	}
	rep := &Report{RunID: r.ID, At: now.UTC()}
	if r.Operation != nil {
		rep.PullRequestURL = r.Operation.PRURL
	}
	if r.Rollback != nil {
		rep.RevertURL = r.Rollback.PRURL
	}

	v, rep.Unattributed = attributable(r, v)
	if rep.Unattributed == "" {
		if why := staleness(r, v, rep.At); why != "" {
			v, rep.Unattributed = nil, why
		}
	}
	rep.Facts = facts(r, v)
	rep.Operational, rep.OpReason = operational(r, v)
	rep.Financial, rep.FinReason, rep.BaselineNote = financial(r, rep.Facts)
	return rep, nil
}

// attributable returns the verification if it answers this run's own
// question, and otherwise nil plus the reason it does not.
func attributable(r *state.Run, v *rollout.Verification) (*rollout.Verification, string) {
	if v == nil {
		return nil, ""
	}
	if r.Operation == nil {
		return nil, "a rollout verification was supplied for a run that has dispatched nothing"
	}
	a := r.Operation.Authorized
	want := rollout.Expectation{RunID: r.ID, OperationDigest: a.Digest, Target: a.Target,
		Container: a.Container, Want: a.Expected}
	switch {
	case !v.FromVerify():
		// A fingerprint says which question was asked, not that a cluster was read.
		// This is the half establishing the answer came from Verify.
		return nil, "the verification did not come from observing a workload: it was assembled by a " +
			"caller, decoded, or otherwise produced without a reader"
	case !v.Answers(r.ID, a.Digest):
		return nil, fmt.Sprintf("the verification is about run %q operation %q, not run %s operation %s",
			v.RunID, v.OperationDigest, r.ID, a.Digest)
	case v.Target != a.Target:
		return nil, fmt.Sprintf("the verification is about %s (uid %s), not %s (uid %s)",
			v.Target, v.Target.UID, a.Target, a.Target.UID)
	case v.Container != a.Container:
		return nil, fmt.Sprintf("the verification is about container %q, not %q", v.Container, a.Container)
	case !v.Verifies(want):
		// Refuses a verification produced against different expected values, which
		// comparing names and digests cannot detect.
		return nil, "the verification was produced for a different question than this run's: it does " +
			"not carry the fingerprint of the change this record authorizes"
	}
	if err := v.Coherent(); err != nil {
		return nil, "the verification contradicts itself: " + err.Error()
	}
	if v.ObservedGeneration < v.Generation {
		return nil, fmt.Sprintf("the verification saw generation %d of %d, so the controller had not "+
			"acted on the spec it read", v.ObservedGeneration, v.Generation)
	}
	return v, ""
}

// mergeObservation is the authoritative evidence of delivery and when it was
// seen. A recorded pr_merged transition is an assertion; this is an observation.
func mergeObservation(r *state.Run) (*state.Observation, bool) {
	if r.Operation == nil {
		return nil, false
	}
	o := r.Operation.Observed
	switch {
	case o == nil:
		return nil, false
	case o.Finding != state.ObservedMerged:
		return nil, false
	case o.PRNumber != r.Operation.PRNumber || o.PRURL != r.Operation.PRURL:
		return nil, false
	case o.HeadCommit == "" || o.HeadCommit != r.Operation.CommitSHA:
		return nil, false
	case o.TakenAt.IsZero():
		return nil, false
	}
	return o, true
}

// facts reads each fact from the one thing that establishes it. Merged comes
// from recorded transitions, not the current phase: a run rolling back was
// still merged.
func facts(r *state.Run, v *rollout.Verification) Facts {
	var f Facts
	if r.Operation != nil && r.Operation.PRURL != "" {
		f.Proposed = true
	}
	f.Merged = reached(r, state.PhasePRMerged)
	merge, observed := mergeObservation(r)
	f.MergeObserved = observed

	// Used only if taken after delivery: a healthy workload seen before the merge
	// was running something else.
	if v != nil && observed && v.At.After(merge.TakenAt) {
		f.ChangeObserved = v.SpecMatches
		f.Healthy = v.Succeeded()
	}

	// An estimate requires the change delivered and observed in the intended
	// workload, healthy, priced against a complete window, and still running. A
	// rollback under way or finished means it is not.
	f.SavingsEstimated = f.Merged && f.MergeObserved && f.ChangeObserved && f.Healthy && inEffect(r) &&
		r.Baseline != nil && r.Baseline.Observed() && r.Baseline.Complete()
	// SavingsVerified stays false.
	return f
}

// staleness explains why an otherwise attributable verification is not
// evidence about the change being in effect now. Empty means it is.
func staleness(r *state.Run, v *rollout.Verification, now time.Time) string {
	if v == nil {
		return ""
	}
	merge, observed := mergeObservation(r)
	switch {
	case v.At.IsZero():
		return "the verification records no time it was taken, so nothing places it relative to the " +
			"change it is supposed to be observing"
	case v.At.After(now):
		return fmt.Sprintf("the verification is dated %s, which is in the future",
			v.At.Format(time.RFC3339))
	case !observed:
		return "no reconciliation has observed this run's own pull request merged, so there is no " +
			"instant at which the change is known to have been delivered and nothing to measure this " +
			"observation's freshness against"
	case !v.At.After(merge.TakenAt):
		return fmt.Sprintf("the verification was taken at %s, before the change was observed merged "+
			"at %s, so it observed the workload as it stood beforehand",
			v.At.Format(time.RFC3339), merge.TakenAt.Format(time.RFC3339))
	}
	return ""
}

func reached(r *state.Run, p state.Phase) bool {
	for _, t := range r.History {
		if t.To == p {
			return true
		}
	}
	return r.Phase == p
}

// inEffect reports whether this run's forward change is what the workload
// should be running now. A rollback under way or complete means it is not.
func inEffect(r *state.Run) bool {
	switch r.Phase {
	case state.PhaseRollingBack, state.PhaseRolledBack, state.PhaseAbandoned:
		return false
	}
	return r.Rollback == nil
}

func operational(r *state.Run, v *rollout.Verification) (Operational, string) {
	// A claimed operation is the one case the record cannot be trusted alone: a
	// remote mutation may have happened without its outcome being written down.
	if r.Operation.Claimed() {
		detail := "a dispatch was claimed and its outcome has not been confirmed"
		if r.Operation.Recovery != "" {
			detail += "; the dispatch recorded: " + r.Operation.Recovery
		}
		// An observation is reported as what it is: something a reconciliation
		// saw at a moment, not a confirmation.
		if o := r.Operation.Observed; o != nil {
			detail += fmt.Sprintf("; a reconciliation taken at %s found %s: %s",
				o.TakenAt.Format(time.RFC3339), o.Finding, o.Detail)
		}
		return OpInconclusive, detail
	}

	switch r.Phase {
	case state.PhaseRecorded:
		return OpRecorded, "a plan was recorded; nobody has approved it"
	case state.PhaseApproved:
		return OpApproved, "approved; nothing has been dispatched"
	case state.PhaseAbandoned:
		return OpAbandoned, "the run was abandoned"
	case state.PhaseRollingBack:
		return OpRollingBack, rollingBackReason(r)
	case state.PhaseRolledBack:
		return OpRolledBack, rolledBackReason(r)
	case state.PhasePRCreated:
		return OpDispatched, "a pull request is open; Burn does not merge its own"
	case state.PhasePRMerged:
		return OpMerged, "the pull request was merged; the cluster has not been observed since"
	}

	// Past the merge, only a verification bound to this run can say anything.
	if v == nil {
		return OpInconclusive, "no rollout verification for this run's change was taken"
	}
	switch v.Result {
	case rollout.ResultVerified:
		return OpDeployed, v.Reason
	case rollout.ResultSpecOnly, rollout.ResultPending:
		return OpDeploying, v.Reason
	case rollout.ResultContradicted:
		return OpInconclusive, "the workload contradicts this run's change: " + v.Reason
	case rollout.ResultUnsupported:
		return OpInconclusive, "this workload cannot be verified by observation: " + v.Reason
	}
	return OpInconclusive, "the rollout could not be established: " + v.Reason
}

// rollingBackReason distinguishes the rollback's proposal, merge and
// restoration stages.
func rollingBackReason(r *state.Run) string {
	if r.Rollback == nil {
		return "a rollback is under way"
	}
	switch r.Rollback.Status {
	case state.RollbackClaimed:
		return "a rollback was claimed and its revert request has not been confirmed"
	case state.RollbackProposed:
		return "a revert request is open at " + r.Rollback.PRURL +
			"; the rollback is complete when it is merged, restored and healthy"
	case state.RollbackMerged:
		return "the revert request at " + r.Rollback.PRURL +
			" was merged; the workload has not been observed carrying the restoration yet"
	case state.RollbackRestored:
		return "the workload carries the restored requests; the rollout has not reached its healthy state"
	}
	return "a rollback is under way"
}

func rolledBackReason(r *state.Run) string {
	if r.Rollback != nil && r.Rollback.PRURL != "" {
		return "the revert request at " + r.Rollback.PRURL +
			" was merged, the restoration was observed in the workload, and the rollout is healthy"
	}
	return "the run was rolled back"
}

// financial is deliberately pessimistic and reads the facts rather than
// re-deriving them. Every path that is not a change observed in the intended
// workload, healthy, over a whole billing window is inconclusive.
func financial(r *state.Run, f Facts) (Financial, string, string) {
	note := baselineNote(r)

	switch {
	case r.Baseline == nil:
		return FinInconclusive, "no baseline was captured, so there is nothing to compare against later", note
	case !r.Baseline.Observed():
		return FinInconclusive, "no billing evidence was reached before the change", note
	case !r.Baseline.Complete():
		return FinInconclusive, "the pre-change billing window is incomplete", note
	case !f.Merged:
		return FinInconclusive, "this run's change was never merged, so nothing was delivered to the " +
			"cluster to be in effect", note
	case !f.MergeObserved:
		return FinInconclusive, "this run's merge is recorded but has not been observed, so there is " +
			"no authoritative instant at which the change was delivered. Reconciling the pull request " +
			"establishes it; acquiring that evidence requires verification against the actual environment", note
	case !f.ChangeObserved:
		return FinInconclusive, "this run's change has not been observed in the intended workload", note
	case !f.Healthy:
		return FinInconclusive, "the change is in the workload and the rollout is not healthy", note
	case !inEffect(r):
		return FinInconclusive, "this run's change has been rolled back or abandoned, so the " +
			"opportunity it priced is no longer in effect, whatever an earlier observation showed", note
	}

	// Observed in the intended object, healthy, and a whole pre-change
	// window. That establishes the opportunity the plan priced is now in
	// effect, not that any money was saved.
	return FinEstimated,
		"this run's change is present in the intended workload and healthy, and a complete pre-change " +
			"billing window was recorded; this is an estimated opportunity now in effect, not a " +
			"realized saving, and no post-change bill has been compared",
		note
}

func baselineNote(r *state.Run) string {
	if r.Baseline == nil {
		return "no baseline"
	}
	b := r.Baseline
	switch {
	case !b.Observed():
		return fmt.Sprintf("baseline %s: %s", b.Availability, b.Reason)
	case !b.Complete():
		return fmt.Sprintf("baseline %s over %s to %s: %s", b.Availability,
			b.WindowStart.Format(time.DateOnly), b.WindowEnd.Format(time.DateOnly), b.Reason)
	}
	return fmt.Sprintf("baseline observed over %s to %s, basis %s",
		b.WindowStart.Format(time.DateOnly), b.WindowEnd.Format(time.DateOnly), b.CostBasis)
}
