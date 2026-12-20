package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/tanrikuluozlem/burn/internal/github"
	"github.com/tanrikuluozlem/burn/internal/operator"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

var (
	execState      string
	execKubeconfig string
	execContext    string
	execOperator   string
	execPolicyPath string
	execMapPath    string
	execTTL        time.Duration
	execDigest     string
	execRollback   bool
	execOutput     string
)

// The two files an operator writes, shown with every field, so an example
// cannot drift into documenting a schema that no longer loads.
// TestExecDocumentedExamplesLoad reads them through the decoder the flags use.
const execPolicyExample = `{
  "namespaces": ["prod"],
  "kinds": ["Deployment"],
  "max_reduction_percent": 50,
  "min_replicas": 2,
  "require_pdb": true,
  "allow_hpa": false
}`

const execMappingExample = `{
  "rules": [
    {
      "workload": {"namespace": "prod", "kind": "Deployment", "name": "api"},
      "source": {
        "repo_url": "https://github.com/example/infra",
        "branch": "main",
        "path": "apps/api/deployment.yaml"
      },
      "expect": {"controller": "argocd", "application": "shop"}
    }
  ]
}`

// execCmd is hidden: the execution lifecycle is not a released interface, and
// the Git credential it needs must never be required by the read-only commands.
var execCmd = &cobra.Command{
	Use:    "exec",
	Short:  "Operator-controlled execution of an approved optimization",
	Hidden: true,
	Long: `Inspect, authorize and execute an optimization plan.

Nothing here runs without an explicit operator decision. The model proposes;
policy, the repository mapping and the approval decide. Burn opens a pull
request against the repository that defines the workload and never merges it,
and never mutates Kubernetes.

--policy takes a file of this shape:

` + execPolicyExample + `

--repo-map says which repository defines each workload. Burn refuses a
workload nothing maps, and never infers a destination from the cluster.
"expect" is optional: stated, the cluster's own ownership markers must agree
with it, and a disagreement refuses rather than being resolved either way.

` + execMappingExample + `

Unknown fields are refused in both.`,
	SilenceUsage: true,
}

func init() {
	f := execCmd.PersistentFlags()
	f.StringVar(&execState, "state", "", "directory holding execution records (required)")
	f.StringVar(&execKubeconfig, "kubeconfig", "", "path to kubeconfig file")
	f.StringVar(&execContext, "context", "", "kubeconfig context to use")
	f.StringVar(&execOperator, "operator", "", "identity recorded against the decision (default: $USER)")
	f.StringVar(&execPolicyPath, "policy", "", "path to the execution policy file")
	f.StringVar(&execMapPath, "repo-map", "", "path to the workload-to-repository mapping file")
	f.StringVarP(&execOutput, "output", "o", "table", "output format (table|json)")

	approve := execSub("approve", "Authorize the exact operation for a run", runExecApprove)
	approve.Flags().DurationVar(&execTTL, "ttl", time.Hour, "how long the approval remains valid")
	approve.Flags().StringVar(&execDigest, "digest", "",
		"the operation digest shown by `exec show` (required): approval is refused unless the operation "+
			"still resolves to exactly this")
	_ = approve.MarkFlagRequired("digest")
	rollbackApprove := execSub("rollback-approve", "Authorize undoing a run's change", runExecRollbackApprove)
	rollbackApprove.Flags().DurationVar(&execTTL, "ttl", time.Hour, "how long the approval remains valid")

	execSub("list", "List persisted runs", runExecList)
	execSub("show", "Inspect a run, its evidence and the proposed operation", runExecShow)
	execSub("apply", "Execute the approved operation", runExecApply)
	reconcile := execSub("reconcile", "Establish what exists remotely, without mutating anything", runExecReconcile)
	reconcile.Flags().BoolVar(&execRollback, "rollback", false,
		"observe the rollback's own artifacts instead of the forward operation's")
	execSub("verify", "Acquire fresh rollout evidence for a run's change", runExecVerify)
	execSub("outcome", "Report the operational and financial outcome", runExecOutcome)
	execSub("withdraw", "Close this run's unmerged pull request and end the run", runExecWithdraw)
	execSub("rollback", "Execute the authorized rollback", runExecRollback)
	execSub("settle", "Settle the rollback lifecycle from acquired evidence", runExecSettle)

	rootCmd.AddCommand(execCmd)
}

