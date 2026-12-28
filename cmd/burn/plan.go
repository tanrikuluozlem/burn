package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/tanrikuluozlem/burn/internal/agent"
	"github.com/tanrikuluozlem/burn/internal/billing"
	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/operator"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/pricing"
	"github.com/tanrikuluozlem/burn/internal/state"
)

var (
	planGoal       string
	planNamespace  string
	planKind       string
	planWorkload   string
	planKubeconfig string
	planContext    string
	planPrometheus string
	planPeriod     string
	planOutput     string
	planVerbose    bool
	planSave       bool
	planState      string
	planOperator   string
)

// errNoPlan separates a run that completed without an accepted plan from a run
// that failed. main maps it to its own exit code.
var errNoPlan = errors.New("no plan")

var newPlanModel = func(apiKey string) agent.Model { return agent.NewAnthropicModel(apiKey) }

var planCmd = &cobra.Command{
	Use:    "plan",
	Short:  "Investigate a cost goal and produce an evidence-backed plan",
	Hidden: true,
	Long: `Investigate a cost goal using Burn's read-only tools.

The model may only call Burn's own collectors and read the evidence they
record. Every figure in the resulting plan is checked against that evidence
before the plan is shown; a plan that fails validation is never printed as a
result.`,
	RunE:         runPlan,
	SilenceUsage: true,
}

func init() {
	f := planCmd.Flags()
	f.StringVar(&planGoal, "goal", "", "what the investigation should achieve")
	f.StringVar(&planNamespace, "namespace", "", "restrict the investigation to one namespace (default: the whole cluster)")
	f.StringVar(&planKind, "kind", "", "the workload's kind (Deployment, StatefulSet or DaemonSet); required with --workload")
	f.StringVar(&planWorkload, "workload", "", "restrict it further to one workload of that kind in that namespace")
	f.StringVar(&planKubeconfig, "kubeconfig", "", "path to kubeconfig file")
	f.StringVar(&planContext, "context", "", "kubeconfig context to use")
	f.StringVar(&planPrometheus, "prometheus", "", "Prometheus server URL for usage metrics")
	f.StringVar(&planPeriod, "period", "", "analysis period (e.g. 1h, 7d, 30d)")
	f.StringVarP(&planOutput, "output", "o", "table", "output format (table|json)")
	f.BoolVarP(&planVerbose, "verbose", "v", false, "verbose output")
	f.BoolVar(&planSave, "save", false, "record an accepted plan as an execution run")
	f.StringVar(&planState, "state", "", "directory to record the run in; required with --save")
	f.StringVar(&planOperator, "operator", "", "identity recorded against the run (default: $USER)")

	rootCmd.AddCommand(planCmd)
}

func runPlan(_ *cobra.Command, _ []string) error {
	if planVerbose {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})))
	}

	if planGoal == "" {
		return fmt.Errorf("--goal is required")
	}
	if planSave && planState == "" {
		return fmt.Errorf("--state is required with --save")
	}
	if planPeriod != "" && !isValidPeriod(planPeriod) {
		return fmt.Errorf("invalid period %q: use Prometheus duration format (e.g. 1h, 7d, 30d)", planPeriod)
	}
	switch planOutput {
	case "table", "json":
	default:
		return fmt.Errorf("invalid output format %q: use table or json", planOutput)
	}

	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return fmt.Errorf("ANTHROPIC_API_KEY not set")
	}
	if p := os.Getenv("PROMETHEUS_URL"); p != "" && planPrometheus == "" {
		planPrometheus = p
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pp, err := pricing.NewCloudPricingProvider(ctx)
	if err != nil {
		slog.Debug("pricing provider unavailable", "kind", fmt.Sprintf("%T", err))
		return fmt.Errorf("pricing provider unavailable")
	}

	tools := agent.NewTools(agent.Config{
		Kubeconfig:     planKubeconfig,
		Kubecontext:    planContext,
		PrometheusURL:  planPrometheus,
		Period:         planPeriod,
		DataDelayHours: planDataDelay(),
		Athena:         planAthena(),
		Azure:          billing.AzureConfig{SubscriptionID: os.Getenv("AZURE_SUBSCRIPTION_ID"), CostType: "amortized"},
	}, pp)

	// The scope comes from these flags and nowhere else. --goal is natural
	// language for the model to read and is never parsed for authority.
	runner := agent.NewRunner(newPlanModel(apiKey), tools, agent.DefaultBudget())
	if err := runner.Restrict(agent.Scope{Namespace: planNamespace, Kind: planKind, Workload: planWorkload}); err != nil {
		return err
	}
	res, err := runner.Run(ctx, planGoal)
	if err != nil {
		// Provider and collection errors can carry endpoints and account identifiers,
		// so neither stdout nor the log repeats their text. The error's type is a
		// compile-time identifier and is safe to keep.
		slog.Debug("investigation failed", "fault", runFault(err), "kind", fmt.Sprintf("%T", err))
		return fmt.Errorf("investigation failed: %s", runFault(err))
	}

	if planOutput == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
	} else {
		printPlanResult(res)
	}

	if res.Termination != agent.TerminatedPlan || res.Plan == nil {
		return wrapNoPlan(res.Termination)
	}
	if planSave {
		return savePlan(tools, res.Plan)
	}
	return nil
}

