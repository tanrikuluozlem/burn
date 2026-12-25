package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/github"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// Synthetic. Never a real credential.
const syntheticToken = "ghp_SYNTHETICcredentialFORtestsONLY00000"

func at() time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) }

func target() state.TargetRef {
	return state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021"}
}

func source() gitops.Source {
	return gitops.Source{RepoURL: "https://github.com/org/infra", Branch: "main", Path: "apps/api.json"}
}

func mapping() gitops.Config {
	return gitops.Config{Rules: []gitops.Rule{{
		Workload: gitops.WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"},
		Source:   source(),
	}}}
}

func goodConfig(root string) Config {
	return Config{
		StateRoot: root,
		Token:     github.NewSecret(syntheticToken),
		Mapping:   mapping(),
		Operator:  "operator@synthetic.invalid",
	}
}

func testPlan() *plan.Plan {
	return &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		Goal:          "reduce over-provisioned requests",
		Readiness:     plan.ReadinessInvestigation,
		Confidence:    "medium",
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:       plan.Resources{CPUMillicores: &plan.Value{Amount: 2000}},
		Proposed:      plan.Resources{CPUMillicores: &plan.Value{Amount: 1500}},
	}
}

// dispatched persists a run carrying an authorized operation, which is the
// state the evidence paths read from.
func dispatched(t *testing.T, root string) (*state.DirStore, string) {
	t.Helper()
	return dispatchedTo(t, root, source())
}

