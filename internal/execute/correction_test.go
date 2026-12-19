package execute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// duringRead runs f after the manifest has been read, which is inside the
// window between the first authorization check and the claim. The window is
// real: reading the source is a remote call.
type duringRead struct {
	Provider
	f func()
}

func (d duringRead) ReadFile(ctx context.Context, src gitops.Source) (*File, error) {
	file, err := d.Provider.ReadFile(ctx, src)
	d.f()
	return file, err
}

// expiring is inside the approval window on its first reading and past it on
// every later one, which is what a slow source read looks like to the clock.
func expiring() Clock {
	var n int
	return func() time.Time {
		n++
		if n == 1 {
			return at()
		}
		return at().Add(2 * time.Hour)
	}
}

func TestAuthorizationIsRevalidatedInsideTheClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage func(store *state.DirStore, id string) error
		clock Clock
		says  string
	}{
		{
			name: "the approval is rebound to another operation",
			stage: func(store *state.DirStore, id string) error {
				_, err := store.Update(id, func(r *state.Run) error {
					r.Approval.OperationDigest = "some-other-operation"
					return nil
				})
				return err
			},
			clock: clk,
			says:  "different operation",
		},
		{
			name: "the approval is withdrawn",
			stage: func(store *state.DirStore, id string) error {
				_, err := store.Update(id, func(r *state.Run) error {
					r.Approval.OperationDigest = ""
					return nil
				})
				return err
			},
			clock: clk,
			says:  "not bound to an operation",
		},
		{
			name: "the run is abandoned",
			stage: func(store *state.DirStore, id string) error {
				_, err := store.Update(id, func(r *state.Run) error {
					return r.To(state.PhaseAbandoned, at(), "withdrawn")
				})
				return err
			},
			clock: clk,
			says:  `not "approved"`,
		},
		{
			name:  "the approval expires while the source is being read",
			stage: func(*state.DirStore, string) error { return nil },
			clock: expiring(),
			says:  "expired",
		},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)

		var stageErr error
		gated := duringRead{Provider: pr, f: func() { stageErr = tc.stage(store, r.ID) }}

		_, err := Dispatch(context.Background(), gated, store, pf, tc.clock)
		if stageErr != nil {
			t.Fatalf("%s: could not stage the case: %v", tc.name, stageErr)
		}
		if err == nil {
			t.Errorf("%s: Dispatch proceeded", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), "nothing was sent") {
			t.Errorf("%s: the error does not say the intent was not persisted: %v", tc.name, err)
		}
		if s.mutations() != 0 {
			t.Errorf("%s: %d remote mutations were made", tc.name, s.mutations())
		}
		back, lerr := store.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Operation != nil {
			t.Errorf("%s: an operation was claimed anyway: %+v", tc.name, back.Operation)
		}
	}
}

func TestARunClaimedDuringPreparationIsNotClaimedAgain(t *testing.T) {
	root := t.TempDir()
	store := newStoreAt(t, root)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	other := newStoreAt(t, root)

	first := make(chan struct{})
	gated := duringRead{Provider: pr, f: func() {
		select {
		case <-first:
			return // only the first read races
		default:
			close(first)
		}
		s2, p2 := newStub(t, manifest)
		if _, err := Dispatch(context.Background(), p2, other, pf, clk); err != nil {
			t.Errorf("the racing dispatch failed: %v", err)
		}
		_ = s2
	}}

	_, err := Dispatch(context.Background(), gated, store, pf, clk)
	if err == nil {
		t.Fatal("a run claimed during preparation was claimed again")
	}
	if s.mutations() != 0 {
		t.Errorf("%d mutations after losing the claim", s.mutations())
	}
}

type nilPR struct{ Provider }

func (nilPR) OpenPullRequest(context.Context, gitops.Source, string, string, string) (*PullRequest, error) {
	return nil, nil
}

func TestMalformedSuccessIsNotADispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*stub)
		wrap func(Provider) Provider
		says string
	}{
		{"no pull request at all", nil, func(p Provider) Provider { return nilPR{p} }, "returned no pull request"},
		{"no number", func(s *stub) { s.badPR = func(p *PullRequest) { p.Number = 0 } }, nil, "no number"},
		{"no url", func(s *stub) { s.badPR = func(p *PullRequest) { p.URL = "" } }, nil, "no url"},
		{"no head", func(s *stub) { s.badPR = func(p *PullRequest) { p.Head = "" } }, nil, "carries no head branch"},
		{"another head", func(s *stub) { s.badPR = func(p *PullRequest) { p.Head = "burn/other" } }, nil, "is from"},
		{"another base", func(s *stub) { s.badPR = func(p *PullRequest) { p.Base = "release" } }, nil, "targets"},
		{"merged on creation", func(s *stub) { s.badPR = func(p *PullRequest) { p.Merged = true } }, nil, "merged at the moment"},
		{"closed on creation", func(s *stub) { s.badPR = func(p *PullRequest) { p.Closed = true } }, nil, "closed at the moment"},
		{"no commit identity", func(s *stub) { s.noCommit = true }, nil, "without returning a commit identity"},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		if tc.set != nil {
			tc.set(s)
		}
		var p Provider = pr
		if tc.wrap != nil {
			p = tc.wrap(pr)
		}

		_, err := Dispatch(context.Background(), p, store, pf, clk)
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Errorf("%s: Dispatch = %v, want an ambiguous outcome", tc.name, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		// The claim survives so the operation stays recoverable, and the run
		// is not recorded as dispatched on an answer that could not be read.
		back, lerr := store.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Operation == nil || !back.Operation.Claimed() {
			t.Errorf("%s: the claim did not survive: %+v", tc.name, back.Operation)
		}
		if back.Phase != state.PhaseApproved {
			t.Errorf("%s: phase = %q", tc.name, back.Phase)
		}
	}
}

// failingStore fails the nth UpdateOwned, which is how a local persistence
// failure is placed exactly after a remote step has succeeded.
type failingStore struct {
	*state.DirStore
	mu     sync.Mutex
	n      int
	failAt int
}

func (f *failingStore) UpdateOwned(id, claimID string, change func(*state.Run) error) (*state.Run, error) {
	f.mu.Lock()
	f.n++
	n := f.n
	f.mu.Unlock()
	if n == f.failAt {
		return nil, fmt.Errorf("synthetic persistence failure")
	}
	return f.DirStore.UpdateOwned(id, claimID, change)
}

