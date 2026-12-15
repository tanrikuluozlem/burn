package execute

import (
	"context"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// dispatched runs a successful dispatch and returns everything needed to
// reconcile it afterwards.
func dispatched(t *testing.T) (*state.Run, *state.DirStore, *stub, *httpProvider) {
	t.Helper()
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return back, store, s, pr
}

// claimedOnly stops a dispatch at a chosen step, leaving a claim and whatever
// remote artifacts that step produced.
func claimedOnly(t *testing.T, stopAt string) (*state.Run, *state.DirStore, *stub, *httpProvider) {
	t.Helper()
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	switch stopAt {
	case "branch":
		s.failCreateRef = true
	case "commit":
		s.failWrite = true
	case "pr":
		s.failOpenPR = true
	case "pr-refused":
		s.refuseOpenPR = true
	}
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err == nil {
		t.Fatalf("the dispatch was expected to stop at %s", stopAt)
	}
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return back, store, s, pr
}

func reconcile(t *testing.T, pr Provider, store state.Store, id string) *Reconciliation {
	t.Helper()
	res, err := Reconcile(context.Background(), pr, store, id, clk)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func TestReconcileVerifiesAnOwnedPullRequest(t *testing.T) {
	r, store, s, pr := dispatched(t)
	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingVerified {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	// Reconciliation is read-only remotely.
	if s.mutations() != 3 {
		t.Errorf("reconciling made %d extra mutations", s.mutations()-3)
	}
	// And it is recorded as an observation, not as the owner's progress.
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Operation.Observed == nil || back.Operation.Observed.Finding != string(FindingVerified) {
		t.Fatalf("observation = %+v", back.Operation.Observed)
	}
	if back.Operation.Authorized.ClaimID != r.Operation.Authorized.ClaimID {
		t.Error("reconciliation changed the claim")
	}
}

func TestReconcileRefusesForeignArtifacts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PullRequest)
		says   string
	}{
		{"another base", func(p *PullRequest) { p.Base = "release" }, "base"},
		{"another repository", func(p *PullRequest) { p.RepoURL = "https://git.attacker.invalid/evil" }, "not"},
		{"an unauthorized path", func(p *PullRequest) { p.Files = []string{"apps/api.json", "secrets/prod.json"} }, "does not authorize"},
		{"another head", func(p *PullRequest) { p.Head = "burn/someone-else" }, "head"},
	} {
		r, store, s, pr := dispatched(t)
		s.mutatePR(r.Operation.Authorized.Head, tc.mutate)

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingForeign {
			t.Errorf("%s: finding = %q (%s)", tc.name, res.Finding, res.Detail)
			continue
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestIncompleteIdentityIsNotVerified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PullRequest)
		says   string
	}{
		{"no repository", func(p *PullRequest) { p.RepoURL = "" }, "which repository"},
		{"no base", func(p *PullRequest) { p.Base = "" }, "which base branch"},
		{"no head", func(p *PullRequest) { p.Head = "" }, "which head branch"},
		{"no head commit", func(p *PullRequest) { p.HeadSHA = "" }, "which commit"},
		{"no url", func(p *PullRequest) { p.URL = "" }, "its own url"},
		{"no number", func(p *PullRequest) { p.Number = 0 }, "no number"},
		{"no known files", func(p *PullRequest) { p.Files = nil }, "changed files are unknown"},
	} {
		r, store, s, pr := dispatched(t)
		s.mutatePR(r.Operation.Authorized.Head, tc.mutate)

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingUnknown {
			t.Errorf("%s: finding = %q (%s)", tc.name, res.Finding, res.Detail)
			continue
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestContentDecidesOwnershipNotThePath(t *testing.T) {
	// Someone edited the same manifest to a different request. The path is
	// right, the branch is right, the values are not the approved ones.
	unauthorized := strings.Replace(manifest, `"cpu": "2"`, `"cpu": "1500m"`, 1)
	// The authorized change plus an unrelated edit inside the same file.
	alsoTouched := strings.Replace(manifest, `"replicas": 3`, `"replicas": 1`, 1)

	for _, tc := range []struct {
		name, content, says string
	}{
		{"unauthorized resource values", unauthorized, "not this operation's change"},
		{"unrelated changes in the manifest", alsoTouched, "not this operation's change"},
	} {
		r, store, s, pr := dispatched(t)
		s.setContentAt(s.headOf(r.Operation.Authorized.Head), tc.content)

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingConflicting {
			t.Errorf("%s: finding = %q (%s)", tc.name, res.Finding, res.Detail)
			continue
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestWrongAncestryIsNotVerified(t *testing.T) {
	r, store, s, pr := dispatched(t)
	head := s.headOf(r.Operation.Authorized.Head)
	s.detach(head, "commit-unrelated")

	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingConflicting {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	if !strings.Contains(res.Detail, "does not descend") {
		t.Errorf("detail = %q", res.Detail)
	}
}

func TestClosedUnmergedRequestIsNotADispatch(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.mutatePR(r.Operation.Authorized.Head, func(p *PullRequest) { p.Closed = true })

	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingClosedUnmerged {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	for _, want := range []string{
		"carries exactly the authorized change",
		"THIS REQUEST did not deliver it",
		"not evidence that the change never landed",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail does not say %q: %q", want, res.Detail)
		}
	}
	// A merged one, by contrast, is the authorized change having landed.
	r2, store2, s2, pr2 := dispatched(t)
	s2.mutatePR(r2.Operation.Authorized.Head, func(p *PullRequest) { p.Closed, p.Merged = true, true })
	if res2 := reconcile(t, pr2, store2, r2.ID); res2.Finding != FindingMerged {
		t.Fatalf("merged request = %q: %s", res2.Finding, res2.Detail)
	}
}

func TestMissingContentEvidenceStaysUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*stub, string)
		says   string
	}{
		{"the manifest could not be read", func(s *stub, head string) { s.readAtErr = true }, "could not be read"},
		{"the manifest came back empty", func(s *stub, head string) { s.setContentAt(head, "") }, "came back empty"},
		{"the comparison failed", func(s *stub, head string) { s.compareErr = true }, "could not be established"},
	} {
		r, store, s, pr := dispatched(t)
		tc.break_(s, s.headOf(r.Operation.Authorized.Head))

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingUnknown {
			t.Errorf("%s: finding = %q (%s)", tc.name, res.Finding, res.Detail)
			continue
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestBranchAtTheBaseCommitIsNotAttributed(t *testing.T) {
	r, store, _, pr := claimedOnly(t, "commit")
	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingUnknown {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	for _, want := range []string{"carries none of this operation's content", "says who created it"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail does not say %q: %q", want, res.Detail)
		}
	}
}

func TestABranchIsNotAttributedWithoutItsChangeScope(t *testing.T) {
	r, store, _, pr := claimedOnly(t, "pr")
	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingUnknown {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	for _, want := range []string{
		"holds exactly this operation's authorized content",
		"what ELSE the branch changes",
		"capability the provider does not have",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail does not say %q: %q", want, res.Detail)
		}
	}
	if res.HeadCommit == "" {
		t.Error("the head commit was not reported")
	}

	// Something else on the same branch is a contradiction, not an unknown.
	r2, store2, s2, pr2 := claimedOnly(t, "pr")
	s2.setContentAt(s2.headOf(r2.Operation.Authorized.Head), strings.Replace(manifest, `"cpu": "2"`, `"cpu": "3"`, 1))
	res2 := reconcile(t, pr2, store2, r2.ID)
	if res2.Finding != FindingConflicting {
		t.Fatalf("foreign content = %q: %s", res2.Finding, res2.Detail)
	}
}

func TestDefinitiveRefusalPreservesEarlierSideEffects(t *testing.T) {
	r, store, s, pr := claimedOnly(t, "pr-refused")
	if s.seen("POST", "/git/refs") != 1 || s.seen("PUT", "/contents/") != 1 {
		t.Fatalf("the fixture did not reach the pull request step")
	}
	if !r.Operation.Claimed() {
		t.Error("a definitive refusal cleared the claim")
	}
	if !r.Operation.Did(state.StepBranch) || !r.Operation.Did(state.StepCommit) {
		t.Errorf("completed steps = %v", r.Operation.Completed)
	}
	// The branch and the commit are observable; what else the branch holds is
	// not, so the branch is reported and not attributed.
	if res := reconcile(t, pr, store, r.ID); res.Finding != FindingUnknown {
		t.Errorf("finding = %q, want unknown: %s", res.Finding, res.Detail)
	}
}

func TestNoArtifactIsNotACleanSlate(t *testing.T) {
	r, store, s, pr := dispatched(t)
	// Somebody closed the request and deleted the branch.
	s.mu.Lock()
	delete(s.prs, r.Operation.Authorized.Head)
	delete(s.refs, r.Operation.Authorized.Head)
	s.mu.Unlock()

	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingNoArtifact {
		t.Fatalf("finding = %q", res.Finding)
	}
	for _, want := range []string{"not evidence", "deleted", "operator decides"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail does not say %q: %q", want, res.Detail)
		}
	}
	// And it does not re-enable dispatch.
	_, pf := approved(t, newStore(t), preState())
	pf.Run = r
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err == nil {
		t.Error("a run with no observable artifact was dispatched again")
	}
}

func TestUnansweredQuestionsStayUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*stub)
		says   string
	}{
		{"the request query failed", func(s *stub) { s.findPRErr = true }, "pull request could not be queried"},
		{"the branch query failed", func(s *stub) { s.getRefErr = true }, "head branch could not be queried"},
	} {
		r, store, s, pr := dispatched(t)
		s.mu.Lock()
		delete(s.prs, r.Operation.Authorized.Head)
		s.mu.Unlock()
		tc.break_(s)

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingUnknown {
			t.Errorf("%s: finding = %q", tc.name, res.Finding)
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestReconcileUsesThePersistedDestination(t *testing.T) {
	r, store, _, pr := dispatched(t)
	if r.Operation.Authorized.RepoURL != source().RepoURL ||
		r.Operation.Authorized.Path != source().Path {
		t.Fatalf("authorized destination = %+v", r.Operation.Authorized)
	}
	reconcile(t, pr, store, r.ID)
	// Reconcile's signature takes no Source at all.
	var _ func(context.Context, Provider, state.Store, string, Clock) (*Reconciliation, error) = Reconcile
}

// A changed-file list that may be truncated cannot establish that a
// request changes nothing else.
//
// GitHub caps the list at 3000 entries and caps it silently, so a truncated
// list containing only the authorized path is byte-for-byte what a clean
// request looks like. The provider says whether it could establish the whole
// list; reconciliation refuses to attribute without that.
func TestATruncatedChangedFileListIsNotVerified(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.mutatePR(r.Operation.Authorized.Head, func(p *PullRequest) {
		// Only the authorized path, and the provider could not establish
		// that this is the whole list.
		p.Files, p.FilesComplete = []string{"apps/api.json"}, false
	})

	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingUnknown {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	for _, want := range []string{"changed-file list is incomplete", "changes nothing but apps/api.json"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail does not say %q: %q", want, res.Detail)
		}
	}
}