func dispatchedTo(t *testing.T, root string, dst gitops.Source) (*state.DirStore, string) {
	t.Helper()
	store, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	p := testPlan()
	run, err := state.NewRun(p, target(), []state.ContainerState{{Name: "api", CPURequest: 2000}}, at())
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Config{Namespaces: []string{"prod"}, Kinds: []string{"Deployment"},
		MaxReductionPercent: 50, MinReplicas: 2}
	subj := policy.Subject{Kind: "Deployment", Namespace: "prod", Name: "api", Replicas: 3}
	approval, err := policy.Grant(policy.Evaluate(pol, subj, p), p, target().UID,
		"operator@synthetic.invalid", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := approval.Bind("digest-1"); err != nil {
		t.Fatal(err)
	}
	run.Approval = approval
	if err := run.To(state.PhaseApproved, at(), "approved"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	_, err = store.Claim(run.ID, func(r *state.Run) (state.AuthorizedOperation, error) {
		return state.AuthorizedOperation{
			Digest: "digest-1", PlanHash: r.PlanHash,
			RepoURL: dst.RepoURL, Base: dst.Branch, Path: dst.Path,
			Head: execute.BranchName(r.ID), Target: r.Target, Container: "api",
			BaseCommit:    "1111111111111111111111111111111111111111",
			BlobSHA:       "2222222222222222222222222222222222222222",
			PatchSHA256:   strings.Repeat("a", 64),
			ContentSHA256: strings.Repeat("b", 64),
			Expected: state.ResourceDelta{Changed: []string{"cpu"},
				CPUFrom: state.ResourceValue{Present: true, Quantity: "2"},
				CPUTo:   state.ResourceValue{Present: true, Quantity: "1500m"}},
			ClaimID: "claim-1", ClaimedAt: at(), Attempt: 1,
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, run.ID
}

// fakeReader answers with one workload and records every question asked.
type fakeReader struct {
	w     *rollout.Workload
	err   error
	asked []state.TargetRef
}

func (f *fakeReader) ReadWorkload(_ context.Context, ref state.TargetRef) (*rollout.Workload, error) {
	f.asked = append(f.asked, ref)
	return f.w, f.err
}

func carrying(uid string) *rollout.Workload {
	n := int32(3)
	return &rollout.Workload{
		Kind: "Deployment", Namespace: "prod", Name: "api", UID: uid,
		ResourceVersion: "80022", Generation: 4, ObservedGeneration: 4,
		DesiredReplicas: &n, StatusReplicas: 3, UpdatedReplicas: 3,
		ReadyReplicas: 3, AvailableReplicas: 3, UpdateStrategy: "RollingUpdate",
		Containers: []rollout.Container{{Name: "api", Requests: map[string]string{"cpu": "1500m"}}},
	}
}

type refusingProvider struct{ asked []gitops.Source }

func (p *refusingProvider) record(s gitops.Source) error {
	p.asked = append(p.asked, s)
	return fmt.Errorf("%w: synthetic provider refuses", execute.ErrRemoteRefused)
}
func (p *refusingProvider) ReadFile(_ context.Context, s gitops.Source) (*execute.File, error) {
	return nil, p.record(s)
}
func (p *refusingProvider) ReadFileAt(_ context.Context, s gitops.Source, _ string) (*execute.File, error) {
	return nil, p.record(s)
}
func (p *refusingProvider) GetRef(_ context.Context, s gitops.Source, _ string) (string, bool, error) {
	return "", false, p.record(s)
}
func (p *refusingProvider) FindPullRequest(_ context.Context, s gitops.Source, _ string) (*execute.PullRequest, error) {
	return nil, p.record(s)
}
func (p *refusingProvider) IsAncestor(_ context.Context, s gitops.Source, _, _ string) (bool, error) {
	return false, p.record(s)
}
func (p *refusingProvider) Compare(_ context.Context, s gitops.Source, _, _ string) (*execute.Diff, error) {
	return nil, p.record(s)
}
func (p *refusingProvider) RequireWriterIsolation(_ context.Context, s gitops.Source, _ string) error {
	return p.record(s)
}
func (p *refusingProvider) CreateBranch(_ context.Context, s gitops.Source, _, _ string) error {
	return p.record(s)
}
func (p *refusingProvider) WriteFile(_ context.Context, s gitops.Source, _, _ string, _ []byte, _, _ string) (string, error) {
	return "", p.record(s)
}
func (p *refusingProvider) ClosePullRequest(_ context.Context, s gitops.Source, _ execute.PullRequestIdentity) (*execute.PullRequest, bool, error) {
	return nil, false, p.record(s)
}
func (p *refusingProvider) OpenPullRequest(_ context.Context, s gitops.Source, _, _, _ string) (*execute.PullRequest, error) {
	return nil, p.record(s)
}

func boundary(store state.Store, reader rollout.Reader, pr execute.Provider) *Boundary {
	return &Boundary{store: store, provider: pr, reader: reader,
		operator: "operator@synthetic.invalid", now: at}
}

func TestNewRefusesIncompleteConfiguration(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name  string
		mutit func(*Config)
	}{
		{"no state root", func(c *Config) { c.StateRoot = "" }},
		{"no operator identity", func(c *Config) { c.Operator = "" }},
		{"mapping that does not validate", func(c *Config) {
			c.Mapping = gitops.Config{Rules: []gitops.Rule{{Workload: gitops.WorkloadKey{Namespace: "prod"}}}}
		}},
	} {
		cfg := goodConfig(root)
		tc.mutit(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New accepted it", tc.name)
		}
	}
}

func TestCredentialIsNotRenderable(t *testing.T) {
	root := t.TempDir()
	cfg := goodConfig(root)

	// The credential lives inside the production provider, so the boundary has to
	// hold a real one.
	pr, err := github.New(github.Config{Token: cfg.Token})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := dispatched(t, root)
	b := boundary(store, &fakeReader{w: carrying("uid-1")}, pr)

	for _, s := range []string{
		fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg),
		fmt.Sprintf("%v", b), fmt.Sprintf("%+v", b), fmt.Sprintf("%#v", b),
		fmt.Sprintf("%v", cfg.Token), fmt.Sprintf("%s", cfg.Token),
		fmt.Sprintf("%v", pr), fmt.Sprintf("%+v", pr), fmt.Sprintf("%#v", pr),
	} {
		if strings.Contains(s, syntheticToken) {
			t.Errorf("a rendering carried the credential: %s", s)
		}
	}
	for _, v := range []any{cfg, b, cfg.Token, pr} {
		encoded, err := json.Marshal(v)
		if err != nil {
			continue // a type that refuses to marshal cannot leak through one
		}
		if strings.Contains(string(encoded), syntheticToken) {
			t.Errorf("JSON carried the credential: %s", encoded)
		}
	}
}

func TestBoundaryExposesNoDependencyInjection(t *testing.T) {
	tp := reflect.TypeOf(Boundary{})
	for i := range tp.NumField() {
		if f := tp.Field(i); f.IsExported() {
			t.Errorf("Boundary.%s is exported; it is a dependency injection seam", f.Name)
		}
	}
	// A method taking a dependency would let a caller supply its own.
	deps := []reflect.Type{
		reflect.TypeOf((*rollout.Reader)(nil)).Elem(),
		reflect.TypeOf((*execute.Provider)(nil)).Elem(),
		reflect.TypeOf((*state.Store)(nil)).Elem(),
	}
	bp := reflect.TypeOf(&Boundary{})
	for i := range bp.NumMethod() {
		m := bp.Method(i)
		for j := range m.Type.NumIn() {
			for _, d := range deps {
				if m.Type.In(j) == d || (d.Kind() == reflect.Interface && m.Type.In(j).Implements(d)) {
					t.Errorf("(*Boundary).%s accepts %s; that is an injection seam", m.Name, d)
				}
			}
		}
	}
}

func TestVerifyAsksThePersistedQuestion(t *testing.T) {
	root := t.TempDir()
	store, id := dispatched(t, root)
	r := &fakeReader{w: carrying("uid-1")}
	b := boundary(store, r, nil)

	v, err := b.Verify(context.Background(), id)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(r.asked) != 1 {
		t.Fatalf("read the workload %d times, want 1", len(r.asked))
	}
	if r.asked[0] != target() {
		t.Errorf("asked about %+v, want the authorized target %+v", r.asked[0], target())
	}
	if !v.FromVerify() {
		t.Error("the verification does not carry Verify provenance")
	}
	if !v.Answers(id, "digest-1") {
		t.Errorf("verification answers run %q operation %q", v.RunID, v.OperationDigest)
	}
	if v.Result != rollout.ResultVerified {
		t.Errorf("result = %q, want verified", v.Result)
	}
}

// Identity is the UID: a workload recreated under the same name is a different
// object, and its health is not this run's change.
func TestVerifyContradictsAReplacedWorkload(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	b := boundary(store, &fakeReader{w: carrying("uid-2")}, nil)

	v, err := b.Verify(context.Background(), id)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if v.Result != rollout.ResultContradicted {
		t.Errorf("result = %q, want contradicted", v.Result)
	}
	if v.SpecMatches {
		t.Error("a replaced workload reported a matching spec")
	}
}

func TestVerifyRefusesARunThatDispatchedNothing(t *testing.T) {
	root := t.TempDir()
	store, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.NewRun(testPlan(), target(), []state.ContainerState{{Name: "api"}}, at())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	if _, err := boundary(store, &fakeReader{w: carrying("uid-1")}, nil).
		Verify(context.Background(), run.ID); err == nil {
		t.Error("Verify answered for a run with no operation")
	}
}

// Outcome takes no verification parameter, so the evidence can only be the one
// it acquired.
func TestOutcomeAcquiresItsOwnEvidence(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	r := &fakeReader{w: carrying("uid-1")}

	rep, err := boundary(store, r, nil).Outcome(context.Background(), id)
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if len(r.asked) != 1 {
		t.Fatalf("the reader was consulted %d times, want 1", len(r.asked))
	}
	if rep.Facts.SavingsVerified {
		t.Error("the report claims verified savings")
	}
	if rep.Facts.Merged {
		t.Error("a claimed-but-unmerged run reported a merge")
	}
}

func TestOutcomeReportsARunThatDispatchedNothingWithoutReadingTheCluster(t *testing.T) {
	root := t.TempDir()
	store, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.NewRun(testPlan(), target(), []state.ContainerState{{Name: "api"}}, at())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	r := &fakeReader{w: carrying("uid-1")}
	if _, err := boundary(store, r, nil).Outcome(context.Background(), run.ID); err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if len(r.asked) != 0 {
		t.Errorf("read the cluster %d times for a run that dispatched nothing", len(r.asked))
	}
}

// The boundary takes a run id and nothing else, so the destination can only
// come from the persisted authorization.
func TestReconcileUsesOnlyThePersistedDestination(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	pr := &refusingProvider{}

	rec, err := boundary(store, nil, pr).Reconcile(context.Background(), id)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// An unanswerable question must not read as evidence that nothing happened.
	if rec.Finding != execute.FindingUnknown {
		t.Errorf("finding = %q, want %q", rec.Finding, execute.FindingUnknown)
	}
	if len(pr.asked) == 0 {
		t.Fatal("the provider was never consulted")
	}
	for _, s := range pr.asked {
		if s != source() {
			t.Errorf("the provider was asked about %+v, want the authorized %+v", s, source())
		}
	}
}

func TestReconcileRefusesAnUnknownRun(t *testing.T) {
	store, _ := dispatched(t, t.TempDir())
	if _, err := boundary(store, nil, &refusingProvider{}).
		Reconcile(context.Background(), strings.Repeat("f", 64)); err == nil {
		t.Error("Reconcile answered for a run that does not exist")
	}
}

func TestAnUnansweredReconciliationDoesNotMoveTheRecord(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	before, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := boundary(store, nil, &refusingProvider{}).Reconcile(context.Background(), id); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	after, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case after.Phase != before.Phase:
		t.Errorf("the phase moved %q -> %q", before.Phase, after.Phase)
	case after.Operation.Status != before.Operation.Status:
		t.Errorf("the owner status moved %q -> %q", before.Operation.Status, after.Operation.Status)
	case after.Operation.CommitSHA != before.Operation.CommitSHA:
		t.Error("the observation overwrote the owner's commit")
	case after.Operation.Observed == nil:
		t.Fatal("nothing was recorded about an unanswered question")
	case string(after.Operation.Observed.Finding) != string(execute.FindingUnknown):
		t.Errorf("recorded finding = %q, want unknown", after.Operation.Observed.Finding)
	}
}

func TestSettleRefusesARunWithNoRollback(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	if _, err := boundary(store, &fakeReader{w: carrying("uid-1")}, nil).
		Settle(context.Background(), id); err == nil {
		t.Error("Settle answered for a run with no rollback")
	}
}

// The recording path must add nothing. Redaction of the provider's own text is
// the provider's contract, exercised against the production provider in
// TestProductionProviderRefusalCarriesNoCredential below.
func TestRecordedProviderFailureCarriesNoCredential(t *testing.T) {
	store, id := dispatched(t, t.TempDir())
	rec, err := boundary(store, nil, &refusingProvider{}).Reconcile(context.Background(), id)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// Provider failure text is persisted, so it is where a credential would reach
	// disk.
	if strings.Contains(rec.Detail, syntheticToken) {
		t.Errorf("the reconciliation detail carried the credential: %s", rec.Detail)
	}
	run, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), syntheticToken) {
		t.Error("the persisted run carried the credential")
	}
}