func execSub(use, short string, run func(*cobra.Command, []string) error) *cobra.Command {
	args := cobra.ExactArgs(1)
	if use == "list" {
		args = cobra.NoArgs
	} else {
		use += " <run-id>"
	}
	c := &cobra.Command{Use: use, Short: short, Args: args, RunE: run, SilenceUsage: true}
	execCmd.AddCommand(c)
	return c
}

func execSignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// execConfig assembles the trusted configuration. Every value comes from a
// flag, a file the operator wrote or the process environment.
func execConfig() (operator.Config, error) {
	switch execOutput {
	case "table", "json":
	default:
		return operator.Config{}, fmt.Errorf("invalid output format %q: use table or json", execOutput)
	}
	if execState == "" {
		return operator.Config{}, fmt.Errorf("--state is required: it is where execution records live")
	}
	who := execOperator
	if who == "" {
		who = os.Getenv("USER")
	}
	if who == "" {
		return operator.Config{}, fmt.Errorf("--operator is required: nothing here can discover who is acting")
	}

	cfg := operator.Config{
		StateRoot: execState, Kubeconfig: execKubeconfig, Kubecontext: execContext,
		Operator: who, Token: github.NewSecret(os.Getenv("GITHUB_TOKEN")),
	}
	if execPolicyPath != "" {
		if err := readJSONFile(execPolicyPath, &cfg.Policy); err != nil {
			return operator.Config{}, fmt.Errorf("read policy: %w", err)
		}
	}
	if execMapPath != "" {
		if err := readJSONFile(execMapPath, &cfg.Mapping); err != nil {
			return operator.Config{}, fmt.Errorf("read repository mapping: %w", err)
		}
	}
	return cfg, nil
}

func readJSONFile(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// A typo in an operator's policy file must not read as a permissive default.
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	// The test is for EOF, not Decoder.More: More reports false for a stray
	// closing delimiter, so it alone accepts `{...}}`.
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%s: trailing content after the configuration object", path)
	}
	return nil
}

func execBoundary() (*operator.Boundary, error) {
	cfg, err := execConfig()
	if err != nil {
		return nil, err
	}
	return operator.New(cfg)
}

