package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
	"k8s.io/client-go/kubernetes/fake"
)

// e2eManifest is the file the repository holds for the workload under test. It
// carries values the patch layer must leave alone, so a change that rewrites
// more than the one container's cpu request is visible.
const e2eManifest = `{
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "metadata": {"name": "api", "namespace": "prod", "annotations": {"team": "payments"}},
  "spec": {
    "replicas": 3,
    "template": {"spec": {"containers": [
      {"name": "api", "image": "synthetic/api:1.0",
       "resources": {"requests": {"cpu": "2", "memory": "4Gi"},
                     "limits": {"cpu": "4", "memory": "8Gi"}}},
      {"name": "sidecar", "image": "synthetic/sidecar:1.0"}
    ]}}
  }
}`

// repoStub is an in-memory Git host. It is a stand-in for a repository whose
// operation branches are already isolated from other writers: the real
// provider's isolation check reaches GitHub and refuses offline, and this test
// is about the lifecycle the boundary drives, not about that check. Isolation
// against a stubbed GitHub API is covered in internal/github and
// internal/execute.
type repoStub struct {
	mu      sync.Mutex
	path    string
	base    string
	commits map[string]stubCommit
	refs    map[string]string
	prs     map[string]*execute.PullRequest
	next    int
	// calls records every method reached, so the test can assert the lifecycle
	// touched the host where it should and nowhere else.
	calls []string
}

type stubCommit struct {
	parent  string
	content string
}

func newRepoStub() *repoStub {
	return &repoStub{
		path: "apps/api.json", base: "commit-base",
		commits: map[string]stubCommit{"commit-base": {content: e2eManifest}},
		refs:    map[string]string{}, prs: map[string]*execute.PullRequest{}, next: 41,
	}
}

func (s *repoStub) note(name string) {
	s.calls = append(s.calls, name)
}

func (s *repoStub) reached(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == name {
			n++
		}
	}
	return n
}

// merge is the maintainer's action, never Burn's: the request is marked merged
// and the base branch advances to carry its content.
func (s *repoStub) merge(head string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha := s.refs[head]
	s.prs[head].Merged = true
	s.commits["merge-"+sha] = stubCommit{parent: s.base, content: s.commits[sha].content}
	s.base = "merge-" + sha
}

func (s *repoStub) headOf(branch string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refs[branch]
}

func (s *repoStub) contentAt(commit string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commits[commit].content
}

func (s *repoStub) ReadFile(_ context.Context, _ gitops.Source) (*execute.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("ReadFile")
	return &execute.File{Content: []byte(s.commits[s.base].content),
		BlobSHA: "blob-" + s.base, CommitSHA: s.base}, nil
}

func (s *repoStub) ReadFileAt(_ context.Context, _ gitops.Source, commit string) (*execute.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("ReadFileAt")
	c, ok := s.commits[commit]
	if !ok {
		return nil, fmt.Errorf("no commit %s", commit)
	}
	return &execute.File{Content: []byte(c.content), BlobSHA: "blob-" + commit, CommitSHA: commit}, nil
}

func (s *repoStub) GetRef(_ context.Context, _ gitops.Source, branch string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("GetRef")
	sha, ok := s.refs[branch]
	return sha, ok, nil
}

func (s *repoStub) FindPullRequest(_ context.Context, _ gitops.Source, head string) (*execute.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("FindPullRequest")
	return s.prs[head], nil
}

func (s *repoStub) IsAncestor(_ context.Context, _ gitops.Source, ancestor, descendant string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("IsAncestor")
	for at := descendant; at != ""; at = s.commits[at].parent {
		if at == ancestor {
			return true, nil
		}
	}
	return false, nil
}

func (s *repoStub) Compare(_ context.Context, _ gitops.Source, base, head string) (*execute.Diff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("Compare")
	var commits []execute.DiffCommit
	ahead := 0
	for at := head; at != "" && at != base; at = s.commits[at].parent {
		c := s.commits[at]
		commits = append(commits, execute.DiffCommit{SHA: at, Parents: []string{c.parent}})
		ahead++
	}
	// Oldest first, as a comparison reports them.
	for i, j := 0, len(commits)-1; i < j; i, j = i+1, j-1 {
		commits[i], commits[j] = commits[j], commits[i]
	}
	return &execute.Diff{Status: "ahead", AheadBy: ahead, BehindBy: 0,
		Commits: commits, Paths: []string{s.path}, Complete: true}, nil
}

