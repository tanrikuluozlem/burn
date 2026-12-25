package execute

import (
	"context"
	"fmt"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// Withdrawing closes an optimization's unmerged pull request and ends the run.
// Nothing in the repository changes, and the branch and closed request remain
// as the audit trail. A merged request is never withdrawn: that is the
// rollback lifecycle, which carries its own decision and restoration evidence.

// WithdrawPreflight is the eligibility gate. The destination and the request's
// identity come from the persisted record; a caller supplies neither.
type WithdrawPreflight struct {
	Run *state.Run
}

// Check answers whether this run's request may be closed.
func (p WithdrawPreflight) Check() error {
	r := p.Run
	switch {
	case r == nil:
		return fmt.Errorf("%w: no run", ErrNotEligible)
	case r.Operation == nil:
		return fmt.Errorf("%w: run %s dispatched nothing to withdraw", ErrNotEligible, r.ID)
	case r.Operation.Status == state.OperationClaimed:
		return fmt.Errorf("%w: run %s holds a claim with no confirmed pull request; reconcile it "+
			"before deciding what to withdraw", ErrNotEligible, r.ID)
	case r.Rollback != nil || r.RollbackApproval != nil:
		return fmt.Errorf("%w: run %s is already authorized for rollback, so its change reached the "+
			"base branch; closing a request does not undo that", ErrNotEligible, r.ID)
	case !withdrawablePhase(r.Phase):
		return fmt.Errorf("%w: run %s is %q; only a run whose request is open may be withdrawn",
			ErrNotEligible, r.ID, r.Phase)
	case r.Operation.PRNumber <= 0 || r.Operation.PRURL == "":
		return fmt.Errorf("%w: run %s records no pull request to close", ErrNotEligible, r.ID)
	case r.Operation.CommitSHA == "":
		return fmt.Errorf("%w: run %s records no commit, so the request cannot be identified by the "+
			"head it was authorized at", ErrNotEligible, r.ID)
	case r.Operation.Authorized.ClaimID == "":
		return fmt.Errorf("%w: run %s records no claim to act under", ErrNotEligible, r.ID)
	}
	return nil
}

// withdrawablePhase allows only an open request, plus abandoned so an
// interrupted withdrawal can finish. Anything past a merge is the rollback's.
func withdrawablePhase(p state.Phase) bool {
	return p == state.PhasePRCreated || p == state.PhaseAbandoned
}

// Withdraw closes the run's own pull request. Eligibility comes from a
// read-only reconciliation, not the record alone. Idempotent.
func Withdraw(ctx context.Context, pr Provider, store state.Store, runID string, now Clock) (*state.OperationRecord, error) {
	if pr == nil {
		return nil, fmt.Errorf("%w: withdrawal needs a git host", ErrNotEligible)
	}
	if now == nil {
		return nil, fmt.Errorf("%w: withdrawal needs a clock", ErrNotEligible)
	}
	run, err := store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Operation != nil && run.Operation.Status == state.OperationWithdrawn {
		return run.Operation, nil // already withdrawn; nothing to send
	}
	if err := (WithdrawPreflight{Run: run}).Check(); err != nil {
		return nil, err
	}

	// Established read-only before any decision to mutate.
	seen, err := Reconcile(ctx, pr, store, runID, now)
	if err != nil {
		return nil, fmt.Errorf("establish what exists remotely: %w", err)
	}
	if err := eligibleToClose(run, seen); err != nil {
		return nil, err
	}

	// Observing is itself a write, so the run may have moved meanwhile.
	run, err = store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("reload run: %w", err)
	}
	if run.Operation != nil && run.Operation.Status == state.OperationWithdrawn {
		return run.Operation, nil
	}
	if err := (WithdrawPreflight{Run: run}).Check(); err != nil {
		return nil, err
	}
	a := run.Operation.Authorized
	claimID := a.ClaimID
	if err := identityOnRecord(run, seen); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotEligible, err)
	}

	// withdrawing is persisted before the request is sent, so it does not
	// establish that one was, and a crashed attempt is indistinguishable from
	// a live one. No second close is sent: a closed request finishes the
	// withdrawal, an open one refuses.
	resuming := run.Operation.Status == state.OperationWithdrawing
	byBurn := seen.Finding != FindingClosedUnmerged

	switch {
	case resuming && byBurn:
		return nil, fmt.Errorf("%w: run %s is %q and its request is still open, so an earlier close "+
			"either failed or is in flight. Burn will not send a second one. Reconcile the run: once "+
			"the request is observed closed this completes, and if it stays open an operator decides "+
			"what follows", ErrNotEligible, runID, state.OperationWithdrawing)

	case byBurn:
		// Durable before the request is sent, so a second process cannot send
		// one too, and eligibility is re-tested here so nothing that moved
		// since the gate can be stepped past.
		if _, err := store.UpdateOwned(runID, claimID, func(r *state.Run) error {
			if r.Operation.Status != state.OperationDispatched {
				return fmt.Errorf("%w: run %s is %q, not %q; another withdrawal holds it",
					ErrNotEligible, runID, r.Operation.Status, state.OperationDispatched)
			}
			if err := (WithdrawPreflight{Run: r}).Check(); err != nil {
				return err
			}
			r.Operation.Status = state.OperationWithdrawing
			return nil
		}); err != nil {
			return nil, err
		}

		closed, sent, err := pr.ClosePullRequest(ctx, forwardDestination(a).source(),
			PullRequestIdentity{
				Number:  run.Operation.PRNumber,
				URL:     run.Operation.PRURL,
				Head:    a.Head,
				HeadSHA: run.Operation.CommitSHA,
			})
		if err != nil {
			// A failed request is not evidence that nothing changed: the close
			// may have been applied and the response lost.
			return nil, classify(err, state.StepClosed, store, runID, claimID)
		}
		if err := closedAsAuthorized(run, closed); err != nil {
			note(store, runID, claimID, "close returned an unusable response: "+err.Error())
			return nil, fmt.Errorf("%w: %v", ErrAmbiguousOutcome, err)
		}
		// Already closed at the provider's read, so no mutation was issued.
		byBurn = sent
	}

	out, err := store.UpdateOwned(runID, claimID, func(r *state.Run) error {
		if r.Operation == nil {
			return fmt.Errorf("%w: the operation went away", ErrNotEligible)
		}
		if r.Operation.Status == state.OperationWithdrawn {
			return nil // another attempt recorded it first
		}
		// The step is evidence of who acted, so it is recorded only when a
		// close was issued.
		var note string
		switch {
		case byBurn:
			r.Operation.Completed = append(r.Operation.Completed, state.StepClosed)
			note = "withdrawn: a close was sent and the pull request is confirmed closed"
		case resuming:
			// Which attempt closed it is not established, so neither is claimed.
			note = "withdrawn: a close was in flight and the pull request is closed"
		default:
			note = "withdrawn: the pull request was already closed by somebody else"
		}
		r.Operation.Status = state.OperationWithdrawn
		if r.Phase != state.PhaseAbandoned {
			return r.To(state.PhaseAbandoned, now(), note)
		}
		return nil
	})
	if err != nil {
		note(store, runID, claimID, "the pull request was closed and recording it failed: "+err.Error())
		return nil, fmt.Errorf("%w: record the closure: %v", ErrAmbiguousOutcome, err)
	}
	return out.Operation, nil
}

