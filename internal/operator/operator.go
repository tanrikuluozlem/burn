// Package operator composes the production dependencies Burn's execution
// commands act through.
//
// Everything it acts on comes from operator configuration or from a run's
// persisted authorization. Plans, model responses, provider answers and
// repository contents are data here; none of them selects a credential, a
// destination or an identity.
package operator

import (
	"context"
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/github"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/outcome"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
	"github.com/tanrikuluozlem/burn/internal/workload"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Config is trusted operator configuration: every field comes from the
// operator's own environment.
type Config struct {
	// StateRoot is the directory holding execution records. It is the trust
	// anchor for approval: anything that can write there can write an approval.
	StateRoot string

	// An empty Kubeconfig uses the usual client-go loading rules.
	Kubeconfig  string
	Kubecontext string

	// Token is the Git host credential. Only the provider receives it. It may be
	// empty: a boundary without one can record and inspect runs, and refuses
	// every operation that would reach the Git host.
	Token github.Secret
	// Timeout bounds one provider request. Zero means the provider's default.
	Timeout time.Duration

	// Policy is the execution policy. Its zero value permits nothing.
	Policy policy.Config
	// Mapping resolves a workload to the repository that defines it. New
	// validates it, so a malformed rule is refused at construction.
	Mapping gitops.Config

	// Operator is the identity recorded against anything this boundary does.
	// It is an attribution, not an authentication: nothing here verifies it.
	Operator string
}

func (c Config) validate() error {
	switch {
	case c.StateRoot == "":
		return fmt.Errorf("%w: a state root is required", execute.ErrNotEligible)
	case c.Operator == "":
		return fmt.Errorf("%w: an operator identity is required", execute.ErrNotEligible)
	}
	return c.Mapping.Validate()
}

// Boundary holds the production dependencies for one operator's execution
// session. Construct it with New.
type Boundary struct {
	store    state.Store
	provider execute.Provider
	reader   rollout.Reader
	// client answers the questions rollout.Reader does not: disruption budgets
	// and autoscalers, which policy evaluates and the reader contract omits.
	client     kubernetes.Interface
	clusterErr error
	policy     policy.Config
	mapping    gitops.Config
	operator   string
	now        func() time.Time
}

func New(cfg Config) (*Boundary, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	store, err := state.NewDirStore(cfg.StateRoot)
	if err != nil {
		return nil, fmt.Errorf("open state root: %w", err)
	}

	var provider execute.Provider
	if !cfg.Token.Empty() {
		p, err := github.New(github.Config{Token: cfg.Token, Timeout: cfg.Timeout})
		if err != nil {
			return nil, fmt.Errorf("build git provider: %w", err)
		}
		provider = p
	}

	// A boundary with no usable kubeconfig can still list and read records.
	// The failure is carried so the operations that need a cluster report the
	// real reason instead of a missing dependency.
	var (
		client     kubernetes.Interface
		reader     rollout.Reader
		clusterErr error
	)
	if client, clusterErr = kubeClient(cfg.Kubeconfig, cfg.Kubecontext); clusterErr == nil {
		r, err := workload.New(client)
		if err != nil {
			return nil, fmt.Errorf("build workload reader: %w", err)
		}
		reader = r
	}

	return &Boundary{
		store:      store,
		provider:   provider,
		reader:     reader,
		client:     client,
		clusterErr: clusterErr,
		policy:     cfg.Policy,
		mapping:    cfg.Mapping,
		operator:   cfg.Operator,
		now:        time.Now,
	}, nil
}

// kubeClient builds the client from the operator's kubeconfig rather than
// accepting one, so there is no seam for supplying a different cluster. What
// the client may do is decided by the kubeconfig credentials and by RBAC; Burn
// issues only reads through it.
func kubeClient(kubeconfig, kubecontext string) (kubernetes.Interface, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubecontext != "" {
		overrides.CurrentContext = kubecontext
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes client: %w", err)
	}
	return client, nil
}

func (b *Boundary) Run(id string) (*state.Run, error) { return b.store.Load(id) }

func (b *Boundary) Runs() ([]string, error) { return b.store.List() }

func (b *Boundary) Operator() string { return b.operator }

// Reconcile establishes what exists remotely for a run's forward operation.
//
// The destination is the one the run was authorized against, not the one the
// current mapping resolves to: a mapping edited since describes where a new
// change would go, not where this run already wrote. Observing is not
// authorizing.
func (b *Boundary) Reconcile(ctx context.Context, runID string) (*execute.Reconciliation, error) {
	pr, err := b.remote()
	if err != nil {
		return nil, err
	}
	return execute.Reconcile(ctx, pr, b.store, runID, b.clock())
}

// ReconcileRollback is Reconcile for the rollback's own remote artifacts.
func (b *Boundary) ReconcileRollback(ctx context.Context, runID string) (*execute.Reconciliation, error) {
	pr, err := b.remote()
	if err != nil {
		return nil, err
	}
	return execute.ReconcileRollback(ctx, pr, b.store, runID, b.clock())
}

// Withdraw closes the run's unmerged pull request and ends the run. The
// destination, request and claim all come from the persisted record.
func (b *Boundary) Withdraw(ctx context.Context, runID string) (*state.OperationRecord, error) {
	pr, err := b.remote()
	if err != nil {
		return nil, err
	}
	return execute.Withdraw(ctx, pr, b.store, runID, b.clock())
}

// Verify observes the workload and answers whether this run's authorized
// change is present. The question comes from the persisted record, so a caller
// cannot ask about a different object, container or values.
func (b *Boundary) Verify(ctx context.Context, runID string) (*rollout.Verification, error) {
	if err := b.observer(); err != nil {
		return nil, err
	}
	run, err := b.store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	want, err := execute.ChangeExpectation(run)
	if err != nil {
		return nil, err
	}
	return rollout.Verify(ctx, b.reader, want, b.now)
}

// Outcome reports what happened to a run. The verification is acquired here
// through the configured reader; a caller cannot supply one.
func (b *Boundary) Outcome(ctx context.Context, runID string) (*outcome.Report, error) {
	if err := b.observer(); err != nil {
		return nil, err
	}
	run, err := b.store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}

	var v *rollout.Verification
	if run.Operation != nil {
		want, err := execute.ChangeExpectation(run)
		if err != nil {
			return nil, err
		}
		if v, err = rollout.Verify(ctx, b.reader, want, b.now); err != nil {
			return nil, fmt.Errorf("verify the change: %w", err)
		}
	}
	return outcome.Describe(run, v, b.now())
}

