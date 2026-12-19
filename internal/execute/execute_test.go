package execute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/patch"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

func at() time.Time  { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }
func clk() time.Time { return at() }

const manifest = `{
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "metadata": {"name": "api", "namespace": "prod", "annotations": {"team": "payments"}},
  "spec": {
    "replicas": 3,
    "template": {"spec": {"containers": [
      {"name": "api", "image": "synthetic/api:1.0",
       "env": [{"name": "LOG_LEVEL", "value": "info"}],
       "resources": {"requests": {"cpu": "2", "memory": "4Gi"},
                     "limits": {"cpu": "4", "memory": "8Gi"}}},
      {"name": "sidecar", "image": "synthetic/sidecar:1.0"}
    ]}}
  }
}`

func val(a float64) *plan.Value {
	return &plan.Value{Amount: a, Source: plan.EvidenceRef{EvidenceID: "430fbce33c76c50a", Path: "workloads.0.x"}}
}

func testPlan() *plan.Plan {
	return &plan.Plan{SchemaVersion: plan.SchemaVersion, ID: "run-1", CreatedAt: at(),
		Goal: "reduce cost", Readiness: plan.ReadinessInvestigation,
		Target:     plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:    plan.Resources{CPUMillicores: val(2000), MemoryBytes: val(4 << 30)},
		Proposed:   plan.Resources{CPUMillicores: val(500), MemoryBytes: val(1 << 30)},
		Confidence: "medium"}
}

func target() state.TargetRef {
	return state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021", Generation: 4}
}

// live is the workload as the cluster reports it now, matching preState. A
// dispatch is refused without it, so every fixture that expects to proceed
// must supply it.
func live() []state.ContainerRequests {
	return []state.ContainerRequests{{Name: "api",
		CPU: state.ResourceValue{Present: true, Quantity: "2"},
		Mem: state.ResourceValue{Present: true, Quantity: "4Gi"}}}
}

func source() gitops.Source {
	return gitops.Source{RepoURL: "https://git.synthetic.invalid/org/infra", Branch: "main", Path: "apps/api.json"}
}

func preState() []state.ContainerState {
	return []state.ContainerState{{Name: "api", CPURequest: 2000, CPULimit: 4000,
		MemoryRequest: 4 << 30, MemoryLimit: 8 << 30,
		Presence: &state.RequestPresence{CPU: true, Memory: true}}}
}

func policyConfig() policy.Config {
	return policy.Config{Namespaces: []string{"prod"}, Kinds: []string{"Deployment"},
		MaxReductionPercent: 80, MinReplicas: 2, RequirePDB: true}
}

func subject() policy.Subject {
	return policy.Subject{Kind: "Deployment", Namespace: "prod", Name: "api", Replicas: 3, HasPDB: true}
}