// RequireWriterIsolation reports the repository as isolated. See the type's
// own comment: this stands in for a configured repository, and the check it
// replaces is tested where it is implemented.
func (s *repoStub) RequireWriterIsolation(_ context.Context, _ gitops.Source, _ string) error {
	return nil
}

func (s *repoStub) CreateBranch(_ context.Context, _ gitops.Source, head, baseCommit string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("CreateBranch")
	if _, taken := s.refs[head]; taken {
		return fmt.Errorf("branch %s already exists", head)
	}
	if _, ok := s.commits[baseCommit]; !ok {
		return fmt.Errorf("no commit %s to branch from", baseCommit)
	}
	s.refs[head] = baseCommit
	return nil
}

func (s *repoStub) WriteFile(_ context.Context, _ gitops.Source, head, _ string, content []byte,
	_, expectedHead string) (string, error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("WriteFile")
	// The conditional write: a branch that moved since the authorization is
	// refused rather than overwritten.
	if s.refs[head] != expectedHead {
		return "", fmt.Errorf("branch %s is at %s, not %s", head, s.refs[head], expectedHead)
	}
	sum := sha256.Sum256(content)
	sha := "commit-" + hex.EncodeToString(sum[:])[:12]
	s.commits[sha] = stubCommit{parent: expectedHead, content: string(content)}
	s.refs[head] = sha
	return sha, nil
}

// ClosePullRequest closes an unmerged request, refusing a merged one and a
// head that moved, as the real provider does.
func (s *repoStub) ClosePullRequest(_ context.Context, src gitops.Source,
	want execute.PullRequestIdentity) (*execute.PullRequest, bool, error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("ClosePullRequest")
	for _, pr := range s.prs {
		if pr.Number != want.Number {
			continue
		}
		switch {
		case pr.Merged:
			return nil, false, fmt.Errorf("%w: request %d is merged", execute.ErrNotEligible, want.Number)
		case pr.HeadSHA != want.HeadSHA || pr.Head != want.Head || pr.URL != want.URL:
			return nil, false, fmt.Errorf("%w: request %d is not the one authorized",
				execute.ErrNotEligible, want.Number)
		case pr.Base != src.Branch:
			return nil, false, fmt.Errorf("%w: request %d targets %q", execute.ErrNotEligible,
				want.Number, pr.Base)
		case pr.Closed:
			return pr, false, nil
		}
		pr.Closed = true
		s.note("patch")
		return pr, true, nil
	}
	return nil, false, fmt.Errorf("%w: no request %d", execute.ErrNotEligible, want.Number)
}

func (s *repoStub) OpenPullRequest(_ context.Context, src gitops.Source, head, _, _ string) (*execute.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("OpenPullRequest")
	s.next++
	pr := &execute.PullRequest{
		Number: s.next, URL: "https://synthetic.invalid/pull/" + fmt.Sprint(s.next),
		Head: head, Base: src.Branch, RepoURL: src.RepoURL, HeadSHA: s.refs[head],
		Files: []string{s.path}, FilesComplete: true,
	}
	s.prs[head] = pr
	return pr, nil
}

// e2eReader answers for the live workload. The test moves it from the
// pre-change values to the proposed ones and back, which is what a cluster
// does once a merged manifest is applied.
type e2eReader struct {
	cpu string
	rv  string
	gen int64
}

func (r *e2eReader) ReadWorkload(_ context.Context, _ state.TargetRef) (*rollout.Workload, error) {
	n := int32(3)
	return &rollout.Workload{
		Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: r.rv,
		Generation: r.gen, ObservedGeneration: r.gen,
		DesiredReplicas: &n, StatusReplicas: 3, UpdatedReplicas: 3,
		ReadyReplicas: 3, AvailableReplicas: 3, UpdateStrategy: "RollingUpdate",
		Containers: []rollout.Container{{Name: "api", Requests: map[string]string{"cpu": r.cpu}}},
	}, nil
}

func e2ePolicy() policy.Config {
	return policy.Config{Namespaces: []string{"prod"}, Kinds: []string{"Deployment"},
		MaxReductionPercent: 50, MinReplicas: 2, RequirePDB: true}
}

