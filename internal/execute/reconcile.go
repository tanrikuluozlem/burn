package execute

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// Finding is what reconciliation established. It is a report, not an
// instruction: an operation is never resumed automatically.
type Finding string

const (
	// FindingVerified means a pull request exists, is this operation's by
	// every recorded identity, builds on the authorized base commit, carries
	// the authorized content, and is open.
	FindingVerified Finding = "verified"
	// FindingMerged means all of that and the request was merged. It is
	// distinct because a merge is the lifecycle boundary everything
	// afterwards is measured from.
	FindingMerged Finding = Finding(state.ObservedMerged)
	// FindingClosedUnmerged means this operation's request exists and was
	// closed without being merged.
	FindingClosedUnmerged Finding = "closed_unmerged"
	// FindingNoArtifact means nothing of this operation is observable now.
	// It does not mean nothing ever happened: a branch can be deleted and a
	// request closed, and neither leaves evidence here.
	FindingNoArtifact Finding = "no_observable_artifact"
	// FindingUnknown means the question was not answered, or answered with
	// evidence too incomplete to conclude from. It is the default.
	FindingUnknown Finding = "unknown"
	// FindingForeign means an artifact exists at this operation's address and
	// belongs to something else.
	FindingForeign Finding = "foreign"
	// FindingConflicting means an artifact exists at this operation's
	// address, is addressed as this operation, and contradicts what was
	// authorized.
	FindingConflicting Finding = "conflicting"
)

type Reconciliation struct {
	Finding Finding
	Detail  string

	HeadCommit string
	PR         *PullRequest
}

// Reconcile establishes what exists remotely for a claimed operation.
//
// It is read-only and its destination comes from the persisted authorization,
// never from a caller. Existence at the authorized address is not ownership:
// anyone can push a branch called burn/<id>, and a request that edits the
// authorized manifest can edit it to say anything. An artifact is attributed
// to this operation only when the identities agree, the commit descends from
// the authorized base, and the content at that commit hashes to what was
// authorized.
//
// It records an observation and changes nothing else. It may run after the
// approval has expired, and grants no authority to mutate anything.
func Reconcile(ctx context.Context, pr Provider, store state.Store, runID string, now Clock) (*Reconciliation, error) {
	if now == nil {
		return nil, fmt.Errorf("%w: reconciliation needs a clock", ErrNotEligible)
	}
	run, err := store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Operation == nil {
		return nil, fmt.Errorf("%w: run %s has no operation to reconcile", ErrNotEligible, runID)
	}
	// What was observed, captured before the questions are asked, with the
	// moment it was taken.
	seen := state.OperationSeen{
		ClaimID:  run.Operation.Authorized.ClaimID,
		Status:   run.Operation.Status,
		Revision: run.Operation.Revision,
	}
	takenAt := now()

	result := look(ctx, pr, forwardDestination(run.Operation.Authorized))
	return record(store.Observe, runID, seen, result, takenAt, now())
}

// ReconcileRollback is Reconcile for the rollback's own remote artifacts,
// asking the same questions against its own branch, base commit and content
// identity. A forward artifact cannot satisfy it, and it cannot satisfy a
// forward reconciliation.
//
// Whether a merged revert request means the rollback has advanced is a
// question for Settle, which needs more evidence than this.
func ReconcileRollback(ctx context.Context, pr Provider, store state.Store, runID string, now Clock) (*Reconciliation, error) {
	if now == nil {
		return nil, fmt.Errorf("%w: reconciliation needs a clock", ErrNotEligible)
	}
	run, err := store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Rollback == nil {
		return nil, fmt.Errorf("%w: run %s has no rollback to reconcile", ErrNotEligible, runID)
	}
	seen := state.OperationSeen{
		ClaimID:  run.Rollback.Authorized.ClaimID,
		Status:   run.Rollback.Status,
		Revision: run.Rollback.Revision,
	}
	takenAt := now()

	result := look(ctx, pr, revertDestination(run.Rollback.Authorized))
	return record(store.ObserveRollback, runID, seen, result, takenAt, now())
}