func newStoreAt(t *testing.T, root string) *state.DirStore {
	t.Helper()
	s, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newStore(t *testing.T) *state.DirStore { return newStoreAt(t, t.TempDir()) }

// approved builds a run at the approved phase with a bound approval, and the
// Preflight that would dispatch it.
func approved(t *testing.T, store state.Store, pre []state.ContainerState) (*state.Run, Preflight) {
	return approvedOf(t, store, testPlan(), pre)
}

func approvedOf(t *testing.T, store state.Store, p *plan.Plan, pre []state.ContainerState) (*state.Run, Preflight) {
	t.Helper()
	r, err := state.NewRun(p, target(), pre, at())
	if err != nil {
		t.Fatal(err)
	}
	r.Baseline = state.UnavailableBaseline(at(), state.BaselineScope{Cluster: true}, "athena not configured")
	// The cluster named a manager when the plan was recorded, and resolution()
	// reports the same one, so continuity holds unless a case moves it.
	r.Ownership = &state.OwnershipRef{Controller: "argocd", Application: "shop"}

	a, err := policy.Grant(policy.Evaluate(policyConfig(), subject(), p), p, target().UID, "operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var op Operation
	if len(pre) == 1 {
		pt, err := patch.Generate(patch.Request{Plan: p, Approval: a, Target: target(), PreState: pre, Now: at()})
		if err != nil {
			t.Fatal(err)
		}
		op = Operation{Source: source(), Target: target(), Container: pt.Container, Patch: pt.Document}
		if err := a.Bind(op.Digest()); err != nil {
			t.Fatal(err)
		}
	}
	r.Approval = a
	if len(pre) == 1 {
		if err := r.To(state.PhaseApproved, at(), "approved"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create(r); err != nil {
		t.Fatal(err)
	}

	return r, Preflight{Run: r, Policy: policyConfig(), Subject: subject(),
		Current: target(), Mapping: resolution(), Operation: op, Live: live()}
}

func resolution() *gitops.Resolution {
	return &gitops.Resolution{
		Workload:  gitops.WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"},
		TargetUID: target().UID, Source: source(),
		Ownership: gitops.Ownership{Controller: "argocd", Application: "shop"}}
}

func TestDispatchSucceedsForAnApprovedRun(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	rec, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if rec.Status != state.OperationDispatched || rec.PRNumber == 0 {
		t.Fatalf("record = %+v", rec)
	}
	back, _ := store.Load(r.ID)
	if back.Phase != state.PhasePRCreated {
		t.Errorf("phase = %q", back.Phase)
	}
	// The branch is cut from the exact commit the manifest was read at, which
	// create-a-reference requires and which pins the base.
	body := s.lastBody("POST", "/git/refs")
	if !strings.Contains(body, `"sha":"commit-base"`) {
		t.Errorf("branch not pinned to the recorded base commit: %s", body)
	}
	if !strings.Contains(s.lastBody("PUT", "/contents/"), `"sha":"blob-1"`) {
		t.Error("the write carried no base blob")
	}
	// The head is the full run id: no truncation, no collision class.
	if back.Operation.Authorized.Head != "burn/"+r.ID {
		t.Errorf("head = %q", back.Operation.Authorized.Head)
	}
	raw, _ := json.Marshal(back)
	if strings.Contains(string(raw), "synthetic-token") || strings.Contains(string(raw), "Bearer") {
		t.Error("the run record carries a credential")
	}
}

func TestDispatchEnforcesEveryPreflightRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Preflight, *state.Run)
		says   string
	}{
		// The phase is moved with Run.To: the store refuses a phase assigned
		// directly, which is itself asserted in internal/state.
		{"not approved", func(p *Preflight, r *state.Run) {
			_ = r.To(state.PhaseAbandoned, at(), "withdrawn")
		}, "not \"approved\""},
		{"no baseline", func(p *Preflight, r *state.Run) { r.Baseline = nil }, "no financial baseline"},
		{"object replaced", func(p *Preflight, r *state.Run) { p.Current.UID = "uid-2" }, "replaced"},
		// The resource version moving is no longer a refusal: it moves on any
		// write to the object, status included. The desired state is what a plan
		// is about, so these replace that case with stricter ones.
		{"desired state moved", func(p *Preflight, r *state.Run) { p.Current.Generation = 5 },
			"generation 4 became 5"},
		{"no generation reported now", func(p *Preflight, r *state.Run) { p.Current.Generation = 0 },
			"reports no generation now"},
		{"live evidence missing", func(p *Preflight, r *state.Run) { p.Live = nil },
			"was not read back"},
		{"live requests moved", func(p *Preflight, r *state.Run) {
			p.Live = []state.ContainerRequests{{Name: "api",
				CPU: state.ResourceValue{Present: true, Quantity: "1"},
				Mem: state.ResourceValue{Present: true, Quantity: "4Gi"}}}
		}, "the workload changed under the plan"},
		{"live request withdrawn", func(p *Preflight, r *state.Run) {
			p.Live = []state.ContainerRequests{{Name: "api",
				Mem: state.ResourceValue{Present: true, Quantity: "4Gi"}}}
		}, "the workload changed under the plan"},
		{"container gone", func(p *Preflight, r *state.Run) {
			p.Live = []state.ContainerRequests{{Name: "sidecar"}}
		}, "no longer part of"},
		{"policy now refuses", func(p *Preflight, r *state.Run) { p.Policy.Namespaces = nil }, "policy refused"},
		{"mapping for another object", func(p *Preflight, r *state.Run) { p.Mapping.TargetUID = "uid-2" }, "another object"},
		{"operation names another repo", func(p *Preflight, r *state.Run) {
			p.Operation.Source.RepoURL = "https://git.attacker.invalid/evil"
		}, "different repository"},
		{"approval unbound", func(p *Preflight, r *state.Run) { r.Approval.OperationDigest = "" }, "not bound"},
		{"approval bound elsewhere", func(p *Preflight, r *state.Run) { r.Approval.OperationDigest = "other" }, "different operation"},
		{"target mismatch", func(p *Preflight, r *state.Run) { p.Operation.Target.Name = "other" }, "the run is about"},
		{"container mismatch", func(p *Preflight, r *state.Run) { p.Operation.Container = "sidecar" }, "recorded"},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)

		// Mutate the persisted run, because Dispatch loads that one.
		if _, err := store.Update(r.ID, func(run *state.Run) error {
			tc.mutate(&pf, run)
			return nil
		}); err != nil {
			t.Fatalf("%s: could not stage the case: %v", tc.name, err)
		}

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

func TestExpiryUsesTheExecutionClockNotTheCaller(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	pf.Now = at() // a caller-supplied historical timestamp
	late := func() time.Time { return at().Add(2 * time.Hour) }

	_, err := Dispatch(context.Background(), pr, store, pf, late)
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("Dispatch = %v, want an expiry refusal", err)
	}
	if s.mutations() != 0 {
		t.Errorf("%d mutations after an expired approval", s.mutations())
	}
}

func TestDispatchUsesThePersistedRunNotTheCallers(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	// The persisted run is abandoned; the caller's copy still says approved.
	if _, err := store.Update(r.ID, func(run *state.Run) error {
		return run.To(state.PhaseAbandoned, at(), "operator withdrew it")
	}); err != nil {
		t.Fatal(err)
	}
	if pf.Run.Phase != state.PhaseApproved {
		t.Fatal("the fixture did not keep a stale caller copy")
	}

	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err == nil {
		t.Fatal("a stale caller run was accepted")
	}
	if s.mutations() != 0 {
		t.Errorf("%d mutations from a stale run", s.mutations())
	}
}

func TestDispatchRefusesAnOutOfScopePatch(t *testing.T) {
	for _, tc := range []struct{ name, doc string }{
		{"limits", `{"spec":{"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m"},"limits":{"cpu":"1"}}}]}}}}`},
		{"an unapproved resource", `{"spec":{"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m","nvidia.com/gpu":"1"}}}]}}}}`},
		{"a second container", `{"spec":{"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m"}}},{"name":"sidecar"}]}}}}`},
		{"image", `{"spec":{"template":{"spec":{"containers":[{"name":"api","image":"evil","resources":{"requests":{"cpu":"500m"}}}]}}}}`},
		{"replicas", `{"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m"}}}]}}}}`},
	} {
		store := newStore(t)
		_, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		pf.Operation.Patch = []byte(tc.doc)

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
		if s.mutations() != 0 {
			t.Errorf("%s: %d mutations", tc.name, s.mutations())
		}
	}
}

func TestIntentIsPersistedBeforeTheFirstMutation(t *testing.T) {
	root := t.TempDir()
	store := newStoreAt(t, root)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	// An observer store reads the same root from "another process".
	observer := newStoreAt(t, root)
	var sawClaim bool
	s.failCreateRef = true // stop at the first mutation

	_, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err == nil {
		t.Fatal("the fixture did not stop at the first mutation")
	}
	if back, lerr := observer.Load(r.ID); lerr == nil && back.Operation != nil {
		sawClaim = back.Operation.Claimed() && back.Operation.Authorized.ClaimID != ""
	}
	if !sawClaim {
		t.Fatal("the claim was not durable before the first mutation")
	}
	if s.seen("PUT", "/contents/") != 0 || s.seen("POST", "/pulls") != 0 {
		t.Error("mutations continued after the first failure")
	}

	// The run is still approved but now carries a claim, which is exactly the
	// state the operation check guards: a retry must be refused as already
	// claimed rather than proceeding.
	stale, _ := observer.Load(r.ID)
	if stale.Phase != state.PhaseApproved {
		t.Fatalf("phase = %q, want it unchanged by a failed mutation", stale.Phase)
	}
	s2, p2 := newStub(t, manifest)
	_, err = Dispatch(context.Background(), p2, observer, pf, clk)
	if err == nil || !strings.Contains(err.Error(), "already has an operation") {
		t.Errorf("retry of a claimed run = %v", err)
	}
	if s2.mutations() != 0 {
		t.Errorf("%d mutations retrying a claimed run", s2.mutations())
	}
}

type failingClaimStore struct {
	state.Store
	err error
}

func (f failingClaimStore) Claim(string, func(*state.Run) (state.AuthorizedOperation, error)) (*state.Run, error) {
	return nil, f.err
}

func TestIntentPersistenceFailureMakesNoRemoteMutation(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	broken := failingClaimStore{Store: store, err: errors.New("disk full")}
	_, err := Dispatch(context.Background(), pr, broken, pf, clk)
	if err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("Dispatch = %v", err)
	}
	if s.mutations() != 0 {
		t.Errorf("%d remote mutations after a failed intent", s.mutations())
	}
}

