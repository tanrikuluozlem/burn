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

	// Token is the Git host credential. Only the provider receives it.
	Token github.Secret
	// Timeout bounds one provider request. Zero means the provider's default.
	Timeout time.Duration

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
	case c.Token.String() == "":
		return fmt.Errorf("%w: a git host credential is required", execute.ErrNotEligible)
	}
	return c.Mapping.Validate()
}

// Boundary holds the production dependencies for one operator's execution
// session. Construct it with New.
type Boundary struct {
	store    state.Store
	provider execute.Provider
	reader   rollout.Reader
	operator string
	now      func() time.Time
}

func New(cfg Config) (*Boundary, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	store, err := state.NewDirStore(cfg.StateRoot)
	if err != nil {
		return nil, fmt.Errorf("open state root: %w", err)
	}

	provider, err := github.New(github.Config{Token: cfg.Token, Timeout: cfg.Timeout})
	if err != nil {
		return nil, fmt.Errorf("build git provider: %w", err)
	}

	client, err := kubeClient(cfg.Kubeconfig, cfg.Kubecontext)
	if err != nil {
		return nil, err
	}
	reader, err := workload.New(client)
	if err != nil {
		return nil, fmt.Errorf("build workload reader: %w", err)
	}

	return &Boundary{
		store:    store,
		provider: provider,
		reader:   reader,
		operator: cfg.Operator,
		now:      time.Now,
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
	return execute.Reconcile(ctx, b.provider, b.store, runID, b.clock())
}

// ReconcileRollback is Reconcile for the rollback's own remote artifacts.
func (b *Boundary) ReconcileRollback(ctx context.Context, runID string) (*execute.Reconciliation, error) {
	return execute.ReconcileRollback(ctx, b.provider, b.store, runID, b.clock())
}

// Verify observes the workload and answers whether this run's authorized
// change is present. The question comes from the persisted record, so a caller
// cannot ask about a different object, container or values.
func (b *Boundary) Verify(ctx context.Context, runID string) (*rollout.Verification, error) {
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
	return execute.Settle(ctx, b.store, runID, b.reader, b.clock())
}

func (b *Boundary) clock() execute.Clock { return execute.Clock(b.now) }
