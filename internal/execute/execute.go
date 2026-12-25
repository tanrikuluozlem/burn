// Package execute turns an approved plan into a pull request against the
// repository that defines the workload. Burn never merges its own pull request,
// and nothing here mutates Kubernetes.
//
// Three decisions shape it: the repository mapping is explicit rather than
// discovered; pull requests go through the GitHub REST API rather than a clone;
// and execution belongs to its own command so the Git token need never reach
// the analysis path. The separate execution command is not yet wired.
//
//	authorize -> read the source (no mutation) -> validate the whole change
//	-> persist the claim and the authorization -> mutate -> record under the claim
//
// Nothing remote is mutated before the claim is durably on disk, and every
// write after it proves ownership.
package execute

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/patch"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

var (
	// ErrNotEligible means a precondition failed before anything left the
	// process.
	ErrNotEligible = errors.New("not eligible for execution")
	// ErrRemoteConflict means the remote refused for a stated reason and nothing
	// changed as a result of this request.
	ErrRemoteConflict = errors.New("the remote refused: nothing changed")
	// ErrRemoteRefused means the remote definitively rejected the request.
	// Earlier steps of the same operation may still have taken effect.
	ErrRemoteRefused = errors.New("the remote rejected the request")
	// ErrAmbiguousOutcome means a mutation may or may not have taken effect. It
	// is never resolved by retrying.
	ErrAmbiguousOutcome = errors.New("the outcome of a mutation is unknown")
	// ErrSourceDrift means the manifest no longer holds what the plan was built
	// against.
	ErrSourceDrift = errors.New("the source changed before it was read")
)

type PullRequest struct {
	Number  int
	URL     string
	Head    string
	Base    string
	RepoURL string
	HeadSHA string
	Merged  bool
	Closed  bool
	// Files are the paths the request changes. A request touching the right path
	// and something else is not this operation.
	Files []string
	// FilesComplete says Files is the whole list. The endpoint caps at 3000 files
	// silently (docs.github.com/en/rest/pulls/pulls, read 2026-12-14), and a
	// truncated list holding only the authorized path is indistinguishable from a
	// clean one, so a provider that cannot establish the whole list leaves this
	// false.
	FilesComplete bool
}

// Diff establishes, before a pull request is proposed, that the branch holds
// exactly the commit Burn wrote, on the authorized parent, touching the
// authorized path. None of it is recorded in a run.
type Diff struct {
	Status string
	// AheadBy and BehindBy: a branch Burn created and committed to once is
	// ahead by one and behind by none.
	AheadBy  int
	BehindBy int
	// Commits each carry their parents' identities, which is what establishes
	// the authorized base as the actual parent rather than merely an ancestor:
	// ancestry allows commits in between, parentage does not.
	Commits []DiffCommit
	Paths   []string
	// Complete says Paths is the whole list. A comparison carries at most 300
	// changed files and 250 commits without paging parameters
	// (docs.github.com/en/rest/commits/commits, read 2026-12-14), both capped
	// silently, so a provider that cannot establish the whole list leaves this
	// false and the caller refuses.
	Complete bool
}

type DiffCommit struct {
	SHA     string
	Parents []string
}

type File struct {
	Content []byte
	// BlobSHA identifies the file and protects the window between this read
	// and the write. It says nothing about the branch head moving.
	BlobSHA string
	// CommitSHA is the base branch head at read time. The operation branch is
	// created from exactly this commit.
	CommitSHA string
}