// Settle records one lifecycle fact about a rollback. The restoration evidence
// is acquired through the configured reader inside execute.Settle.
func (b *Boundary) Settle(ctx context.Context, runID string) (*state.RollbackRecord, error) {
	if err := b.observer(); err != nil {
		return nil, err
	}
	return execute.Settle(ctx, b.store, runID, b.reader, b.clock())
}

func (b *Boundary) clock() execute.Clock { return execute.Clock(b.now) }

// observer guards the operations that read a workload.
func (b *Boundary) observer() error {
	if b.reader == nil {
		return b.noCluster()
	}
	return nil
}

// facts about disruption budgets and autoscalers come from the clientset, which
// is outside the rollout.Reader contract.
func (b *Boundary) clientset() error {
	if b.client == nil {
		return b.noCluster()
	}
	return nil
}

func (b *Boundary) noCluster() error {
	if b.clusterErr != nil {
		return fmt.Errorf("%w: no kubernetes client: %v", execute.ErrNotEligible, b.clusterErr)
	}
	return fmt.Errorf("%w: no kubernetes client is configured", execute.ErrNotEligible)
}

// remote guards the operations that reach the Git host, so an absent
// credential refuses here rather than as a nil provider later.
func (b *Boundary) remote() (execute.Provider, error) {
	if b.provider == nil {
		return nil, fmt.Errorf("%w: no git host credential is configured", execute.ErrNotEligible)
	}
	return b.provider, nil
}