func look(ctx context.Context, pr Provider, d destination) *Reconciliation {
	result := &Reconciliation{Finding: FindingUnknown}

	found, err := pr.FindPullRequest(ctx, d.source(), d.Head)
	if err != nil {
		result.Detail = fmt.Sprintf("the pull request could not be queried: %v", err)
		return result
	}
	if found != nil {
		return aboutRequest(ctx, pr, d, found)
	}

	// No request. The branch is the next evidence, and its absence is not
	// proof that nothing happened.
	head, exists, err := pr.GetRef(ctx, d.source(), d.Head)
	switch {
	case err != nil:
		result.Detail = fmt.Sprintf("the head branch could not be queried: %v", err)
		return result
	case !exists:
		result.Finding = FindingNoArtifact
		result.Detail = "no pull request and no head branch are observable now. " +
			"That is not evidence that no mutation ever happened: a branch can be deleted and a " +
			"request closed, and neither leaves a trace here. An operator decides what follows."
		return result
	case head == "":
		result.Detail = "the head branch exists and the provider named no commit for it, " +
			"so there is nothing to attribute"
		return result
	}
	result.HeadCommit = head

	if head == d.BaseCommit {
		// A branch at the base commit carries none of this operation's
		// content, and nothing distinguishes one Burn created from one
		// somebody else cut from the same commit.
		result.Detail = fmt.Sprintf("the head branch exists at the base commit %s and carries none of "+
			"this operation's content. Nothing observable says who created it, so it is not attributed "+
			"to this operation either way; an operator decides what follows.", d.BaseCommit)
		return result
	}

	finding, detail := carries(ctx, pr, d, head, "the head branch")
	if finding != FindingVerified {
		result.Finding, result.Detail = finding, detail
		return result
	}
	// Ancestry and content hold, which is still not attribution: a bare
	// branch brings no file list, so a branch carrying the authorized
	// manifest alongside other edits cannot be told apart.
	result.Finding = FindingUnknown
	result.Detail = fmt.Sprintf("the head branch is at %s, descends from the base commit %s, and holds "+
		"exactly this operation's authorized content at %s. That is not enough to attribute the branch "+
		"to this operation: nothing observable says what ELSE the branch changes, and a branch carrying "+
		"the authorized manifest alongside unrelated edits is not this operation's work. Establishing "+
		"the complete change scope needs a capability the provider does not have. An operator decides "+
		"what follows.", head, d.BaseCommit, d.Path)
	return result
}

func aboutRequest(ctx context.Context, pr Provider, d destination, found *PullRequest) *Reconciliation {

	result := &Reconciliation{Finding: FindingUnknown, PR: found, HeadCommit: found.HeadSHA}

	// Identity that is present and wrong is somebody else's request.
	switch {
	case found.Head != "" && found.Head != d.Head:
		result.Finding = FindingForeign
		result.Detail = fmt.Sprintf("the request's head is %q, not %q", found.Head, d.Head)
		return result
	case found.Base != "" && found.Base != d.Base:
		result.Finding = FindingForeign
		result.Detail = fmt.Sprintf("the request targets base %q, not %q", found.Base, d.Base)
		return result
	case found.RepoURL != "" && found.RepoURL != d.RepoURL:
		result.Finding = FindingForeign
		result.Detail = fmt.Sprintf("the request is in %q, not %q", found.RepoURL, d.RepoURL)
		return result
	}

	// Identity that is missing is not identity: each of these is something
	// the authorization names, so an absent one leaves the question open.
	for _, missing := range []struct {
		value, what string
	}{
		{found.RepoURL, "which repository it is in"},
		{found.Head, "which head branch it is from"},
		{found.Base, "which base branch it targets"},
		{found.HeadSHA, "which commit it is at"},
		{found.URL, "its own url"},
	} {
		if missing.value == "" {
			result.Detail = fmt.Sprintf("the request does not say %s, so it cannot be verified as this "+
				"operation", missing.what)
			return result
		}
	}
	if found.Number <= 0 {
		result.Detail = "the request carries no number, so it cannot be verified as this operation"
		return result
	}

	// A request touching the authorized path and anything else is not this
	// operation, and one touching nothing is not evidence of it either.
	if len(found.Files) == 0 {
		result.Detail = "the request's changed files are unknown, so it cannot be verified as this operation"
		return result
	}
	// A list that may be truncated cannot establish that the request changes
	// nothing else, and one containing only the authorized path is exactly
	// what a truncated list looks like.
	if !found.FilesComplete {
		result.Detail = fmt.Sprintf("the request's changed-file list is incomplete (%d entries, and the "+
			"provider could not establish that it is the whole list), so it cannot be established that "+
			"the request changes nothing but %s", len(found.Files), d.Path)
		return result
	}
	for _, f := range found.Files {
		if f != d.Path {
			result.Finding = FindingForeign
			result.Detail = fmt.Sprintf("the request changes %q, which this operation does not authorize", f)
			return result
		}
	}

	// Ownership before outcome. Merged or closed is a fact about that
	// request, and only a fact about this operation once the request is
	// established as this operation's.
	finding, detail := carries(ctx, pr, d, found.HeadSHA, fmt.Sprintf("request %d", found.Number))
	if finding != FindingVerified {
		result.Finding, result.Detail = finding, detail
		return result
	}

	if found.Closed && !found.Merged {
		result.Finding = FindingClosedUnmerged
		result.Detail = fmt.Sprintf("request %d at %s is this operation's — it is from %s at %s and "+
			"carries exactly the authorized change — and it was closed without being merged, so THIS "+
			"REQUEST did not deliver it. That is not evidence that the change never landed: the same "+
			"content could have been merged through another request or committed directly, and nothing "+
			"observable here would show it. An operator decides what follows.",
			found.Number, found.URL, d.Head, found.HeadSHA)
		return result
	}

	landed := "open"
	result.Finding = FindingVerified
	if found.Merged {
		landed, result.Finding = "merged", FindingMerged
	}
	result.Detail = fmt.Sprintf("request %d at %s is %s, is from %s at %s, changes only %s, and carries "+
		"exactly this operation's change", found.Number, found.URL, landed, d.Head, found.HeadSHA, d.Path)
	return result
}