// savePlan records the accepted plan against the object the cited evidence was
// produced from, not against the most recent observation of that name.
func savePlan(tools *agent.Tools, p *plan.Plan) error {
	w, err := discoveredFor(tools, p)
	if err != nil {
		return err
	}

	who := planOperator
	if who == "" {
		who = os.Getenv("USER")
	}
	if who == "" {
		return fmt.Errorf("--operator is required: nothing here can discover who is acting")
	}

	b, err := operator.New(planBoundaryConfig(who))
	if err != nil {
		return err
	}
	run, err := b.Save(p, operator.Observation{
		Target:    targetOf(w),
		PreState:  preStateOf(w),
		Ownership: ownershipOf(w),
		Baseline:  baselineFor(tools, p),
	})
	if err != nil {
		return err
	}
	planNote("\nrecorded run %s against %s (uid %s, generation %d)",
		run.ID, run.Target, run.Target.UID, run.Target.Generation)
	planNote("inspect it with: burn exec show %s --state %s", run.ID, planState)
	return nil
}

// planBoundaryConfig carries the investigation's cluster selection into the
// record, so the run is saved against the cluster it was built from. `burn
// exec` is pointed at that cluster by its own flags.
func planBoundaryConfig(who string) operator.Config {
	return operator.Config{
		StateRoot: planState, Operator: who,
		Kubeconfig: planKubeconfig, Kubecontext: planContext,
	}
}

// planDiagnostics is where --save reports what it recorded. It is stderr so
// --output json leaves exactly one JSON document on stdout.
var planDiagnostics io.Writer = os.Stderr

func planNote(format string, args ...any) {
	fmt.Fprintf(planDiagnostics, format+"\n", args...)
}

// ownershipOf records what the cluster's allowlisted markers said. A workload
// nobody claims records an empty value; nil would mean no reading was taken.
func ownershipOf(w collector.WorkloadInfo) *state.OwnershipRef {
	o := gitops.ReadOwnership(w.Labels, w.Annotations, gitops.WorkloadKey{
		Namespace: w.Namespace, Kind: w.Kind, Name: w.Name})
	return &state.OwnershipRef{
		Controller: o.Controller, Application: o.Application, Conflicted: o.Conflicted}
}

// baselineFor keeps the billing evidence the plan's savings figure came from.
// A plan citing no reconciliation, or one this process did not produce, yields
// nil and Save records the absence.
// reconciliations is the narrow view of the tool layer a baseline needs,
// declared here so no second entry point into the investigator is exported.
type reconciliations interface {
	Reconciled(evidenceID string) (agent.Reconciliation, bool)
}

func baselineFor(tools reconciliations, p *plan.Plan) *state.Baseline {
	if p.ExpectedSavings == nil || p.ExpectedSavings.Source.EvidenceID == "" {
		return nil
	}
	r, ok := tools.Reconciled(p.ExpectedSavings.Source.EvidenceID)
	if !ok {
		return nil
	}
	// Burn reconciles a cluster. Recording the scope as the workload would
	// present a cluster figure as that workload's bill.
	b, err := state.BaselineFrom(r.Report, r.Provider, r.DelayHours,
		state.BaselineScope{Cluster: true}, p.ExpectedSavings.Source.EvidenceID, time.Now().UTC())
	if err != nil {
		return nil
	}
	return b
}