// A kubeconfig that cannot be read does not prevent reading records. The
// failure is reported by the operations that need a cluster, naming the reason.
func TestAnUnreadableKubeconfigDefersToTheOperationsThatNeedIt(t *testing.T) {
	root := t.TempDir()
	cfg := goodConfig(root)
	cfg.Kubeconfig = filepath.Join(root, "there-is-no-kubeconfig-here")

	b, err := New(cfg)
	if err != nil {
		t.Fatalf("New refused a boundary that can still read records: %v", err)
	}
	if _, err := b.Runs(); err != nil {
		t.Errorf("listing records needed a cluster: %v", err)
	}

	store, id := dispatched(t, root)
	b.store = store
	for name, call := range map[string]func() error{
		"Verify":  func() error { _, err := b.Verify(context.Background(), id); return err },
		"Outcome": func() error { _, err := b.Outcome(context.Background(), id); return err },
		"Settle":  func() error { _, err := b.Settle(context.Background(), id); return err },
		"Approve": func() error {
			_, err := b.Approve(context.Background(), id, time.Hour, strings.Repeat("0", 64))
			return err
		},
	} {
		err := call()
		if err == nil {
			t.Errorf("%s proceeded without a cluster", name)
			continue
		}
		if !strings.Contains(err.Error(), "kubernetes client") {
			t.Errorf("%s did not name the reason: %v", name, err)
		}
		if strings.Contains(err.Error(), syntheticToken) {
			t.Errorf("%s carried the credential", name)
		}
	}
}

