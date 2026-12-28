package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sync"
	"time"

	"github.com/tanrikuluozlem/burn/internal/advisor"
	"github.com/tanrikuluozlem/burn/internal/analyzer"
	"github.com/tanrikuluozlem/burn/internal/billing"
	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/pricing"
)

const (
	toolAnalyze   = "analyze"
	toolSpot      = "spot_readiness"
	toolReconcile = "reconcile"
	toolWorkloads = plan.WorkloadsTool

	defaultReconcileDays = 7
	maxReconcileDays     = 365

	providerAWS   = "aws"
	providerAzure = "azure"
)

var validPeriod = regexp.MustCompile(`^\d{1,4}[smhdwy]$`)

var _ Investigator = (*Tools)(nil)

type Config struct {
	Kubeconfig     string
	Kubecontext    string
	PrometheusURL  string
	Period         string
	DataDelayHours int
	Athena         billing.AthenaConfig
	Azure          billing.AzureConfig
}

type Tools struct {
	cfg     Config
	pricing *pricing.CloudPricingProvider

	// discovered holds the execution metadata of the workloads each analysis
	// read, keyed by the evidence record that analysis produced. Keying by
	// workload name would let a later observation of a recreated object answer
	// for a plan built on an earlier one.
	//
	// It is deliberately outside the evidence ledger: the model never sees a
	// uid, a label or a container block, and the execution path needs the
	// identity the investigation actually looked at.
	//
	// reconciled holds the billing reconciliation each Reconcile call
	// produced, keyed the same way and for the same reason.
	mu         sync.Mutex
	discovered map[string]observation
	reconciled map[string]Reconciliation
}

// observation is the execution metadata one analysis read.
//
// An evidence id is a content address of what the model sees, which excludes
// uids and resource versions, so two analyses of a workload recreated with the
// same figures share an id while naming different objects. ambiguous marks
// that collision and Discovered then answers nothing, because which object the
// figures came from cannot be established.
type observation struct {
	workloads map[string]collector.WorkloadInfo
	ambiguous bool
}

// Reconciliation is one billing observation, with the provider and data delay
// the report itself does not carry.
type Reconciliation struct {
	Report     *billing.ReconciliationReport
	Provider   string
	DelayHours int
}

func NewTools(cfg Config, pp *pricing.CloudPricingProvider) *Tools {
	return &Tools{cfg: cfg, pricing: pp,
		discovered: map[string]observation{},
		reconciled: map[string]Reconciliation{}}
}

// Discovered returns the execution metadata recorded alongside one evidence
// record.
func (t *Tools) Discovered(evidenceID, kind, namespace, name string) (collector.WorkloadInfo, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	obs, ok := t.discovered[evidenceID]
	if !ok || obs.ambiguous {
		return collector.WorkloadInfo{}, false
	}
	w, ok := obs.workloads[workloadKey(namespace, kind, name)]
	return w, ok
}

// Reconciled returns the billing observation behind one evidence record, so a
// baseline can carry what the provider billed.
func (t *Tools) Reconciled(evidenceID string) (Reconciliation, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.reconciled[evidenceID]
	return r, ok
}

func (t *Tools) recordReconciliation(evidenceID string, r Reconciliation) {
	if evidenceID == "" || r.Report == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reconciled[evidenceID] = r
}

func (t *Tools) record(evidenceID string, info *collector.ClusterInfo) {
	if info == nil || evidenceID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := make(map[string]collector.WorkloadInfo, len(info.Workloads))
	for _, w := range info.Workloads {
		seen[workloadKey(w.Namespace, w.Kind, w.Name)] = w
	}
	// An id already holding different metadata is a collision: keep the first
	// and mark the entry so neither answers. Overwriting would let a later
	// reading stand in for the one a plan was built on.
	if prev, ok := t.discovered[evidenceID]; ok {
		if !reflect.DeepEqual(prev.workloads, seen) {
			prev.ambiguous = true
			t.discovered[evidenceID] = prev
		}
		return
	}
	t.discovered[evidenceID] = observation{workloads: seen}
}