// discoveredFor requires every figure the plan states to come from one
// observation, or the identity it would be recorded against is ambiguous.
func discoveredFor(tools *agent.Tools, p *plan.Plan) (collector.WorkloadInfo, error) {
	var ids []string
	for _, v := range []*plan.Value{p.Current.CPUMillicores, p.Current.MemoryBytes} {
		if v != nil && v.Source.EvidenceID != "" {
			ids = append(ids, v.Source.EvidenceID)
		}
	}
	if len(ids) == 0 {
		return collector.WorkloadInfo{}, fmt.Errorf(
			"the plan cites no evidence for its current requests, so there is no observation to record it against")
	}

	var found *collector.WorkloadInfo
	for _, id := range ids {
		w, ok := tools.Discovered(id, p.Target.Kind, p.Target.Namespace, p.Target.Name)
		if !ok {
			continue
		}
		if found != nil && (found.UID != w.UID || found.ResourceVersion != w.ResourceVersion) {
			return collector.WorkloadInfo{}, fmt.Errorf(
				"the plan's figures cite observations of different states of %s %s/%s (uid %s and %s); "+
					"nothing here can choose between them",
				p.Target.Kind, p.Target.Namespace, p.Target.Name, found.UID, w.UID)
		}
		copied := w
		found = &copied
	}
	if found == nil {
		return collector.WorkloadInfo{}, fmt.Errorf(
			"no execution metadata was recorded for %s %s/%s alongside the evidence the plan cites",
			p.Target.Kind, p.Target.Namespace, p.Target.Name)
	}
	if found.UID == "" || found.ResourceVersion == "" {
		return collector.WorkloadInfo{}, fmt.Errorf("%s %s/%s was collected without execution metadata",
			p.Target.Kind, p.Target.Namespace, p.Target.Name)
	}
	return *found, nil
}

func targetOf(w collector.WorkloadInfo) state.TargetRef {
	return state.TargetRef{Kind: w.Kind, Namespace: w.Namespace, Name: w.Name,
		UID: w.UID, ResourceVersion: w.ResourceVersion, Generation: w.Generation}
}

func preStateOf(w collector.WorkloadInfo) []state.ContainerState {
	out := make([]state.ContainerState, 0, len(w.Containers))
	for _, c := range w.Containers {
		out = append(out, state.ContainerState{Name: c.Name,
			CPURequest: c.CPURequest, CPULimit: c.CPULimit,
			MemoryRequest: c.MemoryRequest, MemoryLimit: c.MemoryLimit,
			Presence: &state.RequestPresence{
				CPU: c.CPURequestSet, Memory: c.MemoryRequestSet}})
	}
	return out
}

// runFault maps a failed run to one of a fixed set of categories. Run wraps
// provider errors, so their messages are never repeated.
func runFault(err error) string {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	case errors.Is(err, agent.ErrProtocol):
		return "model protocol fault"
	case errors.Is(err, agent.ErrUnavailable):
		return "a required integration is not configured"
	}
	return "the model call or the investigation could not complete"
}

func wrapNoPlan(t agent.Termination) error {
	return fmt.Errorf("%w: %s", errNoPlan, t)
}

func planAthena() billing.AthenaConfig {
	cfg := billing.AthenaConfig{
		Database:       os.Getenv("CUR_DATABASE"),
		Table:          os.Getenv("CUR_TABLE"),
		OutputLocation: os.Getenv("CUR_OUTPUT_LOCATION"),
		WorkGroup:      os.Getenv("CUR_WORKGROUP"),
		Region:         os.Getenv("CUR_REGION"),
	}
	if cfg.WorkGroup == "" {
		cfg.WorkGroup = "primary"
	}
	return cfg
}

func planDataDelay() int {
	const defaultDelay = 48
	v := os.Getenv("CUR_DATA_DELAY_HOURS")
	if v == "" {
		return defaultDelay
	}
	hours := defaultDelay
	if _, err := fmt.Sscanf(v, "%d", &hours); err != nil || hours < 0 {
		return defaultDelay
	}
	return hours
}

