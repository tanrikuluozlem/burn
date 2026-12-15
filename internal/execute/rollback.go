package execute

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/patch"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// ErrNotAuthorized means no operator decision covers this rollback. It is a
// separate sentinel because it is a separate answer: a run can be ready to be
// undone and still have nobody's permission to undo it.
var ErrNotAuthorized = fmt.Errorf("%w: no rollback authorization", ErrNotEligible)

// RollbackOperation is the concrete external action a rollback approval
// authorises: put these recorded values back, undoing exactly that forward
// operation.
//
// It carries no patch. A rollback is the forward operation's own immutable
// record of what the source held before it wrote, so there is nothing for a
// model or an operator to author.
type RollbackOperation struct {
	Source    gitops.Source
	Target    state.TargetRef
	Container string
	// Forward is state.AuthorizedOperation.Digest for the operation being
	// undone. Undoing one change to a workload is not authorisation to undo
	// another.
	Forward string
	// Restore is the change in the same direction as any other: From is what
	// the source holds now, To is what goes back.
	Restore state.ResourceDelta
}

// Digest is a stable identifier for the rollback. The leading domain tag
// keeps it out of the forward operation's space, so a forward approval can
// never authorise a rollback by accident.
func (o RollbackOperation) Digest() string {
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s\n", len(s), s) }
	write("burn.rollback.v1")
	for _, part := range []string{
		o.Source.RepoURL, o.Source.Branch, o.Source.Path,
		o.Target.Kind, o.Target.Namespace, o.Target.Name, o.Target.UID,
		o.Container, o.Forward,
	} {
		write(part)
	}
	fmt.Fprintf(h, "%d:\n", len(o.Restore.Changed))
	for _, c := range o.Restore.Changed {
		write(c)
	}
	for _, v := range []state.ResourceValue{
		o.Restore.CPUFrom, o.Restore.CPUTo, o.Restore.MemFrom, o.Restore.MemTo,
	} {
		fmt.Fprintf(h, "%t:%d:%s\n", v.Present, len(v.Quantity), v.Quantity)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RollbackBranchName is the head branch for a run's rollback, a sibling of
// the forward branch rather than a child. Git uses the filesystem for ref
// storage, so refs/heads/burn/<id> and refs/heads/burn/<id>/revert cannot both
// exist; burn/revert/<id> has no such conflict, because a run id is a
// 64-character hash and can never be the literal "revert".
func RollbackBranchName(runID string) string { return "burn/revert/" + runID }

// UndoOf builds the rollback that reverses a run's forward operation, so the
// inversion is written once rather than swapped by hand at every call site.
func UndoOf(r *state.Run) (RollbackOperation, error) {
	if r == nil || r.Operation == nil {
		return RollbackOperation{}, fmt.Errorf("%w: no operation to undo", ErrNotEligible)
	}
	a := r.Operation.Authorized
	return RollbackOperation{
		Source:    gitops.Source{RepoURL: a.RepoURL, Branch: a.Base, Path: a.Path},
		Target:    a.Target,
		Container: a.Container,
		Forward:   a.Digest,
		Restore: state.ResourceDelta{
			Changed: append([]string(nil), a.Expected.Changed...),
			CPUFrom: a.Expected.CPUTo, CPUTo: a.Expected.CPUFrom,
			MemFrom: a.Expected.MemTo, MemTo: a.Expected.MemFrom,
		},
	}, nil
}

// RollbackPreflight re-checks every precondition for undoing a change,
// immediately before the rollback is dispatched. It is a separate gate from
// Preflight because it asks a separate question, needing its own operator
// decision, policy evaluation and expiry.
type RollbackPreflight struct {
	Run       *state.Run
	Policy    policy.Config
	Subject   policy.Subject
	Current   state.TargetRef
	Mapping   *gitops.Resolution
	Operation RollbackOperation
	Now       time.Time
}

func (p RollbackPreflight) checkAgainst(r *state.Run, now time.Time) error {
	g := p
	g.Run = r
	g.Now = now
	return g.Check()
}

// Check answers whether this run may produce a rollback's external side
// effect. Every clause is a refusal by default.
func (p RollbackPreflight) Check() error {
	r := p.Run
	switch {
	case r == nil:
		return fmt.Errorf("%w: no run", ErrNotEligible)
	case r.Plan == nil:
		return fmt.Errorf("%w: run %s carries no plan", ErrNotEligible, r.ID)
	case r.Operation == nil:
		return fmt.Errorf("%w: run %s has no operation to undo", ErrNotEligible, r.ID)
	case r.Operation.Status != state.OperationDispatched:
		return fmt.Errorf("%w: run %s's operation is %q, not %q; there is no confirmed dispatch to undo, "+
			"and reconciling it is what comes first", ErrNotEligible, r.ID, r.Operation.Status,
			state.OperationDispatched)
	case r.Rollback != nil:
		return fmt.Errorf("%w: run %s already has a rollback (%s); reconcile it rather than starting another",
			ErrNotEligible, r.ID, r.Rollback.Status)
	case !state.CanTransition(r.Phase, state.PhaseRollingBack):
		return fmt.Errorf("%w: run %s is %q, from which a rollback cannot start",
			ErrNotEligible, r.ID, r.Phase)
	case len(r.PreState) != 1:
		return fmt.Errorf("%w: %s has %d containers; execution is single-container only",
			patch.ErrAmbiguousContainer, r.Target, len(r.PreState))
	}

	// Identity is the UID and only the UID. The resource version is
	// deliberately not compared against the one the run was built at: a
	// successful forward rollout moves it, so requiring it to be unchanged
	// would make a rollback impossible in exactly the case it is for.
	if !r.Target.SameObject(p.Current) {
		return fmt.Errorf("%w: %s is no longer the object the change was written against; it was "+
			"replaced (uid %s is now %s)", ErrNotEligible, r.Target, r.Target.UID, p.Current.UID)
	}
	if err := p.Current.Validate(); err != nil {
		return fmt.Errorf("%w: the workload snapshot this rollback is prepared against is incomplete: %v",
			ErrNotEligible, err)
	}
	// Concurrency protection is moved rather than removed: the rollback is
	// bound to the snapshot it was prepared against, and Rollback re-checks
	// that the snapshot has not moved between preparation and claim.
	if r.Rollback != nil && r.Rollback.Authorized.Prepared != p.Current {
		return fmt.Errorf("%w: this rollback was prepared against resource version %s and the caller "+
			"now holds %s", ErrNotEligible, r.Rollback.Authorized.Prepared.ResourceVersion,
			p.Current.ResourceVersion)
	}

	// EvaluateRollback judges the workload as it stands now — namespace,
	// kind, replicas, disruption budget, autoscaler — and does not consult
	// the plan. The forward plan's reduction cap is about reducing requests
	// and says nothing about putting them back.
	if d := policy.EvaluateRollback(p.Policy, p.Subject); !d.Allowed {
		return fmt.Errorf("%w: %s", ErrNotEligible, d.Error())
	}

	// The source holding the forward values is not proof that this operation
	// put them there: somebody could have written the same numbers by hand.
	// Delivery by this run is established by its own pull request having been
	// observed merged.
	if err := delivered(r); err != nil {
		return err
	}

	fwd := r.Operation.Authorized
	switch {
	case p.Mapping == nil:
		return fmt.Errorf("%w: run %s has no repository mapping", ErrNotEligible, r.ID)
	case p.Mapping.TargetUID != r.Target.UID:
		return fmt.Errorf("%w: the mapping was resolved for another object", ErrNotEligible)
	case p.Mapping.Source != p.Operation.Source:
		return fmt.Errorf("%w: the rollback names a different repository than the mapping", ErrNotEligible)
	case p.Operation.Source.RepoURL != fwd.RepoURL ||
		p.Operation.Source.Branch != fwd.Base ||
		p.Operation.Source.Path != fwd.Path:
		return fmt.Errorf("%w: the rollback would write %s on %s in %s but the operation wrote %s on %s in %s",
			ErrNotEligible, p.Operation.Source.Path, p.Operation.Source.Branch, p.Operation.Source.RepoURL,
			fwd.Path, fwd.Base, fwd.RepoURL)
	case p.Operation.Forward != fwd.Digest:
		return fmt.Errorf("%w: the rollback undoes operation %s but the run holds %s",
			ErrNotEligible, p.Operation.Forward, fwd.Digest)
	case p.Operation.Target != r.Target:
		return fmt.Errorf("%w: the rollback targets %s but the run is about %s",
			ErrNotEligible, p.Operation.Target, r.Target)
	case p.Operation.Container != fwd.Container:
		return fmt.Errorf("%w: the rollback names container %q but the operation changed %q",
			ErrNotEligible, p.Operation.Container, fwd.Container)
	}
	if err := reverses(p.Operation.Restore, fwd.Expected); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}

	// Authorization last, and this is the only place it is checked.
	return p.authorized(r)
}

// delivered refuses a rollback of a change nothing establishes this run made.
// It reads the persisted reconciliation of the forward request: a merged
// request from this run's own branch, at its own commit, is what attributes
// the values now in the source to this operation.
func delivered(r *state.Run) error {
	o := r.Operation.Observed
	switch {
	case o == nil:
		return fmt.Errorf("%w: nothing has reconciled run %s's own pull request, so there is no "+
			"evidence that the values now in the source were delivered by this operation rather than "+
			"written by somebody else. Reconcile the forward request first", ErrNotEligible, r.ID)
	case o.Finding != string(FindingMerged):
		return fmt.Errorf("%w: the last reconciliation of run %s's pull request found %q, not a merged "+
			"one, so this operation's change is not established as delivered: %s",
			ErrNotEligible, r.ID, o.Finding, o.Detail)
	case o.PRNumber != r.Operation.PRNumber || o.PRURL != r.Operation.PRURL:
		return fmt.Errorf("%w: the observation is about request %d at %s; this run opened %d at %s",
			ErrNotEligible, o.PRNumber, o.PRURL, r.Operation.PRNumber, r.Operation.PRURL)
	case o.HeadCommit == "" || o.HeadCommit != r.Operation.CommitSHA:
		return fmt.Errorf("%w: the observation is of commit %q; this run wrote %q",
			ErrNotEligible, o.HeadCommit, r.Operation.CommitSHA)
	}
	return nil
}

// authorized is the rule in one place: a rollback needs its own operator
// decision, and the forward one will not do.
func (p RollbackPreflight) authorized(r *state.Run) error {
	a := r.RollbackApproval
	switch {
	case a == nil:
		return fmt.Errorf("%w: run %s has no rollback approval. The approval that authorised the change "+
			"does not authorise undoing it: undoing is a second mutation, decided separately, against "+
			"policy as it stands now", ErrNotAuthorized, r.ID)
	case a == r.Approval:
		return fmt.Errorf("%w: run %s's rollback approval is the forward approval itself", ErrNotAuthorized, r.ID)
	case a.OperationDigest != "" && a.OperationDigest == r.Operation.Authorized.Digest:
		return fmt.Errorf("%w: run %s's rollback approval is bound to the FORWARD operation; "+
			"an approval to make a change is not an approval to undo it", ErrNotAuthorized, r.ID)
	}
	if err := a.Authorizes(r.Plan, p.Current.UID, p.Operation.Digest(), p.Now); err != nil {
		return fmt.Errorf("%w: %v", ErrNotAuthorized, err)
	}
	return nil
}

// reverses checks that the restoration is the forward change turned around:
// the same resources, writing back what the operation recorded was there.
func reverses(back, fwd state.ResourceDelta) error {
	if len(back.Changed) != len(fwd.Changed) {
		return fmt.Errorf("the rollback restores %v but the operation changed %v", back.Changed, fwd.Changed)
	}
	for i := range fwd.Changed {
		if back.Changed[i] != fwd.Changed[i] {
			return fmt.Errorf("the rollback restores %v but the operation changed %v", back.Changed, fwd.Changed)
		}
	}
	for _, name := range fwd.Changed {
		if restoreTo(back, name) != restoreFrom(fwd, name) {
			return fmt.Errorf("the rollback would write %s for %s but the operation recorded %s there before it",
				restoreTo(back, name), name, restoreFrom(fwd, name))
		}
		if restoreFrom(back, name) != restoreTo(fwd, name) {
			return fmt.Errorf("the rollback expects to find %s for %s but the operation wrote %s",
				restoreFrom(back, name), name, restoreTo(fwd, name))
		}
	}
	return nil
}

// Rollback restores the authorized values and opens a pull request for them.
//
// It is the forward dispatch's shape: the authorization gate runs against the
// authoritative record and again inside the claim, the whole change is
// validated before anything remote is touched, and every completed step is
// written down before the next is attempted. What differs is what is
// authorized — a second approval, digest and branch, and values from the
// forward operation's own record rather than from a plan.
//
// It does not merge, close the forward request, resume, retry or adopt.
func Rollback(ctx context.Context, pr Provider, store state.Store, pf RollbackPreflight, now Clock) (*state.RollbackRecord, error) {
	if now == nil {
		return nil, fmt.Errorf("%w: a rollback needs a clock", ErrNotEligible)
	}
	if pf.Run == nil || pf.Run.ID == "" {
		return nil, fmt.Errorf("%w: no run", ErrNotEligible)
	}

	run, err := store.Load(pf.Run.ID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if err := pf.checkAgainst(run, now()); err != nil {
		return nil, err
	}

	// The revert branch gets the same gate the forward branch gets, against
	// its own name: a rollback runs when something has already gone wrong,
	// which is the worst moment to accept a weaker guarantee.
	if err := pr.RequireWriterIsolation(ctx, pf.Operation.Source, RollbackBranchName(run.ID)); err != nil {
		return nil, err
	}

	// The source as it stands now, not as the forward operation found it.
	file, err := pr.ReadFile(ctx, pf.Operation.Source)
	if err != nil {
		return nil, fmt.Errorf("%w: read manifest: %v", ErrAmbiguousOutcome, err)
	}
	if file == nil || file.CommitSHA == "" || file.BlobSHA == "" {
		return nil, fmt.Errorf("%w: the provider returned a manifest without a commit or blob identity",
			ErrAmbiguousOutcome)
	}

	restored, err := ApplyRestore(file.Content, pf.Operation)
	if err != nil {
		return nil, err
	}

	claimID, err := state.NewClaimID()
	if err != nil {
		return nil, err
	}
	head := RollbackBranchName(run.ID)
	content := sha256.Sum256(restored)

	claimed, err := store.ClaimRollback(run.ID, func(r *state.Run) (state.AuthorizedRollback, error) {
		at := now()
		if err := pf.checkAgainst(r, at); err != nil {
			return state.AuthorizedRollback{}, err
		}
		return state.AuthorizedRollback{
			Digest:         pf.Operation.Digest(),
			Forward:        r.Operation.Authorized.Digest,
			ForwardClaimID: r.Operation.Authorized.ClaimID,
			PlanHash:       r.PlanHash,
			RepoURL:        pf.Operation.Source.RepoURL,
			Base:           pf.Operation.Source.Branch,
			Path:           pf.Operation.Source.Path,
			Head:           head,
			Target:         r.Target,
			Prepared:       pf.Current,
			Container:      pf.Operation.Container,
			BaseCommit:     file.CommitSHA,
			BlobSHA:        file.BlobSHA,
			ContentSHA256:  hex.EncodeToString(content[:]),
			Restore:        pf.Operation.Restore,
			ClaimID:        claimID,
			ClaimedAt:      at,
			Attempt:        1,
		}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the rollback intent was not persisted, so nothing was sent: %w",
			ErrNotEligible, err)
	}
	auth := claimed.Rollback.Authorized

	if err := pr.CreateBranch(ctx, pf.Operation.Source, auth.Head, auth.BaseCommit); err != nil {
		return nil, classifyRollback(err, "create revert branch", store, run.ID, claimID)
	}
	if _, err := store.UpdateRollbackOwned(run.ID, claimID, completedRollback(state.StepBranch, nil)); err != nil {
		return nil, fmt.Errorf("%w: %s was created at %s and that could not be recorded, so nothing "+
			"further was sent: %v", ErrAmbiguousOutcome, auth.Head, auth.BaseCommit, err)
	}

	// The rollback's own base commit, not the forward operation's: this
	// branch was created from the source as the rollback read it, a later
	// commit than the one the forward change was built on.
	commit, err := pr.WriteFile(ctx, pf.Operation.Source, auth.Head, revertMessage(run), restored,
		auth.BlobSHA, auth.BaseCommit)
	if err != nil {
		return nil, classifyRollback(err, "write restored manifest", store, run.ID, claimID)
	}
	if commit == "" {
		noteRollback(store, run.ID, claimID, "the restoring write was accepted and returned no commit identity")
		return nil, fmt.Errorf("%w: write restored manifest: the provider accepted the write without "+
			"returning a commit identity, so what is on %s cannot be named", ErrAmbiguousOutcome, auth.Head)
	}
	if _, err := store.UpdateRollbackOwned(run.ID, claimID, completedRollback(state.StepCommit, func(r *state.Run) {
		r.Rollback.CommitSHA = commit
	})); err != nil {
		return nil, fmt.Errorf("%w: commit %s was written to %s and that could not be recorded, so no "+
			"revert request was opened: %v", ErrAmbiguousOutcome, commit, auth.Head, err)
	}

	if err := verifyProposal(ctx, pr, revertDestination(auth), commit); err != nil {
		noteRollback(store, run.ID, claimID, "the restoring commit was not proposed for review: "+err.Error())
		return nil, fmt.Errorf("%w: verify restoring commit: %v; %s is at %s and no revert request "+
			"was opened", ErrAmbiguousOutcome, err, auth.Head, commit)
	}

	opened, err := pr.OpenPullRequest(ctx, pf.Operation.Source, auth.Head, revertTitle(run), revertBody(run, auth))
	if err != nil {
		return nil, classifyRollback(err, "open revert request", store, run.ID, claimID)
	}
	if err := usableRevert(opened, auth, commit); err != nil {
		noteRollback(store, run.ID, claimID, "the revert request response could not be trusted: "+err.Error())
		return nil, fmt.Errorf("%w: open revert request: %v", ErrAmbiguousOutcome, err)
	}

	final, err := store.UpdateRollbackOwned(run.ID, claimID, func(r *state.Run) error {
		r.Rollback.Status = state.RollbackProposed
		r.Rollback.Completed = append(r.Rollback.Completed, state.StepPullRequest)
		r.Rollback.PRNumber = opened.Number
		r.Rollback.PRURL = opened.URL
		r.Rollback.Recovery = ""
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the revert request exists at %s but the run could not be updated: %v",
			ErrAmbiguousOutcome, opened.URL, err)
	}
	return final.Rollback, nil
}

func usableRevert(p *PullRequest, auth state.AuthorizedRollback, commit string) error {
	return checkOpened(p, revertDestination(auth), commit)
}

func classifyRollback(err error, step string, store state.Store, runID, claimID string) error {
	kind := classOf(err)
	noteRollback(store, runID, claimID, fmt.Sprintf("%s failed at %s: %v", kind, step, err))
	return fmt.Errorf("%w: %s: %v", kind, step, err)
}

func noteRollback(store state.Store, runID, claimID, text string) {
	store.UpdateRollbackOwned(runID, claimID, func(r *state.Run) error {
		r.Rollback.Recovery = text
		return nil
	})
}

func revertMessage(r *state.Run) string {
	return fmt.Sprintf("revert(burn): restore %s %s/%s requests\n\nUndoes Burn run %s. "+
		"Proposal only; applying it is a human decision.",
		r.Target.Kind, r.Target.Namespace, r.Target.Name, r.ID)
}

func revertTitle(r *state.Run) string {
	return fmt.Sprintf("Restore %s %s/%s requests", r.Target.Kind, r.Target.Namespace, r.Target.Name)
}

func revertBody(r *state.Run, auth state.AuthorizedRollback) string {
	return fmt.Sprintf("Burn run `%s`, rolling back operation `%s`.\n\n"+
		"Target: %s %s/%s (uid %s)\nContainer: %s\nBase commit: %s\n\n"+
		"This restores only the requests that operation changed (%v), to the values the manifest "+
		"held before it. Everything else in the file is untouched.\n\n"+
		"Burn does not merge its own pull requests.\n",
		r.ID, auth.Forward, r.Target.Kind, r.Target.Namespace, r.Target.Name, r.Target.UID,
		auth.Container, auth.BaseCommit, auth.Restore.Changed)
}

// Settle records one more fact about a rollback, and only one.
//
// A rollback moves claimed -> proposed -> merged -> restored -> complete, and
// each step is established separately: a merged revert request is not a
// restored workload.
//
// No evidence is accepted from the caller. The merge comes from the
// observation ReconcileRollback persisted; the restoration comes from
// rollout.Verify, which Settle calls itself against an expectation derived
// from the persisted authorization. The restoration must have been observed
// after the merge, carry this rollback's own expectation fingerprint, and not
// be dated in the future, and the whole decision is recomputed inside the
// store's settlement transaction.
//
// It is not an owner write: settling is a later act, on evidence about a world
// the owner no longer touches.
func Settle(ctx context.Context, store state.Store, runID string,
	reader rollout.Reader, now Clock) (*state.RollbackRecord, error) {

	if now == nil {
		return nil, fmt.Errorf("%w: settling needs a clock", ErrNotEligible)
	}
	run, err := store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Rollback == nil {
		return nil, fmt.Errorf("%w: run %s has no rollback to settle", ErrNotEligible, runID)
	}
	b := run.Rollback
	seen := state.OperationSeen{ClaimID: b.Authorized.ClaimID, Status: b.Status, Revision: b.Revision}

	// The workload is read once, and the same answer is used for the decision
	// and for the recomputation inside the transaction.
	var v *rollout.Verification
	if b.Status == state.RollbackMerged || b.Status == state.RollbackRestored {
		if reader == nil {
			return nil, fmt.Errorf("%w: settling a %q rollback needs a reader to observe the workload "+
				"with; there is no verification to supply instead", ErrNotEligible, b.Status)
		}
		want, err := RestorationExpectation(run)
		if err != nil {
			return nil, err
		}
		v, err = rollout.Verify(ctx, reader, want, func() time.Time { return now() })
		if err != nil {
			return nil, fmt.Errorf("verify the restoration: %w", err)
		}
	}

	step, err := nextStep(run, v, now())
	if err != nil {
		return nil, err
	}

	final, err := store.SettleRollback(runID, seen, func(r *state.Run) error {
		// The record may have moved between the read and the lock. Recomputing
		// the decision here is what makes the evidence rule part of the
		// transaction rather than something checked beforehand.
		again, err := nextStep(r, v, now())
		if err != nil {
			return err
		}
		if again.to != step.to {
			return fmt.Errorf("%w: the evidence supported %q when it was read and supports %q now",
				ErrNotEligible, step.to, again.to)
		}
		r.Rollback.Status = again.to
		if again.to == state.RollbackMerged {
			r.Rollback.MergedAt = again.takenAt.UTC()
		}
		r.Rollback.Evidence = append(r.Rollback.Evidence, state.SettlementEvidence{
			Status:     again.to,
			TakenAt:    again.takenAt.UTC(),
			RecordedAt: now().UTC(),
			Revision:   r.Rollback.Revision,
			Detail:     again.detail,
		})
		if again.to != state.RollbackComplete {
			return nil
		}
		return r.To(state.PhaseRolledBack, now(), "rollback complete: "+again.detail)
	})
	if err != nil {
		return nil, err
	}
	return final.Rollback, nil
}

type step struct {
	to      string
	takenAt time.Time
	detail  string
}

func nextStep(r *state.Run, v *rollout.Verification, now time.Time) (step, error) {
	b := r.Rollback
	switch b.Status {
	case state.RollbackClaimed:
		return step{}, fmt.Errorf("%w: run %s's rollback is still claimed; its revert request has not "+
			"been confirmed, and reconciling it is what comes first", ErrNotEligible, r.ID)

	case state.RollbackProposed:
		obs, err := mergeEvidence(b)
		if err != nil {
			return step{}, err
		}
		return step{to: state.RollbackMerged, takenAt: obs.TakenAt,
			detail: fmt.Sprintf("revert request %d observed merged at %s: %s",
				b.PRNumber, obs.TakenAt.Format(time.RFC3339), obs.Detail)}, nil

	case state.RollbackMerged, state.RollbackRestored:
		if err := restorationEvidence(r, v, now); err != nil {
			return step{}, err
		}
		if b.Status == state.RollbackMerged {
			if !v.SpecMatches {
				return step{}, fmt.Errorf("%w: the workload does not yet carry the restored requests: %s",
					ErrNotEligible, v.Reason)
			}
			return step{to: state.RollbackRestored, takenAt: v.At,
				detail: fmt.Sprintf("the workload carried the restored requests at generation %d, "+
					"observed at %s: %s", v.ObservedGeneration, v.At.Format(time.RFC3339), v.Reason)}, nil
		}
		if !v.Succeeded() {
			return step{}, fmt.Errorf("%w: the restoration is in the workload and the rollout has not "+
				"reached its healthy state: %s", ErrNotEligible, v.Reason)
		}
		return step{to: state.RollbackComplete, takenAt: v.At,
			detail: fmt.Sprintf("the restoration is present and the rollout is healthy at generation "+
				"%d, observed at %s: %s", v.ObservedGeneration, v.At.Format(time.RFC3339), v.Reason)}, nil
	}
	return step{}, fmt.Errorf("%w: run %s's rollback is already %q", ErrNotEligible, r.ID, b.Status)
}

// mergeEvidence reads the merge off the persisted observation rather than
// anything a caller hands in, and requires it to be about this rollback's own
// request and commit.
func mergeEvidence(b *state.RollbackRecord) (*state.Observation, error) {
	o := b.Observed
	switch {
	case o == nil:
		return nil, fmt.Errorf("%w: nothing has reconciled this rollback's revert request, so there is "+
			"no record of whether it was merged", ErrNotEligible)
	case o.Finding == string(FindingClosedUnmerged):
		return nil, fmt.Errorf("%w: the revert request was closed without being merged, so it did not "+
			"restore anything. That is not evidence that the restoration never landed — the same "+
			"content could have been merged through another request or committed directly — and it is "+
			"not a completed rollback either way", ErrNotEligible)
	case o.Finding != string(FindingMerged):
		return nil, fmt.Errorf("%w: the last reconciliation found %q for the revert request, not a "+
			"merged one: %s", ErrNotEligible, o.Finding, o.Detail)
	case o.PRNumber != b.PRNumber || o.PRURL != b.PRURL:
		return nil, fmt.Errorf("%w: the observation is about request %d at %s; this rollback opened "+
			"%d at %s", ErrNotEligible, o.PRNumber, o.PRURL, b.PRNumber, b.PRURL)
	case o.HeadCommit == "" || o.HeadCommit != b.CommitSHA:
		return nil, fmt.Errorf("%w: the observation is of commit %q; this rollback wrote %q",
			ErrNotEligible, o.HeadCommit, b.CommitSHA)
	}
	return o, nil
}

// restorationEvidence refuses a verification that did not come from a reader,
// is not about this rollback, was not produced for its exact expected values,
// contradicts itself, or was taken before the merge it is supposed to follow.
func restorationEvidence(r *state.Run, v *rollout.Verification, now time.Time) error {
	b := r.Rollback
	want, err := RestorationExpectation(r)
	if err != nil {
		return err
	}
	switch {
	case v == nil:
		return fmt.Errorf("%w: no rollout verification was taken", ErrNotEligible)
	case !v.FromVerify():
		// Settle produces its own, so this is a backstop: it refuses a value
		// that was assembled rather than observed.
		return fmt.Errorf("%w: the verification did not come from observing a workload", ErrNotEligible)
	case !v.Answers(r.ID, b.Authorized.Digest):
		return fmt.Errorf("%w: the verification is about run %q operation %q, not this rollback "+
			"of run %s", ErrNotEligible, v.RunID, v.OperationDigest, r.ID)
	case !v.Verifies(want):
		return fmt.Errorf("%w: the verification was produced for a different question than this "+
			"rollback's: it does not carry the fingerprint of the restoration this record authorizes",
			ErrNotEligible)
	case v.Target != b.Authorized.Target:
		return fmt.Errorf("%w: the verification is about %s (uid %s), not %s (uid %s)",
			ErrNotEligible, v.Target, v.Target.UID, b.Authorized.Target, b.Authorized.Target.UID)
	}
	if err := v.Coherent(); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	switch {
	case v.At.After(now):
		return fmt.Errorf("%w: the verification is dated %s, which is in the future",
			ErrNotEligible, v.At.Format(time.RFC3339))
	case b.MergedAt.IsZero():
		return fmt.Errorf("%w: the record does not say when the revert was observed merged",
			ErrNotEligible)
	case !v.At.After(b.MergedAt):
		// The case a fingerprint cannot catch: a perfectly bound, perfectly
		// healthy observation taken while the forward change was still in the
		// workload.
		return fmt.Errorf("%w: the verification was taken at %s, before the revert was observed "+
			"merged at %s, so it observed the workload as it stood BEFORE the restoration could have "+
			"reached it", ErrNotEligible, v.At.Format(time.RFC3339), b.MergedAt.Format(time.RFC3339))
	case v.ObservedGeneration < v.Generation:
		return fmt.Errorf("%w: the verification saw generation %d of %d, so the controller had "+
			"not acted on the spec it read", ErrNotEligible, v.ObservedGeneration, v.Generation)
	}
	return nil
}

// RestorationExpectation is what rollout verification must be asked about to
// settle a rollback: the rollback's own digest and the values it put back.
func RestorationExpectation(r *state.Run) (rollout.Expectation, error) {
	if r == nil || r.Rollback == nil {
		return rollout.Expectation{}, fmt.Errorf("%w: no rollback to verify", ErrNotEligible)
	}
	a := r.Rollback.Authorized
	return rollout.Expectation{
		RunID:           r.ID,
		OperationDigest: a.Digest,
		Target:          a.Target,
		Container:       a.Container,
		Want:            a.Restore,
	}, nil
}

// ChangeExpectation is the same for the forward operation, so the two are
// asked with the same machinery and cannot be confused: the digests differ
// and the expected values are each other's opposite.
func ChangeExpectation(r *state.Run) (rollout.Expectation, error) {
	if r == nil || r.Operation == nil {
		return rollout.Expectation{}, fmt.Errorf("%w: no operation to verify", ErrNotEligible)
	}
	a := r.Operation.Authorized
	return rollout.Expectation{
		RunID:           r.ID,
		OperationDigest: a.Digest,
		Target:          a.Target,
		Container:       a.Container,
		Want:            a.Expected,
	}, nil
}