func TestRemoteSuccessWithLocalPersistenceFailureStops(t *testing.T) {
	for _, tc := range []struct {
		name              string
		failAt            int
		refs, puts, pulls int
		says              string
		step              string
	}{
		{"after the branch", 1, 1, 0, 0, "was created at", state.StepBranch},
		{"after the commit", 2, 1, 1, 0, "was written to", state.StepCommit},
		{"after the pull request", 3, 1, 1, 1, "could not be updated", state.StepPullRequest},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		broken := &failingStore{DirStore: store, failAt: tc.failAt}

		_, err := Dispatch(context.Background(), pr, broken, pf, clk)
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Errorf("%s: Dispatch = %v, want an ambiguous outcome", tc.name, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := s.seen("POST", "/git/refs"); got != tc.refs {
			t.Errorf("%s: %d branch requests, want %d", tc.name, got, tc.refs)
		}
		if got := s.seen("PUT", "/contents/"); got != tc.puts {
			t.Errorf("%s: %d writes, want %d", tc.name, got, tc.puts)
		}
		if got := s.seen("POST", "/pulls"); got != tc.pulls {
			t.Errorf("%s: %d pull requests, want %d", tc.name, got, tc.pulls)
		}

		back, lerr := store.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Operation == nil || !back.Operation.Claimed() {
			t.Fatalf("%s: the claim did not survive: %+v", tc.name, back.Operation)
		}
		// The step whose record failed is the one that is missing; every
		// earlier one is on disk.
		if back.Operation.Did(tc.step) {
			t.Errorf("%s: %s was recorded even though persisting it failed", tc.name, tc.step)
		}
		if tc.failAt > 1 && !back.Operation.Did(state.StepBranch) {
			t.Errorf("%s: the branch step was lost: %v", tc.name, back.Operation.Completed)
		}
	}
}

func TestEachRemoteStepIsRecordedBeforeTheNext(t *testing.T) {
	root := t.TempDir()
	store := newStoreAt(t, root)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	observer := newStoreAt(t, root)

	s.failOpenPR = true
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err == nil {
		t.Fatal("the fixture did not stop at the pull request")
	}
	back, err := observer.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Operation.Did(state.StepBranch) || !back.Operation.Did(state.StepCommit) {
		t.Fatalf("completed steps = %v", back.Operation.Completed)
	}
	if back.Operation.Did(state.StepPullRequest) {
		t.Error("a pull request step was recorded without one being opened")
	}
	if back.Operation.CommitSHA == "" {
		t.Error("the commit that landed was not recorded")
	}
}

// gated blocks inside the reconciliation's first remote question, which is
// after the observation's view of the record has been taken and before it is
// written back.
type gated struct {
	Provider
	entered, release chan struct{}
}

func (g gated) FindPullRequest(ctx context.Context, src gitops.Source, head string) (*PullRequest, error) {
	close(g.entered)
	<-g.release
	return g.Provider.FindPullRequest(ctx, src, head)
}

func TestStaleObservationsAreRefused(t *testing.T) {
	r, store, _, pr := claimedOnly(t, "pr")
	claim := r.Operation.Authorized.ClaimID

	g := gated{Provider: pr, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := Reconcile(context.Background(), g, store, r.ID, clk)
		done <- err
	}()

	// The observation has read the record. Now the owner finishes the work
	// the observation is about to report as unfinished.
	<-g.entered
	if _, err := store.UpdateOwned(r.ID, claim, func(run *state.Run) error {
		run.Operation.Status = state.OperationDispatched
		run.Operation.Completed = append(run.Operation.Completed, state.StepPullRequest)
		run.Operation.PRNumber = 99
		run.Operation.PRURL = "https://pr.invalid/99"
		return run.To(state.PhasePRCreated, at(), "pull request")
	}); err != nil {
		t.Fatalf("the owner could not record its own progress: %v", err)
	}
	close(g.release)

	err := <-done
	if !errors.Is(err, state.ErrStaleObservation) {
		t.Fatalf("Reconcile = %v, want a stale observation", err)
	}
	back, lerr := store.Load(r.ID)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if back.Operation.Status != state.OperationDispatched || back.Operation.PRURL != "https://pr.invalid/99" {
		t.Errorf("a stale observation overwrote the owner's progress: %+v", back.Operation)
	}
	if back.Operation.Observed != nil {
		t.Errorf("a stale observation was recorded: %+v", back.Operation.Observed)
	}
}

func patchDoc(requests map[string]any) []byte {
	raw, err := json.Marshal(map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{
				"name":      "api",
				"resources": map[string]any{"requests": requests},
			}},
		}}},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// approvedWith records a run whose approval is bound to an operation carrying