// printPlanResult separates what Burn established from what the model wrote.
// Everything above the model-text block was validated against evidence;
// everything inside it is prose no part of validation looked at. The split is
// by provenance, not by content.
func printPlanResult(res agent.Result) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()

	fmt.Fprintf(w, "\nRESULT\t%s\n", res.Termination)
	fmt.Fprintf(w, "STEPS\t%d of budget, %d model calls, %d tool calls, %d retries\n",
		res.Spent.Steps, res.Spent.ModelCalls, res.Spent.ToolCalls, res.Spent.Retries)
	fmt.Fprintf(w, "TOKENS\t%d in, %d out\n", res.Spent.InputTokens, res.Spent.OutputTokens)
	fmt.Fprintf(w, "ELAPSED\t%s\n", res.Spent.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(w, "EVIDENCE\t%d records\n", len(res.Ledger))

	if res.Plan == nil {
		fmt.Fprintf(w, "\nNo plan was produced.\n")
		return
	}
	p := res.Plan

	fmt.Fprintf(w, "\nVALIDATED AGAINST EVIDENCE\n")
	fmt.Fprintf(w, "TARGET\t%s %s/%s\n", p.Target.Kind, p.Target.Namespace, p.Target.Name)
	fmt.Fprintf(w, "READINESS\t%s\n", p.Readiness)

	fmt.Fprintf(w, "\nRESOURCE\tCURRENT\tPROPOSED\tCHANGE\n")
	fmt.Fprintf(w, "cpu (millicores)\t%s\t%s\t%s\n",
		planValue(p.Current.CPUMillicores), planValue(p.Proposed.CPUMillicores),
		planChange(p.Current.CPUMillicores, p.Proposed.CPUMillicores))
	fmt.Fprintf(w, "memory (bytes)\t%s\t%s\t%s\n",
		planValue(p.Current.MemoryBytes), planValue(p.Proposed.MemoryBytes),
		planChange(p.Current.MemoryBytes, p.Proposed.MemoryBytes))

	if p.ExpectedSavings != nil {
		fmt.Fprintf(w, "\nESTIMATED OPPORTUNITY\t$%.2f/mo\t%s\n",
			p.ExpectedSavings.Amount, planSource(p.ExpectedSavings))
	}
	for _, b := range p.Blockers {
		fmt.Fprintf(w, "BLOCKER\t%s\n", b)
	}
	for _, u := range p.UnsupportedPrerequisites {
		fmt.Fprintf(w, "NOT COLLECTED\t%s\n", u)
	}

	fmt.Fprintf(w, "\nEstimated opportunity is a modelled saving read from the cited\n")
	fmt.Fprintf(w, "evidence. It is not an allocated cost and not a realized billing\n")
	fmt.Fprintf(w, "saving; only reconciliation against the bill can show what was\n")
	fmt.Fprintf(w, "actually saved. Where one resource rises and another falls, the\n")
	fmt.Fprintf(w, "figure prices the proposal as a whole, not each resource.\n")
	fmt.Fprintf(w, "\nThis plan is an investigation result, not authorization to apply\n")
	fmt.Fprintf(w, "it. An empty blocker list means none were found in the evidence\n")
	fmt.Fprintf(w, "collected, not that the change is safe. Applying it stays a\n")
	fmt.Fprintf(w, "human decision.\n")
	fmt.Fprintf(w, "\nValidation establishes that every figure came from the evidence\n")
	fmt.Fprintf(w, "it cites. It says nothing about whether applying the change is\n")
	fmt.Fprintf(w, "operationally safe.\n")

	fmt.Fprintf(w, "\nMODEL TEXT — UNVERIFIED\n")
	fmt.Fprintf(w, "The model wrote the following. None of it was checked against the\n")
	fmt.Fprintf(w, "evidence, and none of it is a finding. Read any claim of a saving\n")
	fmt.Fprintf(w, "already realized, or of there being no risk, as the model's wording\n")
	fmt.Fprintf(w, "and not as a conclusion Burn reached.\n")
	fmt.Fprintf(w, "STATED GOAL\t%s\n", p.Goal)
	fmt.Fprintf(w, "PLAN ID\t%s\n", p.ID)
	fmt.Fprintf(w, "STATED TIME\t%s\n", p.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "STATED CONFIDENCE\t%s\t(the model's own judgement, not a measurement)\n", p.Confidence)
}

// planValue prints the figure as it was validated. Millicores can be
// fractional, so the amount is never rounded here.
func planValue(v *plan.Value) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatFloat(v.Amount, 'f', -1, 64)
}

// planChange names the direction per resource so a proposal that lowers one
// and raises another cannot read as a uniform reduction.
func planChange(current, proposed *plan.Value) string {
	if current == nil || proposed == nil {
		return "-"
	}
	delta := proposed.Amount - current.Amount
	switch {
	case delta < 0:
		return "reduction of " + strconv.FormatFloat(-delta, 'f', -1, 64)
	case delta > 0:
		return "increase of " + strconv.FormatFloat(delta, 'f', -1, 64)
	}
	return "unchanged"
}

func planSource(v *plan.Value) string {
	return fmt.Sprintf("%s:%s", v.Source.EvidenceID, v.Source.Path)
}