// eligibleToClose refuses everything a reconciliation did not establish as
// this operation's own open request.
func eligibleToClose(run *state.Run, seen *Reconciliation) error {
	switch seen.Finding {
	case FindingVerified:
		return nil
	case FindingClosedUnmerged:
		return nil // already closed; the withdrawal is recorded, nothing is sent
	case FindingMerged:
		return fmt.Errorf("%w: run %s's request was merged, so the change is in the base branch; "+
			"undo it with a rollback: %s", ErrNotEligible, run.ID, seen.Detail)
	case FindingForeign:
		return fmt.Errorf("%w: what is at run %s's destination is not this operation's: %s",
			ErrNotEligible, run.ID, seen.Detail)
	case FindingConflicting:
		return fmt.Errorf("%w: run %s's remote artifacts do not carry this operation's change, so "+
			"closing the request would act on something else: %s", ErrNotEligible, run.ID, seen.Detail)
	case FindingNoArtifact:
		return fmt.Errorf("%w: nothing observable remains for run %s, so there is no request to "+
			"close: %s", ErrNotEligible, run.ID, seen.Detail)
	default:
		return fmt.Errorf("%w: what exists at run %s's destination could not be established, and a "+
			"withdrawal does not act on an unanswered question: %s",
			ErrAmbiguousOutcome, run.ID, seen.Detail)
	}
}