// exactly this patch, so the only thing left that can refuse the change is
// the binding between the patch and the plan policy evaluated.
func approvedWith(t *testing.T, store state.Store, document []byte) (*state.Run, Preflight) {
	t.Helper()
	p := testPlan()
	r, err := state.NewRun(p, target(), preState(), at())
	if err != nil {
		t.Fatal(err)
	}
	r.Baseline = state.UnavailableBaseline(at(), state.BaselineScope{Cluster: true}, "athena not configured")
	r.Ownership = &state.OwnershipRef{Controller: "argocd", Application: "shop"}

	a, err := policy.Grant(policy.Evaluate(policyConfig(), subject(), p), p, target().UID, "operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	op := Operation{Source: source(), Target: target(), Container: "api", Patch: document}
	if err := a.Bind(op.Digest()); err != nil {
		t.Fatal(err)
	}
	r.Approval = a
	if err := r.To(state.PhaseApproved, at(), "approved"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(r); err != nil {
		t.Fatal(err)
	}
	res := &gitops.Resolution{Workload: gitops.WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"},
		TargetUID: target().UID, Source: source(),
		Ownership: gitops.Ownership{Controller: "argocd", Application: "shop"}}
	return r, Preflight{Run: r, Policy: policyConfig(), Subject: subject(), Live: live(),
		Current: target(), Mapping: res, Operation: op}
}

func TestPatchMustCarryThePlansNumbers(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  []byte
		says string
	}{
		{"a different cpu request", patchDoc(map[string]any{"cpu": "250m", "memory": "1Gi"}),
			"the approved plan proposes 500m"},
		{"a different memory request", patchDoc(map[string]any{"cpu": "500m", "memory": "2Gi"}),
			"the approved plan proposes 1Gi"},
		{"a proposal the patch drops", patchDoc(map[string]any{"cpu": "500m"}),
			"the plan proposes a memory request that the patch does not set"},
		{"an explicit null", patchDoc(map[string]any{"cpu": nil, "memory": "1Gi"}),
			"sets the cpu request to null"},
		{"a negative request", patchDoc(map[string]any{"cpu": "-500m", "memory": "1Gi"}),
			"asks for a cpu request of -500m"},
		{"a malformed quantity", patchDoc(map[string]any{"cpu": "five hundred", "memory": "1Gi"}),
			"not a valid quantity"},
		{"a request that is not a string", patchDoc(map[string]any{"cpu": 500, "memory": "1Gi"}),
			"not a quantity string"},
		{"a resource outside the scope", patchDoc(map[string]any{"cpu": "500m", "memory": "1Gi",
			"ephemeral-storage": "1Gi"}), "only cpu and memory are in scope"},
		{"duplicate keys in the patch",
			[]byte(`{"spec":{"template":{"spec":{"containers":[{"name":"api","resources":{"requests":` +
				`{"cpu":"500m","cpu":"4","memory":"1Gi"}}}]}}}}`), `names "cpu" twice`},
	} {
		store := newStore(t)
		_, pf := approvedWith(t, store, tc.doc)
		s, pr := newStub(t, manifest)

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if err == nil {
			t.Errorf("%s: Dispatch proceeded", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if s.mutations() != 0 {
			t.Errorf("%s: %d remote mutations were made", tc.name, s.mutations())
		}
	}
}

func TestEquivalentPatchSpellingsAreAccepted(t *testing.T) {
	store := newStore(t)
	_, pf := approvedWith(t, store, patchDoc(map[string]any{"cpu": "0.5", "memory": "1073741824"}))
	s, pr := newStub(t, manifest)

	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("Dispatch = %v", err)
	}
	if !strings.Contains(s.file, `"cpu": "0.5"`) {
		t.Errorf("the written manifest does not carry the patch's own spelling: %s", s.file)
	}
}

func TestDuplicateKeysInTheManifestAreRefused(t *testing.T) {
	doubled := strings.Replace(manifest,
		`"resources": {"requests": {"cpu": "2", "memory": "4Gi"},`,
		`"resources": {"requests": {"cpu": "2", "cpu": "8", "memory": "4Gi"},`, 1)
	if doubled == manifest {
		t.Fatal("the fixture did not change")
	}
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, doubled)

	_, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err == nil || !strings.Contains(err.Error(), `names "cpu" twice`) {
		t.Fatalf("Dispatch = %v", err)
	}
	if s.mutations() != 0 {
		t.Errorf("%d remote mutations were made", s.mutations())
	}
}

func TestLargeUnrelatedNumbersArePreservedExactly(t *testing.T) {
	const big = "9007199254740993" // 2^53 + 1
	precise := strings.Replace(manifest,
		`"metadata": {"name": "api", "namespace": "prod",`,
		`"metadata": {"generation": `+big+`, "name": "api", "namespace": "prod",`, 1)
	if precise == manifest {
		t.Fatal("the fixture did not change")
	}
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, precise)

	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.file, big) {
		t.Errorf("the written manifest lost the exact value %s:\n%s", big, s.file)
	}
	if !strings.Contains(s.file, `"cpu": "500m"`) {
		t.Errorf("the authorized change was not written: %s", s.file)
	}
}