func (t *Tools) Analyze(ctx context.Context, in AnalyzeInput) ([]plan.Evidence, error) {
	report, info, err := t.report(ctx, in.Namespace, in.Period, true)
	if err != nil {
		return nil, err
	}

	calculated := advisor.CalculateSavings(report, advisor.DefaultSavingsConfig())

	cost, err := costEvidence(report)
	if err != nil {
		return nil, err
	}
	savings, err := savingsEvidence(calculated)
	if err != nil {
		return nil, err
	}
	workloads, err := buildWorkloadEvidence(report, info, calculated, t.periodFor(in.Period))
	if err != nil {
		return nil, err
	}
	// The snapshot is bound to this evidence record, so a later analysis of a
	// recreated workload cannot answer for a plan built on this one.
	t.record(workloads.ID, info)
	return []plan.Evidence{cost, savings, workloads}, nil
}

func (t *Tools) SpotReadiness(ctx context.Context, in SpotInput) ([]plan.Evidence, error) {
	report, _, err := t.report(ctx, "", in.Period, false)
	if err != nil {
		return nil, err
	}

	return spotEvidence(report)
}

// spotEvidence records the spot view. Without the qualifier the model reads an
// excluded total as a complete one.
func spotEvidence(report *analyzer.CostReport) ([]plan.Evidence, error) {
	e, err := newEvidence(toolSpot, struct {
		Workloads []analyzer.SpotReadiness `json:"workloads"`
		Savings   float64                  `json:"potential_savings_monthly"`
		Partial   bool                     `json:"spot_savings_partial,omitempty"`
	}{report.SpotReadiness, report.SpotSavings, report.SpotSavingsPartial})
	if err != nil {
		return nil, err
	}
	return []plan.Evidence{e}, nil
}

func (t *Tools) Reconcile(ctx context.Context, in ReconcileInput) ([]plan.Evidence, error) {
	days := in.Days
	if days <= 0 {
		days = defaultReconcileDays
	}
	if days > maxReconcileDays {
		days = maxReconcileDays
	}

	if in.Provider != "" {
		if err := t.checkBillingConfig(in.Provider); err != nil {
			return nil, err
		}
	}

	report, info, err := t.report(ctx, "", "", false)
	if err != nil {
		return nil, err
	}

	// Detection fails before any billing client is built.
	provider := in.Provider
	if provider == "" {
		provider, err = detectProvider(info.Nodes)
		if err != nil {
			return nil, err
		}
		if err := t.checkBillingConfig(provider); err != nil {
			return nil, err
		}
	}

	delay := time.Duration(t.cfg.DataDelayHours) * time.Hour
	end := time.Now().UTC().Add(-delay)
	start := end.AddDate(0, 0, -days)

	var result *billing.ReconciliationReport
	switch provider {
	case providerAzure:
		client, err := billing.NewAzureCostClient(ctx, t.cfg.Azure)
		if err != nil {
			return nil, fmt.Errorf("azure client: %w", err)
		}
		estimated, pvEstimates, lbEstimates := billing.BuildEstimateMaps(report)
		result, err = billing.ReconcileAzure(ctx, client, info.Nodes, estimated, report.Namespaces,
			info.PVCs, pvEstimates, info.LoadBalancers, lbEstimates, info.Discovery, start, end, float64(days))
		if err != nil {
			return nil, fmt.Errorf("azure reconcile: %w", err)
		}
	default:
		client, err := billing.NewAthenaClient(ctx, t.cfg.Athena)
		if err != nil {
			return nil, fmt.Errorf("athena client: %w", err)
		}
		result, err = billing.NewReconciler(client).Reconcile(ctx, report, info, start, end)
		if err != nil {
			return nil, fmt.Errorf("reconcile: %w", err)
		}
	}

	billing.EnrichCoverageGaps(ctx, result.CoverageGaps, t.pricing)

	e, err := newEvidence(toolReconcile, result)
	if err != nil {
		return nil, err
	}
	t.recordReconciliation(e.ID, Reconciliation{
		Report: result, Provider: provider, DelayHours: t.cfg.DataDelayHours})
	return []plan.Evidence{e}, nil
}