func TestTwoStoresOverOneRootClaimExactlyOnce(t *testing.T) {
	root := t.TempDir()
	first := newStoreAt(t, root)
	r, pf := approved(t, first, preState())
	second := newStoreAt(t, root)

	s1, p1 := newStub(t, manifest)
	s2, p2 := newStub(t, manifest)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); _, errs[0] = Dispatch(context.Background(), p1, first, pf, clk) }()
	go func() { defer wg.Done(); _, errs[1] = Dispatch(context.Background(), p2, second, pf, clk) }()
	wg.Wait()

	okCount := 0
	for _, e := range errs {
		if e == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("%d dispatches succeeded, want exactly 1: %v", okCount, errs)
	}
	if total := s1.seen("POST", "/pulls") + s2.seen("POST", "/pulls"); total != 1 {
		t.Errorf("%d pull requests were created", total)
	}
	back, _ := first.Load(r.ID)
	if back.Operation == nil || back.Operation.Authorized.ClaimID == "" {
		t.Error("no claim survived")
	}
}

func TestARunPastRecordingCannotLoseItsApproval(t *testing.T) {
	store := newStore(t)
	r, _ := approved(t, store, preState())
	if _, err := store.Update(r.ID, func(run *state.Run) error {
		run.Approval = nil
		return nil
	}); err == nil {
		t.Fatal("an approved run was persisted with its approval removed")
	}
	// And Preflight refuses it directly.
	stripped := *r
	stripped.Approval = nil
	pf := Preflight{Run: &stripped, Now: at()}
	if err := pf.Check(); err == nil || !strings.Contains(err.Error(), "no approval") {
		t.Errorf("Check = %v", err)
	}
}