// carries answers whether a commit descends from the authorized base and
// holds exactly the authorized content. Both halves are needed: ancestry says
// nothing about what was put on the branch, and content says nothing about
// whether merging would bring an unrelated history along.
func carries(ctx context.Context, pr Provider, d destination, commit, what string) (Finding, string) {

	if commit == d.BaseCommit {
		return FindingConflicting, fmt.Sprintf("%s is at the base commit %s and carries no change",
			what, d.BaseCommit)
	}
	descends, err := pr.IsAncestor(ctx, d.source(), d.BaseCommit, commit)
	if err != nil {
		return FindingUnknown, fmt.Sprintf("whether %s descends from the base commit %s could not be "+
			"established: %v", what, d.BaseCommit, err)
	}
	if !descends {
		return FindingConflicting, fmt.Sprintf("%s is at %s, which does not descend from the authorized "+
			"base commit %s", what, commit, d.BaseCommit)
	}

	file, err := pr.ReadFileAt(ctx, d.source(), commit)
	if err != nil {
		return FindingUnknown, fmt.Sprintf("%s could not be read at %s: %v", d.Path, commit, err)
	}
	if file == nil || len(file.Content) == 0 {
		return FindingUnknown, fmt.Sprintf("%s at %s came back empty, so its content cannot be compared "+
			"with what this operation was authorized to write", d.Path, commit)
	}
	sum := sha256.Sum256(file.Content)
	if got := hex.EncodeToString(sum[:]); got != d.ContentSHA256 {
		return FindingConflicting, fmt.Sprintf("%s holds %s at %s, which hashes to %s; this operation was "+
			"authorized to write %s. What is there is not this operation's change.",
			what, d.Path, commit, short(got), short(d.ContentSHA256))
	}
	return FindingVerified, ""
}

// short abbreviates a hash for a message. It is length-safe because these
// values come off a persisted record, and a message about a malformed one
// must not be the thing that panics.
func short(hash string) string {
	const n = 16
	switch {
	case hash == "":
		return "(none)"
	case len(hash) <= n:
		return hash
	}
	return hash[:n] + "..."
}

// record writes the finding as an observation. It takes no ownership: the
// store refuses the write if the record moved on since it was read.
func record(observe func(string, state.OperationSeen, state.Observation) (*state.Run, error),
	runID string, seen state.OperationSeen, result *Reconciliation, takenAt, at time.Time) (*Reconciliation, error) {

	obs := state.Observation{
		TakenAt:    takenAt,
		At:         at,
		Finding:    string(result.Finding),
		Detail:     result.Detail,
		HeadCommit: result.HeadCommit,
	}
	if result.PR != nil {
		obs.PRNumber, obs.PRURL = result.PR.Number, result.PR.URL
	}
	if _, err := observe(runID, seen, obs); err != nil {
		return result, fmt.Errorf("reconciliation found %q but it could not be recorded: %w",
			result.Finding, err)
	}
	return result, nil
}