// Provider is the Git host. Credentials belong to the implementation: nothing
// here reads a token, logs one, or puts one in a run record.
type Provider interface {
	ReadFile(ctx context.Context, src gitops.Source) (*File, error)
	// GetRef returns the commit a branch points at. found is false when the
	// reference does not exist; an error means the question was not answered.
	GetRef(ctx context.Context, src gitops.Source, branch string) (sha string, found bool, err error)
	FindPullRequest(ctx context.Context, src gitops.Source, head string) (*PullRequest, error)
	// ReadFileAt returns src.Path at an exact commit, for reconciliation: a
	// path says where to look, and only the content says whether what is
	// there is this operation's change.
	ReadFileAt(ctx context.Context, src gitops.Source, commit string) (*File, error)
	// IsAncestor answers whether this branch builds on the commit Burn was
	// authorized against, which a sha comparison cannot. An error means the
	// question was not answered, which is never read as a yes.
	IsAncestor(ctx context.Context, src gitops.Source, ancestor, descendant string) (bool, error)
	// Compare returns what differs between two commits: the commits head has
	// that base does not, their parents, and the paths touched. Read-only,
	// and the preventive half of scope control. An error is never read as a
	// yes.
	Compare(ctx context.Context, src gitops.Source, base, head string) (*Diff, error)
	// RequireWriterIsolation refuses unless the operation branch is
	// protected from writers other than Burn. A conditional write does not
	// stop someone pushing after Burn's commit, and a pull request tracks a
	// mutable ref, so only a repository control closes that window.
	//
	// It must fail closed in both directions: protection that is absent and
	// protection that could not be read are both refusals.
	RequireWriterIsolation(ctx context.Context, src gitops.Source, head string) error
	// CreateBranch creates head at exactly baseCommit. Pinning the sha is
	// what stops the branch being cut from a tip that moved.
	CreateBranch(ctx context.Context, src gitops.Source, head, baseCommit string) error
	// WriteFile replaces a manifest on head, conditional on the branch head
	// being expectedHead, which comes from the persisted authorization. A
	// provider must refuse the write when the branch has moved.
	// baseBlobSHA is still passed because the authorization records it; it is
	// not what the write is conditioned on.
	WriteFile(ctx context.Context, src gitops.Source, head, message string, content []byte,
		baseBlobSHA, expectedHead string) (string, error)
	// OpenPullRequest proposes head into the source branch. It never merges.
	OpenPullRequest(ctx context.Context, src gitops.Source, head, title, body string) (*PullRequest, error)
	// ClosePullRequest verifies the request's identity before closing it, and
	// refuses unless it is open and unmerged. It is the only mutation a
	// withdrawal makes: never a merge, a branch deletion or a base change.
	// sent reports whether a close was attempted.
	ClosePullRequest(ctx context.Context, src gitops.Source, want PullRequestIdentity) (pr *PullRequest, sent bool, err error)
}

// PullRequestIdentity identifies the authorized request. Its base branch and
// repository come with the gitops.Source the call is addressed to.
type PullRequestIdentity struct {
	Number  int
	URL     string
	Head    string
	HeadSHA string
}

type Operation struct {
	Source    gitops.Source
	Target    state.TargetRef
	Container string
	Patch     []byte
}