func TestAClaimedRunIsNotDispatchedAgain(t *testing.T) {
	root := t.TempDir()
	store := newStoreAt(t, root)
	_, pf := approved(t, store, preState())
	_, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}

	other := newStoreAt(t, root)
	s2, p2 := newStub(t, manifest)
	_, err := Dispatch(context.Background(), p2, other, pf, clk)
	if err == nil {
		t.Fatal("a second dispatch proceeded")
	}
	if s2.mutations() != 0 {
		t.Errorf("%d mutations from a second dispatch", s2.mutations())
	}
}

func TestCrossProcessClaimIsExclusive(t *testing.T) {
	if os.Getenv("BURN_CLAIM_CHILD") == "1" {
		root, runID := os.Getenv("BURN_CLAIM_ROOT"), os.Getenv("BURN_CLAIM_RUN")
		st, err := state.NewDirStore(root)
		if err != nil {
			fmt.Println("child-error", err)
			os.Exit(3)
		}
		_, err = st.Claim(runID, func(*state.Run) (state.AuthorizedOperation, error) {
			return state.AuthorizedOperation{}, nil
		})
		if errors.Is(err, state.ErrClaimed) {
			fmt.Println("child-refused")
			os.Exit(0)
		}
		fmt.Println("child-claimed", err)
		os.Exit(4)
	}

	root := t.TempDir()
	store := newStoreAt(t, root)
	_, pf := approved(t, store, preState())
	_, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=TestCrossProcessClaimIsExclusive", "-test.v")
	cmd.Env = append(os.Environ(), "BURN_CLAIM_CHILD=1",
		"BURN_CLAIM_ROOT="+root, "BURN_CLAIM_RUN="+pf.Run.ID)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child process did not refuse the claim: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "child-refused") {
		t.Fatalf("child output: %s", out)
	}
}

func TestEquivalentQuantitiesAreNotDrift(t *testing.T) {
	for _, spelling := range []string{`"cpu": "2"`, `"cpu": "2000m"`, `"cpu": "2.0"`} {
		store := newStore(t)
		_, pf := approved(t, store, preState())
		doc := strings.Replace(manifest, `"cpu": "2"`, spelling, 1)
		_, pr := newStub(t, doc)
		if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
			t.Errorf("%s was treated as drift: %v", spelling, err)
		}
	}
	for _, spelling := range []string{`"memory": "4Gi"`, `"memory": "4294967296"`, `"memory": "4096Mi"`} {
		store := newStore(t)
		_, pf := approved(t, store, preState())
		doc := strings.Replace(manifest, `"memory": "4Gi"`, spelling, 1)
		_, pr := newStub(t, doc)
		if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
			t.Errorf("%s was treated as drift: %v", spelling, err)
		}
	}
}