func runExecList(_ *cobra.Command, _ []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ids, err := b.Runs()
	if err != nil {
		return err
	}
	if execOutput == "json" {
		return emitJSON(ids)
	}
	w := tabwriter.NewWriter(execStdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, "RUN\tPHASE\tWORKLOAD")
	for _, id := range ids {
		r, err := b.Run(id)
		if err != nil {
			fmt.Fprintf(w, "%s\t(unreadable)\t\n", id[:12])
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", id[:12], r.Phase, r.Target)
	}
	return nil
}

func runExecShow(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()

	run, err := b.Run(args[0])
	if err != nil {
		return err
	}
	// The proposal reads the cluster and the trusted mapping. It is reported
	// separately from the record so a reader can see which is which.
	prop, perr := b.Prepare(ctx, args[0])

	if execOutput == "json" {
		out := map[string]any{"run": run}
		if perr == nil {
			out["proposal"] = map[string]any{
				"subject": prop.Subject, "current": prop.Current,
				"source": prop.Mapping.Source, "ownership": prop.Mapping.Ownership,
				"allowed": prop.Decision.Allowed, "reasons": prop.Decision.Reasons,
				"container": prop.Operation.Container, "digest": prop.Digest,
			}
		} else {
			out["proposal_error"] = perr.Error()
		}
		return emitJSON(out)
	}

	w := tabwriter.NewWriter(execStdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "Run\t%s\n", run.ID)
	fmt.Fprintf(w, "Phase\t%s\n", run.Phase)
	fmt.Fprintf(w, "Workload\t%s (uid %s)\n", run.Target, run.Target.UID)
	fmt.Fprintf(w, "Recorded at\t%s\n", run.Target.ResourceVersion)
	if run.Plan != nil {
		fmt.Fprintf(w, "Goal\t%s\n", run.Plan.Goal)
		fmt.Fprintf(w, "Current requests\t%s\n", describeResources(run.Plan.Current))
		fmt.Fprintf(w, "Proposed requests\t%s\n", describeResources(run.Plan.Proposed))
	}
	fmt.Fprintf(w, "Baseline\t%s\n", describeBaseline(run.Baseline))
	if run.Approval != nil {
		fmt.Fprintf(w, "Approved by\t%s (attribution only)\n", run.Approval.Operator)
		fmt.Fprintf(w, "Operation digest\t%s\n", run.Approval.OperationDigest)
	}
	if run.Operation != nil {
		a := run.Operation.Authorized
		fmt.Fprintf(w, "Destination\t%s@%s:%s\n", a.RepoURL, a.Base, a.Path)
		fmt.Fprintf(w, "Head branch\t%s\n", a.Head)
		fmt.Fprintf(w, "Operation status\t%s\n", run.Operation.Status)
		if run.Operation.PRURL != "" {
			fmt.Fprintf(w, "Pull request\t%s\n", run.Operation.PRURL)
		}
	}
	w.Flush()

	if perr != nil {
		fmt.Fprintf(execStdout, "\nProposal unavailable: %v\n", perr)
		return nil
	}
	w = tabwriter.NewWriter(execStdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintf(w, "\nLive workload\t%s (uid %s, rv %s)\n", prop.Current, prop.Current.UID, prop.Current.ResourceVersion)
	fmt.Fprintf(w, "Replicas\t%d\tPDB %t\tHPA %t\n", prop.Subject.Replicas, prop.Subject.HasPDB, prop.Subject.HasHPA)
	fmt.Fprintf(w, "Repository\t%s\n", prop.Mapping.Source)
	if prop.Mapping.Ownership.Application != "" {
		fmt.Fprintf(w, "Cluster says managed by\t%s %s\n", prop.Mapping.Ownership.Controller, prop.Mapping.Ownership.Application)
	}
	fmt.Fprintf(w, "Policy\t%s\n", describeDecision(prop.Decision))
	if prop.Operation.Container != "" {
		fmt.Fprintf(w, "Container\t%s\n", prop.Operation.Container)
		fmt.Fprintf(w, "Operation digest\t%s\n", prop.Digest)
		fmt.Fprintf(w, "\nTo authorize exactly this:\tburn exec approve %s --digest %s\n",
			prop.Run.ID, prop.Digest)
	}
	return nil
}

func runExecApprove(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	run, err := b.Approve(ctx, args[0], execTTL, execDigest)
	if err != nil {
		return err
	}
	return emit(map[string]any{
		"run": run.ID, "target": run.Target.String(), "approved_by": b.Operator(),
		"operation_digest": run.Approval.OperationDigest,
		"expires_at":       run.Approval.ExpiresAt.Format(time.RFC3339),
	}, "approved %s for %s; the approval is bound to operation %s and expires %s",
		run.ID[:12], run.Target, run.Approval.OperationDigest[:12],
		run.Approval.ExpiresAt.Format(time.RFC3339))
}

func runExecApply(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	rec, err := b.Apply(ctx, args[0])
	if err != nil {
		return err
	}
	// Burn never merges its own pull request; the note says so in the table
	// form, and the record says so by carrying no merge of its own.
	return emit(rec, "dispatched: %s\npull request: %s\nBurn does not merge its own pull request.",
		rec.Status, rec.PRURL)
}

func runExecReconcile(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	// Forward and rollback artifacts are observed separately: one cannot
	// satisfy the other.
	observe := b.Reconcile
	if execRollback {
		observe = b.ReconcileRollback
	}
	rec, err := observe(ctx, args[0])
	if err != nil {
		return err
	}
	if execOutput == "json" {
		return emitJSON(rec)
	}
	fmt.Fprintf(execStdout, "%s: %s\n", rec.Finding, rec.Detail)
	return nil
}

func runExecVerify(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	v, err := b.Verify(ctx, args[0])
	if err != nil {
		return err
	}
	if execOutput == "json" {
		return emitJSON(v)
	}
	fmt.Fprintf(execStdout, "%s: %s\n", v.Result, v.Reason)
	fmt.Fprintf(execStdout, "spec matches: %t  healthy: %t  generation %d of %d\n",
		v.SpecMatches, v.Healthy, v.ObservedGeneration, v.Generation)
	return nil
}

func runExecOutcome(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	rep, err := b.Outcome(ctx, args[0])
	if err != nil {
		return err
	}
	if execOutput == "json" {
		return emitJSON(rep)
	}
	w := tabwriter.NewWriter(execStdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintf(w, "Operational\t%s\t%s\n", rep.Operational, rep.OpReason)
	fmt.Fprintf(w, "Financial\t%s\t%s\n", rep.Financial, rep.FinReason)
	fmt.Fprintf(w, "Savings estimated\t%t\n", rep.Facts.SavingsEstimated)
	fmt.Fprintf(w, "Savings verified\t%t\t(Burn does not read the bill after a change)\n", rep.Facts.SavingsVerified)
	if rep.Unattributed != "" {
		fmt.Fprintf(w, "Unattributed\t%s\n", rep.Unattributed)
	}
	return nil
}

func runExecRollbackApprove(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	run, err := b.ApproveRollback(ctx, args[0], execTTL)
	if err != nil {
		return err
	}
	return emit(map[string]any{
		"run": run.ID, "target": run.Target.String(), "approved_by": b.Operator(),
		"rollback_operation_digest": run.RollbackApproval.OperationDigest,
		"expires_at":                run.RollbackApproval.ExpiresAt.Format(time.RFC3339),
	}, "rollback approved for %s, bound to operation %s",
		run.ID[:12], run.RollbackApproval.OperationDigest[:12])
}

func runExecWithdraw(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	rec, err := b.Withdraw(ctx, args[0])
	if err != nil {
		return err
	}
	return emit(rec, "withdrawn: %s\nrequest %d is closed unmerged; the branch is left in place",
		rec.Status, rec.PRNumber)
}

func runExecRollback(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	rec, err := b.ApplyRollback(ctx, args[0])
	if err != nil {
		return err
	}
	return emit(rec, "rollback dispatched: %s\nrevert request: %s", rec.Status, rec.PRURL)
}

func runExecSettle(_ *cobra.Command, args []string) error {
	b, err := execBoundary()
	if err != nil {
		return err
	}
	ctx, stop := execSignalContext()
	defer stop()
	rec, err := b.Settle(ctx, args[0])
	if err != nil {
		return err
	}
	return emit(rec, "rollback is now %s", rec.Status)
}

// execStdout is where results are written, a variable so a test reads back
// exactly what a caller would receive.
var execStdout io.Writer = os.Stdout

func emitJSON(v any) error {
	enc := json.NewEncoder(execStdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// emit writes one result in the requested format. Every command reporting an
// outcome goes through it, so --output json never yields unparseable prose.
func emit(v any, human string, args ...any) error {
	if execOutput == "json" {
		return emitJSON(v)
	}
	_, err := fmt.Fprintf(execStdout, human+"\n", args...)
	return err
}

func describeBaseline(b *state.Baseline) string {
	if b == nil {
		return "none recorded"
	}
	return fmt.Sprintf("%s (%s)", b.Availability, b.Reason)
}

func describeDecision(d policy.Decision) string {
	if d.Allowed {
		return "allows this change"
	}
	return "refuses: " + d.Error()
}

// describeResources renders a plan's resource block. An absent figure is
// reported as absent: the plan distinguishes "leave it alone" from zero.
func describeResources(r plan.Resources) string {
	cpu, mem := "unchanged", "unchanged"
	if r.CPUMillicores != nil {
		cpu = fmt.Sprintf("%.0fm", r.CPUMillicores.Amount)
	}
	if r.MemoryBytes != nil {
		mem = fmt.Sprintf("%.0f bytes", r.MemoryBytes.Amount)
	}
	return "cpu " + cpu + ", memory " + mem
}