// parseRepo rejects a destination that is not github.com before any request is
// built, so this reaches the production provider's own error path offline, with
// a credential loaded. The boundary records that text and persists it.
func TestProductionProviderRefusalCarriesNoCredential(t *testing.T) {
	root := t.TempDir()
	hostile := gitops.Source{RepoURL: "https://evil.invalid/org/infra", Branch: "main", Path: "apps/api.json"}
	store, id := dispatchedTo(t, root, hostile)

	pr, err := github.New(github.Config{Token: github.NewSecret(syntheticToken)})
	if err != nil {
		t.Fatal(err)
	}

	rec, err := boundary(store, nil, pr).Reconcile(context.Background(), id)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rec.Finding != execute.FindingUnknown {
		t.Errorf("finding = %q, want unknown", rec.Finding)
	}
	// Confirms the provider refused, rather than the call never reaching it.
	if !strings.Contains(rec.Detail, "could not be queried") {
		t.Fatalf("the provider was not exercised: %q", rec.Detail)
	}
	if strings.Contains(rec.Detail, syntheticToken) {
		t.Errorf("the recorded detail carried the credential: %s", rec.Detail)
	}

	run, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Operation.Observed == nil {
		t.Fatal("nothing was persisted")
	}
	if strings.Contains(run.Operation.Observed.Detail, syntheticToken) {
		t.Error("the persisted observation carried the credential")
	}
	encoded, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), syntheticToken) {
		t.Error("the persisted run carried the credential")
	}
}