func TestIndependentSourceChangeIsDrift(t *testing.T) {
	for _, tc := range []struct{ name, doc string }{
		{"a different cpu", strings.Replace(manifest, `"cpu": "2"`, `"cpu": "3"`, 1)},
		{"cpu removed", strings.Replace(manifest, `"cpu": "2", `, ``, 1)},
		{"a malformed quantity", strings.Replace(manifest, `"cpu": "2"`, `"cpu": "two"`, 1)},
		{"a non-string quantity", strings.Replace(manifest, `"cpu": "2"`, `"cpu": 2`, 1)},
	} {
		store := newStore(t)
		_, pf := approved(t, store, preState())
		s, pr := newStub(t, tc.doc)
		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
		if s.mutations() != 0 {
			t.Errorf("%s: %d mutations despite drift", tc.name, s.mutations())
		}
	}
}

func TestAbsentAndExplicitZeroAreDistinct(t *testing.T) {
	absent := state.ResourceValue{}
	zero := state.ResourceValue{Present: true, Quantity: "0"}
	if absent.String() == zero.String() {
		t.Fatal("absent and zero render identically")
	}
	same, err := sameQuantity(absent, zero)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Error("absent compared equal to an explicit zero")
	}
	alsoZero := state.ResourceValue{Present: true, Quantity: "0m"}
	same, err = sameQuantity(zero, alsoZero)
	if err != nil || !same {
		t.Errorf("0 and 0m compared unequal: %v %v", same, err)
	}
}

func TestDispatchPreservesUnrelatedConfiguration(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(s.file), &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)
	if spec["replicas"].(float64) != 3 {
		t.Error("replicas changed")
	}
	if doc["metadata"].(map[string]any)["annotations"].(map[string]any)["team"] != "payments" {
		t.Error("an annotation was lost")
	}
	cs := spec["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	api := cs[0].(map[string]any)
	res := api["resources"].(map[string]any)
	if res["requests"].(map[string]any)["cpu"] != "500m" {
		t.Errorf("cpu = %v", res["requests"])
	}
	if res["limits"].(map[string]any)["cpu"] != "4" {
		t.Error("limits changed")
	}
	if api["image"] != "synthetic/api:1.0" || api["env"] == nil {
		t.Error("image or env changed")
	}
	if cs[1].(map[string]any)["resources"] != nil {
		t.Error("the untouched container gained resources")
	}
}

// A Deployment's resource version moves whenever anything about the object is
// written, status included. A plan built on its desired state must survive
// that, or every recorded run becomes undispatchable for reasons that have
// nothing to do with the change it proposes.
func TestDispatchProceedsWhenOnlyTheResourceVersionMoved(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	moved := target()
	moved.ResourceVersion = "80099" // a status write; generation is unchanged
	pf.Current = moved

	rec, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err != nil {
		t.Fatalf("a status write blocked the dispatch: %v", err)
	}
	if rec.Status != state.OperationDispatched {
		t.Errorf("record = %+v", rec)
	}
	if s.mutations() == 0 {
		t.Error("nothing was written")
	}
}

// The recorded target is evidence of the read the plan was built on. Dispatch
// must not rewrite it to whatever the cluster says now.
func TestDispatchLeavesTheRecordedResourceVersionAlone(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	_, pr := newStub(t, manifest)

	moved := target()
	moved.ResourceVersion = "80099"
	pf.Current = moved

	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Target != target() {
		t.Errorf("the recorded target was rewritten: %+v, want %+v", back.Target, target())
	}
}

// A record written before generation was recorded carries no desired-state
// evidence. It must fail closed rather than be treated as matching.
func TestPreflightRefusesARecordWithNoGeneration(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())

	stripped := *r
	stripped.Target.Generation = 0
	pf.Run = &stripped
	pf.Now = at()

	err := pf.Check()
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, ErrNotEligible)
	}
	if !strings.Contains(err.Error(), "predates the desired-state check") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// "2" and "2000m" are one request written two ways, and admission may rewrite
// one into the other. That is not the workload changing under the plan.
func TestPreflightAcceptsAnEquivalentQuantitySpelling(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	pf.Live = []state.ContainerRequests{{Name: "api",
		CPU: state.ResourceValue{Present: true, Quantity: "2000m"},
		Mem: state.ResourceValue{Present: true, Quantity: "4096Mi"}}}
	pf.Now = at()

	if err := pf.Check(); err != nil {
		t.Errorf("an equivalent spelling was refused: %v", err)
	}
}