// Digest is a stable identifier for the operation. The field separator cannot
// occur in any value it joins, so two operations cannot produce one digest.
func (o Operation) Digest() string {
	h := sha256.New()
	for _, part := range []string{
		o.Source.RepoURL, o.Source.Branch, o.Source.Path,
		o.Target.Kind, o.Target.Namespace, o.Target.Name, o.Target.UID,
		o.Container,
	} {
		fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	fmt.Fprintf(h, "%d:", len(o.Patch))
	h.Write(o.Patch)
	return hex.EncodeToString(h.Sum(nil))
}

func (o Operation) patchSHA256() string {
	sum := sha256.Sum256(o.Patch)
	return hex.EncodeToString(sum[:])
}

// BranchName is the head branch for one run. It is the full run id, which is
// the plan hash: truncating it would create a collision class across runs for
// no benefit, and a branch name has room for sixty-four hex characters.
func BranchName(runID string) string { return "burn/" + runID }

// Clock is the execution-time clock, so expiry is evaluated against something
// the caller cannot backdate: Dispatch takes a Clock, never a timestamp.
type Clock func() time.Time

func SystemClock() time.Time { return time.Now().UTC() }

// Preflight re-checks every precondition immediately before dispatch. Nothing
// is cached from when the plan was made: policy is evaluated again, the
// approval is checked again, the object's identity is compared again. Dispatch
// ignores the Run field and loads the authoritative record itself.
type Preflight struct {
	Run       *state.Run
	Policy    policy.Config
	Subject   policy.Subject
	Current   state.TargetRef
	Mapping   *gitops.Resolution
	Operation Operation
	// The workload's containers as the cluster reports them now. An empty Live
	// refuses: the check cannot be skipped by omitting its input.
	Live []state.ContainerRequests
	Now  time.Time
}

// checkAgainst runs the whole gate against a particular record and clock
// reading. Dispatch uses it twice, the second time inside the claim
// transaction. The injected policy, subject, mapping and TargetRef are
// snapshots, so it establishes nothing about the live cluster or policy file.
func (p Preflight) checkAgainst(r *state.Run, now time.Time) error {
	g := p
	g.Run = r
	g.Now = now
	return g.Check()
}

func (p Preflight) liveMatchesRecorded() error {
	r := p.Run
	if len(p.Live) == 0 {
		return fmt.Errorf("%s was not read back, so the recorded pre-change state cannot be "+
			"confirmed against the cluster", r.Target)
	}
	// Check has already established there is exactly one recorded container.
	want := r.PreState[0]
	for _, live := range p.Live {
		if live.Name == want.Name {
			return want.MatchesLive(live)
		}
	}
	return fmt.Errorf("container %q is no longer part of %s", want.Name, r.Target)
}

// Check answers whether this run may produce an external side effect.
func (p Preflight) Check() error {
	r := p.Run
	switch {
	case r == nil:
		return fmt.Errorf("%w: no run", ErrNotEligible)
	case r.Plan == nil:
		return fmt.Errorf("%w: run %s carries no plan", ErrNotEligible, r.ID)
	case r.Phase != state.PhaseApproved:
		return fmt.Errorf("%w: run %s is %q, not %q", ErrNotEligible, r.ID, r.Phase, state.PhaseApproved)
	case r.Approval == nil:
		return fmt.Errorf("%w: run %s has no approval", ErrNotEligible, r.ID)
	case r.Baseline == nil:
		return fmt.Errorf("%w: run %s has no financial baseline; "+
			"an unavailable baseline is recorded, a missing one means nobody looked", ErrNotEligible, r.ID)
	case len(r.PreState) == 0:
		return fmt.Errorf("%w: run %s recorded no pre-change state to revert to", ErrNotEligible, r.ID)
	case len(r.PreState) != 1:
		return fmt.Errorf("%w: %s has %d containers; execution is single-container only and the plan "+
			"proposes requests for the workload, not for a container",
			patch.ErrAmbiguousContainer, r.Target, len(r.PreState))
	case r.Operation != nil:
		return fmt.Errorf("%w: run %s already has an operation (%s); reconcile it rather than dispatching again",
			ErrNotEligible, r.ID, r.Operation.Status)
	}

	// Identity and desired state. The resource version is deliberately not
	// compared; see TargetRef.
	if err := r.Target.SameDesiredState(p.Current); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	// An unchanged generation does not establish that the recorded pre-change
	// values are what the cluster holds.
	if err := p.liveMatchesRecorded(); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	// Checked here too, because this runs again inside the claim transaction
	// after Prepare's earlier reading.
	if p.Mapping == nil {
		return fmt.Errorf("%w: run %s has no repository mapping", ErrNotEligible, r.ID)
	}
	if err := r.Ownership.Matches(state.OwnershipRef{
		Controller:  p.Mapping.Ownership.Controller,
		Application: p.Mapping.Ownership.Application,
		Conflicted:  p.Mapping.Ownership.Conflicted,
	}); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	if d := policy.Evaluate(p.Policy, p.Subject, r.Plan); !d.Allowed {
		return fmt.Errorf("%w: %s", ErrNotEligible, d.Error())
	}

	switch {
	case p.Mapping == nil:
		return fmt.Errorf("%w: run %s has no repository mapping", ErrNotEligible, r.ID)
	case p.Mapping.TargetUID != r.Target.UID:
		return fmt.Errorf("%w: the mapping was resolved for another object", ErrNotEligible)
	case p.Mapping.Source != p.Operation.Source:
		return fmt.Errorf("%w: the operation names a different repository than the mapping", ErrNotEligible)
	}

	if err := checkOperationScope(p.Operation, r); err != nil {
		return err
	}

	// Approval last, and this is the only place it is checked: Dispatch
	// re-runs this whole gate against the persisted run.
	if err := r.Approval.Authorizes(r.Plan, p.Current.UID, p.Operation.Digest(), p.Now); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	return nil
}

// checkOperationScope refuses an operation that is not the one the plan and
// the run describe, and a patch touching anything but cpu and memory requests
// on the one approved container.
func checkOperationScope(op Operation, r *state.Run) error {
	switch {
	case op.Target != r.Target:
		return fmt.Errorf("%w: the operation targets %s but the run is about %s",
			ErrNotEligible, op.Target, r.Target)
	case op.Target.Kind != r.Plan.Target.Kind ||
		op.Target.Namespace != r.Plan.Target.Namespace ||
		op.Target.Name != r.Plan.Target.Name:
		return fmt.Errorf("%w: the operation targets %s but the plan is about %s %s/%s",
			ErrNotEligible, op.Target, r.Plan.Target.Kind, r.Plan.Target.Namespace, r.Plan.Target.Name)
	case op.Container != r.PreState[0].Name:
		return fmt.Errorf("%w: the operation names container %q but the run recorded %q",
			ErrNotEligible, op.Container, r.PreState[0].Name)
	}
	if err := checkPatchScope(op.Patch, op.Container); err != nil {
		return fmt.Errorf("%w: %v", ErrNotEligible, err)
	}
	return nil
}

// Dispatch writes the change and opens a pull request. It loads the
// authoritative run itself, validates the entire change before touching
// anything remote, and persists the claim before the first mutation.
//
// The authorization is checked twice and the second time counts: reading the
// source is a remote call, so the whole gate runs again inside the claim
// transaction, and a record that changed in between is refused with nothing
// sent. Each remote step is recorded under the claim before the next is made,
// and a run that already carries an operation is refused rather than resumed.
func Dispatch(ctx context.Context, pr Provider, store state.Store, pf Preflight, now Clock) (*state.OperationRecord, error) {
	if now == nil {
		return nil, fmt.Errorf("%w: dispatch needs a clock", ErrNotEligible)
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

	// Writer isolation is established before anything else, so a failure stops
	// the dispatch with nothing claimed and nothing sent.
	if err := pr.RequireWriterIsolation(ctx, pf.Operation.Source, BranchName(run.ID)); err != nil {
		return nil, err
	}

	// Reads are not mutations, so the source is read before the claim. The
	// pre-change values come from the manifest, never the live workload, so
	// admission defaulting cannot become an authorized source change.
	file, err := pr.ReadFile(ctx, pf.Operation.Source)
	if err != nil {
		return nil, fmt.Errorf("%w: read manifest: %v", ErrAmbiguousOutcome, err)
	}
	if file == nil || file.CommitSHA == "" || file.BlobSHA == "" {
		return nil, fmt.Errorf("%w: the provider returned a manifest without a commit or blob identity",
			ErrAmbiguousOutcome)
	}

	delta, err := planDelta(run, pf.Operation)
	if err != nil {
		return nil, err
	}
	// validated before anything is written.
	updated, err := Apply(file.Content, pf.Operation, run.Plan, &delta)
	if err != nil {
		return nil, err
	}

	claimID, err := state.NewClaimID()
	if err != nil {
		return nil, err
	}
	head := BranchName(run.ID)
	content := sha256.Sum256(updated)

	claimed, err := store.Claim(run.ID, func(r *state.Run) (state.AuthorizedOperation, error) {
		at := now()
		if err := pf.checkAgainst(r, at); err != nil {
			return state.AuthorizedOperation{}, err
		}
		if err := agrees(r, pf.Operation, delta); err != nil {
			return state.AuthorizedOperation{}, err
		}
		return state.AuthorizedOperation{
			Digest:        pf.Operation.Digest(),
			PlanHash:      r.PlanHash,
			RepoURL:       pf.Operation.Source.RepoURL,
			Base:          pf.Operation.Source.Branch,
			Path:          pf.Operation.Source.Path,
			Head:          head,
			Target:        r.Target,
			Container:     pf.Operation.Container,
			BaseCommit:    file.CommitSHA,
			BlobSHA:       file.BlobSHA,
			PatchSHA256:   pf.Operation.patchSHA256(),
			ContentSHA256: hex.EncodeToString(content[:]),
			Expected:      delta,
			ClaimID:       claimID,
			ClaimedAt:     at,
			Attempt:       1,
		}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the dispatch intent was not persisted, so nothing was sent: %w",
			ErrNotEligible, err)
	}
	auth := claimed.Operation.Authorized

	if err := pr.CreateBranch(ctx, pf.Operation.Source, auth.Head, auth.BaseCommit); err != nil {
		return nil, classify(err, "create branch", store, run.ID, claimID)
	}
	if _, err := store.UpdateOwned(run.ID, claimID, completed(state.StepBranch, nil)); err != nil {
		return nil, fmt.Errorf("%w: %s was created at %s and that could not be recorded, so nothing "+
			"further was sent: %v", ErrAmbiguousOutcome, auth.Head, auth.BaseCommit, err)
	}

	// The branch was created at auth.BaseCommit and nothing of Burn's has
	// touched it since.
	commit, err := pr.WriteFile(ctx, pf.Operation.Source, auth.Head, commitMessage(run), updated,
		auth.BlobSHA, auth.BaseCommit)
	if err != nil {
		return nil, classify(err, "write manifest", store, run.ID, claimID)
	}
	if commit == "" {
		note(store, run.ID, claimID, "the manifest write was accepted and returned no commit identity")
		return nil, fmt.Errorf("%w: write manifest: the provider accepted the write without returning a "+
			"commit identity, so what is on %s cannot be named", ErrAmbiguousOutcome, auth.Head)
	}
	if _, err := store.UpdateOwned(run.ID, claimID, completed(state.StepCommit, func(r *state.Run) {
		r.Operation.CommitSHA = commit
	})); err != nil {
		return nil, fmt.Errorf("%w: commit %s was written to %s and that could not be recorded, so no "+
			"pull request was opened: %v", ErrAmbiguousOutcome, commit, auth.Head, err)
	}

	if err := verifyProposal(ctx, pr, forwardDestination(auth), commit); err != nil {
		note(store, run.ID, claimID, "the commit was not proposed for review: "+err.Error())
		return nil, fmt.Errorf("%w: verify commit: %v; %s is at %s and no pull request was opened",
			ErrAmbiguousOutcome, err, auth.Head, commit)
	}

	opened, err := pr.OpenPullRequest(ctx, pf.Operation.Source, auth.Head, prTitle(run), prBody(run, auth))
	if err != nil {
		// The branch and the commit exist, so the operation stays claimed and
		// recoverable.
		return nil, classify(err, "open pull request", store, run.ID, claimID)
	}
	if err := usable(opened, auth, commit); err != nil {
		note(store, run.ID, claimID, "the pull request response could not be trusted: "+err.Error())
		return nil, fmt.Errorf("%w: open pull request: %v", ErrAmbiguousOutcome, err)
	}

	final, err := store.UpdateOwned(run.ID, claimID, func(r *state.Run) error {
		r.Operation.Status = state.OperationDispatched
		r.Operation.Completed = append(r.Operation.Completed, state.StepPullRequest)
		r.Operation.PRNumber = opened.Number
		r.Operation.PRURL = opened.URL
		r.Operation.Recovery = ""
		return r.To(state.PhasePRCreated, now(), "pull request "+opened.URL)
	})
	if err != nil {
		// Remote success, local persistence failure: the claim and the earlier
		// steps are on disk, so reconciliation can find this request.
		return nil, fmt.Errorf("%w: the pull request exists at %s but the run could not be updated: %v",
			ErrAmbiguousOutcome, opened.URL, err)
	}
	return final.Operation, nil
}

// agrees checks the work prepared outside the lock against the record inside
// it. It recomputes the delta rather than comparing fields, so a plan that
// moved under the preparation is caught by the same rule that bound them.
func agrees(r *state.Run, op Operation, prepared state.ResourceDelta) error {
	again, err := planDelta(r, op)
	if err != nil {
		return fmt.Errorf("%w: the persisted run no longer authorizes the prepared change: %v",
			ErrNotEligible, err)
	}
	if !sameChange(again, prepared) {
		return fmt.Errorf("%w: the persisted run now authorizes %s but the prepared change writes %s",
			ErrNotEligible, describeChange(again), describeChange(prepared))
	}
	return nil
}

func sameChange(a, b state.ResourceDelta) bool {
	if len(a.Changed) != len(b.Changed) {
		return false
	}
	for i := range a.Changed {
		if a.Changed[i] != b.Changed[i] {
			return false
		}
	}
	return a.CPUTo == b.CPUTo && a.MemTo == b.MemTo
}

func describeChange(d state.ResourceDelta) string {
	return fmt.Sprintf("cpu %s, memory %s", d.CPUTo, d.MemTo)
}

// completed records one remote step under the owner's claim. The record it
// writes to is chosen by the caller, so the forward owner and the rollback
// owner cannot reach each other's progress.
func completedIn(pick func(*state.Run) *state.Progress, step string, also func(*state.Run)) func(*state.Run) error {
	return func(r *state.Run) error {
		p := pick(r)
		if p == nil {
			return fmt.Errorf("there is no record to write the %s step to", step)
		}
		if p.Did(step) {
			return fmt.Errorf("the %s step is already recorded", step)
		}
		if also != nil {
			also(r)
		}
		p.Completed = append(p.Completed, step)
		return nil
	}
}

func completed(step string, also func(*state.Run)) func(*state.Run) error {
	return completedIn(func(r *state.Run) *state.Progress {
		if r.Operation == nil {
			return nil
		}
		return &r.Operation.Progress
	}, step, also)
}

func completedRollback(step string, also func(*state.Run)) func(*state.Run) error {
	return completedIn(func(r *state.Run) *state.Progress {
		if r.Rollback == nil {
			return nil
		}
		return &r.Rollback.Progress
	}, step, also)
}

// destination is the address a mutation was authorized against and the
// identity of the content it was authorized to write. One type for both the
// forward operation and the rollback is why the same questions get asked the
// same way of each.
type destination struct {
	RepoURL       string
	Base          string
	Path          string
	Head          string
	BaseCommit    string
	ContentSHA256 string
}

func forwardDestination(a state.AuthorizedOperation) destination {
	return destination{RepoURL: a.RepoURL, Base: a.Base, Path: a.Path, Head: a.Head,
		BaseCommit: a.BaseCommit, ContentSHA256: a.ContentSHA256}
}

func revertDestination(a state.AuthorizedRollback) destination {
	return destination{RepoURL: a.RepoURL, Base: a.Base, Path: a.Path, Head: a.Head,
		BaseCommit: a.BaseCommit, ContentSHA256: a.ContentSHA256}
}

func (d destination) source() gitops.Source {
	return gitops.Source{RepoURL: d.RepoURL, Branch: d.Base, Path: d.Path}
}

// classOf separates a refusal that changed nothing from one that followed
// earlier side effects.
func classOf(err error) error {
	switch {
	case errors.Is(err, ErrRemoteConflict):
		return ErrRemoteConflict
	case errors.Is(err, ErrRemoteRefused):
		return ErrRemoteRefused
	}
	return ErrAmbiguousOutcome
}

// verifyProposal is the preventive half of scope control; reconciliation is
// the detective half. Before anything is proposed for review it establishes:
//
//   - parent: the commit's actual parent is the authorized base commit.
//     Ancestry is not enough, since a commit can descend from the base with
//     somebody else's commits in between.
//   - content: the manifest at that commit hashes to what was authorized.
//   - scope: the comparison touches the authorized path and nothing else.
//
// A failure leaves the pull request unopened; the branch and commit still
// exist, so the operation stays claimed and reconciliation can find it. It
// cannot prevent the branch changing after this check — that window is about
// who can push, and writer isolation addresses it.
func verifyProposal(ctx context.Context, pr Provider, d destination, commit string) error {
	if d.ContentSHA256 == "" || d.BaseCommit == "" || d.Path == "" {
		return fmt.Errorf("the authorization does not carry a base commit, a path and a content "+
			"hash, so %s cannot be checked against it", commit)
	}

	at, err := pr.ReadFileAt(ctx, d.source(), commit)
	if err != nil {
		return fmt.Errorf("the manifest at %s could not be read: %w", commit, err)
	}
	if at == nil || len(at.Content) == 0 {
		return fmt.Errorf("the manifest at %s came back empty", commit)
	}
	sum := sha256.Sum256(at.Content)
	if got := hex.EncodeToString(sum[:]); got != d.ContentSHA256 {
		return fmt.Errorf("the manifest at %s hashes to %s and %s was authorized",
			commit, got, d.ContentSHA256)
	}

	diff, err := pr.Compare(ctx, d.source(), d.BaseCommit, commit)
	if err != nil {
		return fmt.Errorf("%s and %s could not be compared: %w", d.BaseCommit, commit, err)
	}
	if diff == nil {
		return fmt.Errorf("the provider compared %s and %s and returned nothing",
			d.BaseCommit, commit)
	}
	// A capped comparison establishes nothing: a truncated list holding only
	// the authorized path looks identical to one that only touches it.
	if !diff.Complete {
		return fmt.Errorf("the comparison of %s and %s could not be established as complete, so it "+
			"cannot be read as touching only %s", d.BaseCommit, commit, d.Path)
	}
	switch {
	case diff.Status != "ahead":
		return fmt.Errorf("%s is %q relative to %s; a branch carrying one Burn commit on the "+
			"authorized base is ahead of it", commit, diff.Status, d.BaseCommit)
	case diff.BehindBy != 0:
		return fmt.Errorf("%s is behind %s by %d commits", commit, d.BaseCommit, diff.BehindBy)
	case diff.AheadBy != 1 || len(diff.Commits) != 1:
		return fmt.Errorf("%s carries %d commits beyond %s and this operation wrote one",
			commit, len(diff.Commits), d.BaseCommit)
	case diff.Commits[0].SHA != commit:
		return fmt.Errorf("the one commit beyond %s is %s and the write returned %s",
			d.BaseCommit, diff.Commits[0].SHA, commit)
	case len(diff.Commits[0].Parents) != 1:
		// Two parents is a merge. Burn writes one commit on one parent.
		return fmt.Errorf("%s has %d parents; this operation writes a single commit on a single "+
			"parent", commit, len(diff.Commits[0].Parents))
	case diff.Commits[0].Parents[0] != d.BaseCommit:
		return fmt.Errorf("%s is a child of %s and %s was authorized",
			commit, diff.Commits[0].Parents[0], d.BaseCommit)
	case len(diff.Paths) != 1:
		return fmt.Errorf("%s changes %d paths relative to %s and this operation authorizes one (%s)",
			commit, len(diff.Paths), d.BaseCommit, d.Path)
	case diff.Paths[0] != d.Path:
		return fmt.Errorf("%s changes %q and this operation authorizes %q",
			commit, diff.Paths[0], d.Path)
	}
	return nil
}

// usable refuses a success response that cannot be acted on. Missing identity
// is treated like wrong identity: a response that says nothing would otherwise
// pass by saying nothing. commit is what this dispatch wrote, and a request
// sitting at another commit is not proposing it.
func usable(p *PullRequest, auth state.AuthorizedOperation, commit string) error {
	return checkOpened(p, forwardDestination(auth), commit)
}

func checkOpened(p *PullRequest, d destination, commit string) error {
	if p == nil {
		return fmt.Errorf("the provider reported success and returned no pull request")
	}
	for _, missing := range []struct{ value, what string }{
		{p.URL, "url"},
		{p.Head, "head branch"},
		{p.Base, "base branch"},
		{p.RepoURL, "repository"},
		{p.HeadSHA, "commit identity"},
	} {
		if missing.value == "" {
			return fmt.Errorf("the pull request carries no %s, so it cannot be matched against what "+
				"was authorized", missing.what)
		}
	}
	switch {
	case p.Number <= 0:
		return fmt.Errorf("the pull request carries no number")
	case p.Head != d.Head:
		return fmt.Errorf("the pull request is from %q, not %q", p.Head, d.Head)
	case p.Base != d.Base:
		return fmt.Errorf("the pull request targets %q, not %q", p.Base, d.Base)
	case p.RepoURL != d.RepoURL:
		return fmt.Errorf("the pull request is in %q, not %q", p.RepoURL, d.RepoURL)
	case p.HeadSHA != commit:
		return fmt.Errorf("the pull request is at commit %q but this dispatch wrote %q",
			p.HeadSHA, commit)
	case p.Merged:
		return fmt.Errorf("the pull request is reported merged at the moment it was opened")
	case p.Closed:
		return fmt.Errorf("the pull request is reported closed at the moment it was opened")
	}
	return nil
}

// note records advisory text for an operator. Losing it must not mask the
// error that prompted it.
func note(store state.Store, runID, claimID, text string) {
	store.UpdateOwned(runID, claimID, func(r *state.Run) error {
		r.Operation.Recovery = text
		return nil
	})
}

// classify records what is known either way. It never clears the claim: a
// definitive error from one request says nothing about requests that already
// succeeded.
func classify(err error, step string, store state.Store, runID, claimID string) error {
	kind := classOf(err)
	note(store, runID, claimID, fmt.Sprintf("%s failed at %s: %v", kind, step, err))
	return fmt.Errorf("%w: %s: %v", kind, step, err)
}

func commitMessage(r *state.Run) string {
	return fmt.Sprintf("chore(burn): right-size %s %s/%s\n\nBurn run %s. Proposal only; applying it was a human decision.",
		r.Target.Kind, r.Target.Namespace, r.Target.Name, r.ID)
}

func prTitle(r *state.Run) string {
	return fmt.Sprintf("Right-size %s %s/%s", r.Target.Kind, r.Target.Namespace, r.Target.Name)
}

func prBody(r *state.Run, auth state.AuthorizedOperation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Burn run `%s`.\n\n", r.ID)
	fmt.Fprintf(&b, "Target: %s %s/%s (uid %s)\n", r.Target.Kind, r.Target.Namespace, r.Target.Name, r.Target.UID)
	fmt.Fprintf(&b, "Container: %s\n", auth.Container)
	fmt.Fprintf(&b, "Base commit: %s\n\n", auth.BaseCommit)
	b.WriteString("The requests below come from the evidence cited in the plan. ")
	b.WriteString("They are an estimated opportunity, not a realized billing saving: ")
	b.WriteString("only reconciliation against the bill can show what was actually saved.\n\n")
	b.WriteString("Burn does not merge its own pull requests.\n")
	return b.String()
}