// identityOnRecord checks the persisted identity is complete and matches the
// request the reconciliation saw, before anything is sent.
func identityOnRecord(run *state.Run, seen *Reconciliation) error {
	a, op := run.Operation.Authorized, run.Operation
	switch {
	case a.RepoURL == "" || a.Base == "" || a.Path == "" || a.Head == "":
		return fmt.Errorf("the authorization does not name a complete destination "+
			"(repo %q, base %q, path %q, head %q)", a.RepoURL, a.Base, a.Path, a.Head)
	case op.PRNumber <= 0 || op.PRURL == "":
		return fmt.Errorf("the record does not name the request it opened")
	case op.CommitSHA == "":
		return fmt.Errorf("the record names no commit to identify the request by")
	}
	// Reconcile already refuses a foreign request; this refuses a record and a
	// reading that disagree, which is a different fault.
	got := seen.PR
	if got == nil {
		return fmt.Errorf("the reconciliation established no request to close")
	}
	return sameRequest(got, a, &op.Progress, "the request now at the destination")
}

// closedAsAuthorized refuses a response that does not describe this run's own
// request, now closed and unmerged.
func closedAsAuthorized(run *state.Run, got *PullRequest) error {
	if got == nil {
		return fmt.Errorf("the provider returned no request")
	}
	if err := sameRequest(got, run.Operation.Authorized, &run.Operation.Progress,
		"the close response"); err != nil {
		return err
	}
	switch {
	case got.Merged:
		return fmt.Errorf("request %d reports merged after a close", got.Number)
	case !got.Closed:
		return fmt.Errorf("request %d is not closed after a close", got.Number)
	}
	return nil
}

// sameRequest refuses anything that is not this run's own request. Every field
// is required: an absent one is not evidence of agreement.
func sameRequest(got *PullRequest, a state.AuthorizedOperation, op *state.Progress, what string) error {
	switch {
	case got.Number != op.PRNumber:
		return fmt.Errorf("%s describes request %d, not %d", what, got.Number, op.PRNumber)
	case got.URL == "":
		return fmt.Errorf("%s names no url for request %d", what, got.Number)
	case got.URL != op.PRURL:
		return fmt.Errorf("%s is at %q, not the recorded %q", what, got.URL, op.PRURL)
	case got.Head == "":
		return fmt.Errorf("%s names no head branch for request %d", what, got.Number)
	case got.Head != a.Head:
		return fmt.Errorf("%s is from %q, not %q", what, got.Head, a.Head)
	case got.Base == "":
		return fmt.Errorf("%s names no base branch for request %d", what, got.Number)
	case got.Base != a.Base:
		return fmt.Errorf("%s targets %q, not %q", what, got.Base, a.Base)
	case got.HeadSHA == "":
		return fmt.Errorf("%s names no head commit for request %d", what, got.Number)
	case got.HeadSHA != op.CommitSHA:
		return fmt.Errorf("%s is at %s, not the authorized %s", what, got.HeadSHA, op.CommitSHA)
	case got.RepoURL == "":
		return fmt.Errorf("%s names no repository for request %d", what, got.Number)
	case got.RepoURL != a.RepoURL:
		return fmt.Errorf("%s is in %q, not %q", what, got.RepoURL, a.RepoURL)
	}
	return nil
}