func e2eMapping(path string) gitops.Config {
	return gitops.Config{Rules: []gitops.Rule{{
		Workload: gitops.WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"},
		Source: gitops.Source{RepoURL: "https://github.com/example/infra",
			Branch: "main", Path: path},
	}}}
}

// TestLifecycleEndToEndOffline drives every stage an operator passes through,
// against an in-memory Git host and a fake cluster. Nothing here reaches a
// network, a cloud account or a real credential.
func TestLifecycleEndToEndOffline(t *testing.T) {
	ctx := context.Background()
	host := newRepoStub()
	reader := &e2eReader{cpu: "2", rv: "4210", gen: 4}
	client := fake.NewSimpleClientset(deployment("", "4210"), pdb())

	store, err := state.NewDirStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Time moves: successive observations of the same run are ordered, and a
	// frozen clock would make the second one read as stale.
	tick := at()
	clock := func() time.Time { tick = tick.Add(time.Minute); return tick }
	b := &Boundary{store: store, client: client, reader: reader, provider: host,
		policy: e2ePolicy(), mapping: e2eMapping(host.path),
		operator: "operator@synthetic.invalid", now: clock}

	// 1. The investigation's plan is recorded against the object it was built
	//    from, with the billing evidence it reached.
	observedCost := 412.50
	run, err := b.Save(testPlan(), Observation{
		Target: state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
			UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: "4210", Generation: 4},
		PreState: []state.ContainerState{{Name: "api", CPURequest: 2000,
			Presence: &state.RequestPresence{CPU: true}}},
		Ownership: &state.OwnershipRef{Application: "shop"},
		Baseline: &state.Baseline{CapturedAt: at(), Availability: state.AvailabilityObserved,
			Provider: "aws", Scope: state.BaselineScope{Cluster: true},
			ObservedCost: &observedCost, EvidenceID: "evidence-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := run.ID

	t.Logf("1. recorded run %s against %s (uid %s)", id, run.Target, run.Target.UID)

	// 2. Preview. It authorizes nothing and reaches no host.
	prop, err := b.Prepare(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if prop.Digest == "" || prop.Operation.Container != "api" {
		t.Fatalf("preview = %+v", prop.Operation)
	}
	if n := len(host.calls); n != 0 {
		t.Errorf("previewing reached the git host %d times: %v", n, host.calls)
	}
	if loaded, _ := b.Run(id); loaded.Approval != nil {
		t.Fatal("previewing approved the run")
	}

	t.Logf("2. previewed a change to container %q in %s, digest %s",
		prop.Operation.Container, prop.Operation.Source, prop.Digest[:12])

	// 3. Approval, bound to exactly the operation that was previewed.
	if _, err := b.Approve(ctx, id, time.Hour, prop.Digest); err != nil {
		t.Fatal(err)
	}
	t.Logf("3. approved by %s, bound to digest %s", b.operator, prop.Digest[:12])

	// 4. Dispatch. A branch, a commit and a pull request; never a merge.
	rec, err := b.Apply(ctx, id)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rec.Status != state.OperationDispatched || rec.PRNumber == 0 {
		t.Fatalf("operation = %+v", rec)
	}
	if got := host.contentAt(host.headOf(execute.BranchName(id))); !strings.Contains(got, `"cpu": "1500m"`) {
		t.Errorf("the committed manifest does not carry the proposed request:\n%s", got)
	}
	if !strings.Contains(host.contentAt(host.headOf(execute.BranchName(id))), `"sidecar"`) {
		t.Error("the commit dropped the container the plan is not about")
	}
	if host.contentAt("commit-base") != e2eManifest {
		t.Error("the base commit was rewritten; Burn must only propose")
	}

	t.Logf("4. dispatched: branch %s, pull request %d (never merged by Burn)",
		execute.BranchName(id), rec.PRNumber)

	// 5. Reconciliation: what exists remotely is this operation's change.
	r, err := b.Reconcile(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Finding != execute.FindingVerified {
		t.Fatalf("forward reconciliation = %s: %s", r.Finding, r.Detail)
	}

	t.Logf("5. reconciled: %s", r.Finding)

	// 6. A maintainer merges the request; Burn never does. The reconciliation
	//    then establishes the change as delivered, which is what a rollback
	//    needs before it has anything to undo.
	host.merge(execute.BranchName(id))
	merged, err := b.Reconcile(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if merged.Finding != execute.FindingMerged {
		t.Fatalf("reconciliation after the merge = %s: %s", merged.Finding, merged.Detail)
	}

	t.Logf("6. maintainer merged the request; reconciled: %s", merged.Finding)

	// 7. The cluster adopts the change. The manifest it was applied from moved
	//    the spec, so the workload's generation moves with it. Verification
	//    observes the change.
	reader.cpu, reader.rv, reader.gen = "1500m", "4600", 5
	v, err := b.Verify(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !v.SpecMatches || !v.Healthy {
		t.Fatalf("verification did not see a converged change: %s (%s)", v.Result, v.Reason)
	}

	t.Logf("7. verified: spec matches=%v healthy=%v (generation %d observed %d)",
		v.SpecMatches, v.Healthy, v.Generation, v.ObservedGeneration)

	// 8. The outcome report, from the record and that evidence.
	rep, err := b.Outcome(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rep == nil {
		t.Fatal("no outcome was reported")
	}

	t.Logf("8. outcome reported")

	// 9. A second decision authorizes undoing it; the forward approval does not.
	if _, err := b.ApproveRollback(ctx, id, time.Hour); err != nil {
		t.Fatalf("ApproveRollback: %v", err)
	}
	undone, err := b.ApplyRollback(ctx, id)
	if err != nil {
		t.Fatalf("ApplyRollback: %v", err)
	}
	if undone.PRNumber == 0 || undone.PRNumber == rec.PRNumber {
		t.Fatalf("the rollback reused the forward request: %+v", undone)
	}
	restored := host.contentAt(host.headOf(execute.RollbackBranchName(id)))
	if !strings.Contains(restored, `"cpu": "2"`) {
		t.Errorf("the rollback did not restore the recorded request:\n%s", restored)
	}

	t.Logf("9. rollback approved separately and dispatched: pull request %d", undone.PRNumber)

	// 10. The rollback's own artifacts are reconciled separately.
	rr, err := b.ReconcileRollback(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rr.Finding != execute.FindingVerified {
		t.Fatalf("rollback reconciliation = %s: %s", rr.Finding, rr.Detail)
	}

	t.Logf("10. rollback reconciled: %s", rr.Finding)

	// 11. The maintainer merges the revert, and the rollback is established as
	//     delivered before anything is settled.
	host.merge(execute.RollbackBranchName(id))
	rm, err := b.ReconcileRollback(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rm.Finding != execute.FindingMerged {
		t.Fatalf("rollback reconciliation after the merge = %s: %s", rm.Finding, rm.Detail)
	}

	t.Logf("11. maintainer merged the revert; reconciled: %s", rm.Finding)

	// 12. The cluster returns to the recorded values, and settlement records it.
	reader.cpu, reader.rv, reader.gen = "2", "4900", 6
	settled, err := b.Settle(ctx, id)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if settled == nil {
		t.Fatal("settlement recorded nothing")
	}

	t.Logf("12. settled: %s", settled.Status)

	final, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	// The target is never rewritten: the run is about one object throughout.
	if final.Target.UID != "11111111-1111-1111-1111-111111111111" ||
		final.Target.ResourceVersion != "4210" || final.Target.Generation != 4 {
		t.Errorf("the recorded discovery evidence was rewritten: %+v", final.Target)
	}
	if final.Baseline == nil || final.Baseline.Availability != state.AvailabilityObserved {
		t.Errorf("the billing evidence was lost: %+v", final.Baseline)
	}
	if final.Approval == nil || final.RollbackApproval == nil {
		t.Error("the run does not carry both operator decisions")
	}
	if final.Approval.OperationDigest == final.RollbackApproval.OperationDigest {
		t.Error("one digest authorized both the change and its undo")
	}
	// Two proposals and no more: Burn opens a request for the change and one
	// for its undo, and merges neither.
	if n := host.reached("OpenPullRequest"); n != 2 {
		t.Errorf("opened %d pull requests, want the change and its undo", n)
	}
	if n := host.reached("WriteFile"); n != 2 {
		t.Errorf("wrote %d files, want one commit per proposal", n)
	}
}

// The other ending: a proposal nobody accepted. The same stages up to
// dispatch, then a withdrawal instead of a merge, asserting the two endings
// stay separate — no revert commit, no cluster change, no settlement.
func TestWithdrawalEndToEndOffline(t *testing.T) {
	ctx := context.Background()
	host := newRepoStub()
	reader := &e2eReader{cpu: "2", rv: "4210", gen: 4}
	client := fake.NewSimpleClientset(deployment("", "4210"), pdb())

	store, err := state.NewDirStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tick := at()
	clock := func() time.Time { tick = tick.Add(time.Minute); return tick }
	b := &Boundary{store: store, client: client, reader: reader, provider: host,
		policy: e2ePolicy(), mapping: e2eMapping(host.path),
		operator: "operator@synthetic.invalid", now: clock}

	observedCost := 412.50
	run, err := b.Save(testPlan(), Observation{
		Target: state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
			UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: "4210", Generation: 4},
		PreState: []state.ContainerState{{Name: "api", CPURequest: 2000,
			Presence: &state.RequestPresence{CPU: true}}},
		Ownership: &state.OwnershipRef{Application: "shop"},
		Baseline: &state.Baseline{CapturedAt: at(), Availability: state.AvailabilityObserved,
			Provider: "aws", Scope: state.BaselineScope{Cluster: true},
			ObservedCost: &observedCost, EvidenceID: "evidence-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := run.ID

	prop, err := b.Prepare(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Approve(ctx, id, time.Hour, prop.Digest); err != nil {
		t.Fatal(err)
	}
	rec, err := b.Apply(ctx, id)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	t.Logf("1. dispatched: pull request %d, branch %s", rec.PRNumber, execute.BranchName(id))

	r, err := b.Reconcile(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Finding != execute.FindingVerified {
		t.Fatalf("reconciliation = %s: %s", r.Finding, r.Detail)
	}
	t.Logf("2. reconciled: %s", r.Finding)

	// The operator decides against it. Nobody merges anything.
	withdrawn, err := b.Withdraw(ctx, id)
	if err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if withdrawn.Status != state.OperationWithdrawn {
		t.Fatalf("status = %q", withdrawn.Status)
	}
	t.Logf("3. withdrawn: request %d closed unmerged", withdrawn.PRNumber)

	// The base branch never moved and the manifest is untouched.
	if host.contentAt("commit-base") != e2eManifest {
		t.Error("the base commit changed during a withdrawal")
	}
	if host.reached("WriteFile") != 1 || host.reached("OpenPullRequest") != 1 {
		t.Errorf("a withdrawal wrote again: %d commits, %d requests",
			host.reached("WriteFile"), host.reached("OpenPullRequest"))
	}
	// The branch is left in place as the audit trail.
	if host.headOf(execute.BranchName(id)) == "" {
		t.Error("the operation branch was deleted")
	}

	final, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if final.Phase != state.PhaseAbandoned {
		t.Errorf("phase = %q, want %q", final.Phase, state.PhaseAbandoned)
	}
	// Withdrawal is not rollback: no rollback record, no second authorization.
	if final.Rollback != nil || final.RollbackApproval != nil {
		t.Error("a withdrawal created rollback artifacts")
	}
	// Nor is it a financial outcome: the baseline stands, unsettled.
	if final.Baseline == nil || final.Baseline.Availability != state.AvailabilityObserved {
		t.Errorf("the billing evidence was disturbed: %+v", final.Baseline)
	}
	// The authorization and the request's identity remain auditable, and the
	// record states the evidence: a close was sent and the request is closed.
	if final.Approval == nil || final.Operation.PRNumber != rec.PRNumber {
		t.Error("the audit trail was not preserved")
	}
	if !final.Operation.Did(state.StepClosed) {
		t.Error("Burn's own closure was not recorded as its step")
	}
	if n := len(final.History); n == 0 || !strings.Contains(final.History[n-1].Note, "a close was sent") {
		t.Error("the history does not record what was done")
	}
	t.Logf("4. settled nothing, rolled back nothing; the run ended as %s", final.Phase)

	// Repeating it changes nothing further.
	again, err := b.Withdraw(ctx, id)
	if err != nil {
		t.Fatalf("a repeated withdrawal failed: %v", err)
	}
	if again.Revision != withdrawn.Revision {
		t.Errorf("a repeated withdrawal moved the record: %d -> %d", withdrawn.Revision, again.Revision)
	}
	if n := host.reached("ClosePullRequest"); n != 1 {
		t.Errorf("the host was asked to close %d times, want one", n)
	}
	t.Logf("5. repeated withdrawal: no further mutation (%d close sent)", host.reached("ClosePullRequest"))
}