func (t *Tools) checkBillingConfig(provider string) error {
	if provider == providerAzure {
		if t.cfg.Azure.SubscriptionID == "" {
			return fmt.Errorf("%w: azure subscription not set", ErrUnavailable)
		}
		return nil
	}
	if err := billing.ValidateAthenaConfig(t.cfg.Athena); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return nil
}

func (t *Tools) periodFor(period string) string {
	if period == "" {
		return t.cfg.Period
	}
	return period
}

// report reads the cluster for one tool call. Only Analyze asks for execution
// metadata: it is the one tool returning a workload inventory a plan can name
// a target from.
func (t *Tools) report(ctx context.Context, namespace, period string, execMeta bool) (*analyzer.CostReport, *collector.ClusterInfo, error) {
	period = t.periodFor(period)
	if period != "" && !validPeriod.MatchString(period) {
		return nil, nil, fmt.Errorf("invalid period %q: use format like 1h, 7d, 30d", period)
	}

	coll, err := collector.New(t.cfg.Kubeconfig, t.cfg.Kubecontext, namespace, t.cfg.PrometheusURL, period)
	if err != nil {
		return nil, nil, fmt.Errorf("create collector: %w", err)
	}
	collect := coll.Collect
	if execMeta {
		collect = coll.CollectWithExecutionMetadata
	}
	info, err := collect(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("collect cluster data: %w", err)
	}
	report, err := analyzer.New(t.pricing).Analyze(ctx, info)
	if err != nil {
		return nil, nil, fmt.Errorf("analyze costs: %w", err)
	}
	report.Period = coll.Period()

	return report, info, nil
}

// detectProvider names the billing provider the caller left out. A wrong guess
// reconciles against another cloud's bill, so anything but a single identified
// supported cloud is an error.
func detectProvider(nodes []collector.NodeInfo) (string, error) {
	var aws, azure, unknown, unsupported bool
	for _, n := range nodes {
		switch n.CloudProvider {
		case collector.CloudAWS:
			aws = true
		case collector.CloudAzure:
			azure = true
		case collector.CloudUnknown:
			unknown = true
		default:
			unsupported = true
		}
	}

	// Unsupported before ambiguous: naming a provider would not help either way.
	switch {
	case unsupported:
		return "", fmt.Errorf("%w: the cluster runs a cloud Burn cannot reconcile", ErrUnavailable)
	case aws && azure:
		return "", fmt.Errorf("%w: the cluster spans %s and %s, so name one with the provider argument",
			ErrUnavailable, providerAWS, providerAzure)
	case aws:
		return providerAWS, nil
	case azure:
		return providerAzure, nil
	case unknown:
		return "", fmt.Errorf("%w: no node identifies its cloud, so name one with the provider argument", ErrUnavailable)
	}
	return "", fmt.Errorf("%w: the cluster reports no nodes", ErrUnavailable)
}

func costEvidence(report *analyzer.CostReport) (plan.Evidence, error) {
	return newEvidence(toolAnalyze, report)
}

// Per-strategy values use the same applicability rules as advisor.Report.
func savingsEvidence(s *advisor.PotentialSavings) (plan.Evidence, error) {
	return newEvidence(plan.SavingsTool, struct {
		Total         float64 `json:"total"`
		Spot          float64 `json:"spot"`
		Consolidation float64 `json:"consolidation"`
		RightSizing   float64 `json:"right_sizing"`
	}{
		Total:         s.TotalSavings(),
		Spot:          s.ApplicableSavings(s.SpotConversion),
		Consolidation: s.ApplicableSavings(s.NodeConsolidation),
		RightSizing:   s.ApplicableSavings(s.RightSizing),
	})
}

func newEvidence(tool string, payload any) (plan.Evidence, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return plan.Evidence{}, fmt.Errorf("encode %s evidence: %w", tool, err)
	}

	return plan.Evidence{
		ID:   plan.EvidenceID(tool, data),
		Tool: tool,
		Data: data,
	}, nil
}