// client-go builds a client from configuration alone, so construction needs no
// reachable cluster.
const syntheticKubeconfig = `apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://kubernetes.synthetic.invalid:6443
  name: synthetic
contexts:
- context:
    cluster: synthetic
    user: synthetic
  name: synthetic
current-context: synthetic
users:
- name: synthetic
  user:
    token: synthetic-kubernetes-token
`

func TestNewBuildsTheBoundaryOffline(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "kubeconfig")
	if err := os.WriteFile(path, []byte(syntheticKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := goodConfig(root)
	cfg.Kubeconfig = path
	cfg.Kubecontext = "synthetic"

	b, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if b.store == nil || b.provider == nil || b.reader == nil {
		t.Fatal("New returned a boundary with a missing dependency")
	}
	if b.Operator() != cfg.Operator {
		t.Errorf("operator = %q, want %q", b.Operator(), cfg.Operator)
	}
	if b.now == nil {
		t.Error("New left no clock")
	}
	ids, err := b.Runs()
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	if len(ids) != 0 {
		t.Errorf("a fresh state root listed %d runs", len(ids))
	}
	for _, s := range []string{fmt.Sprintf("%+v", b), fmt.Sprintf("%#v", b)} {
		if strings.Contains(s, syntheticToken) {
			t.Error("the constructed boundary rendered the credential")
		}
	}
}

// A boundary without a credential records and inspects runs, and refuses every
// operation that would reach the Git host.
func TestWithoutACredentialRemoteOperationsRefuse(t *testing.T) {
	root := t.TempDir()
	store, id := dispatched(t, root)
	b := boundary(store, &fakeReader{w: carrying("uid-1")}, nil)

	if _, err := b.Reconcile(context.Background(), id); err == nil {
		t.Error("Reconcile reached the Git host with no credential configured")
	}
	if _, err := b.ReconcileRollback(context.Background(), id); err == nil {
		t.Error("ReconcileRollback reached the Git host with no credential configured")
	}
	if _, err := b.Run(id); err != nil {
		t.Errorf("Run: %v", err)
	}
}

// Reading what is already recorded is a local operation. Requiring a cluster
// or a Git credential for it would make a record unreadable exactly when
// something has gone wrong with one of them.
func TestRecordsAreReadableWithoutAClusterOrACredential(t *testing.T) {
	root := t.TempDir()
	_, id := dispatched(t, root)

	b, err := New(Config{
		StateRoot: root,
		Operator:  "operator@synthetic.invalid",
		// No token, and a kubeconfig that does not exist.
		Kubeconfig: filepath.Join(t.TempDir(), "absent-kubeconfig"),
	})
	if err != nil {
		t.Fatalf("a boundary with no cluster and no credential could not be built: %v", err)
	}

	ids, err := b.Runs()
	if err != nil {
		t.Fatalf("listing records needed something it should not: %v", err)
	}
	if len(ids) != 1 || ids[0] != id {
		t.Errorf("ids = %v, want the one recorded run", ids)
	}
	run, err := b.Run(id)
	if err != nil {
		t.Fatalf("reading a record needed something it should not: %v", err)
	}
	if run.ID != id {
		t.Errorf("run = %s, want %s", run.ID, id)
	}

	// The operations that genuinely need one must say which is missing, rather
	// than failing somewhere later with a nil dependency.
	_, err = b.Verify(context.Background(), id)
	if !errors.Is(err, execute.ErrNotEligible) || !strings.Contains(err.Error(), "kubernetes client") {
		t.Errorf("Verify = %v, want a refusal naming the absent cluster", err)
	}
	_, err = b.Reconcile(context.Background(), id)
	if !errors.Is(err, execute.ErrNotEligible) || !strings.Contains(err.Error(), "credential") {
		t.Errorf("Reconcile = %v, want a refusal naming the absent credential", err)
	}
}
