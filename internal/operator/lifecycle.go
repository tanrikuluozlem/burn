package operator

import (
	"context"
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/patch"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// facts are the workload as it stands now, read at an authorization boundary.
// Policy is evaluated against these and never against the plan's description of
// the workload.
type facts struct {
	target      state.TargetRef
	subject     policy.Subject
	labels      map[string]string
	annotations map[string]string
	// containers is the pod template's resource requests as they stand now, so
	// the pre-change state a run recorded can be confirmed rather than assumed.
	containers []state.ContainerRequests
}

// read gathers the facts an approval is judged on.
//
// Autoscaler state is required, not optional: policy refuses a workload under a
// HorizontalPodAutoscaler unless AllowHPA is set, so a read this cannot perform
// leaves the question unanswered and the approval is refused. Reporting "no
// autoscaler" when the API would not say is how that control would be defeated.
func (b *Boundary) read(ctx context.Context, kind, namespace, name string) (facts, error) {
	if err := b.clientset(); err != nil {
		return facts{}, err
	}
	var (
		meta       metav1.ObjectMeta
		podMeta    metav1.ObjectMeta
		containers []corev1.Container
		replicas   int32
	)
	switch kind {
	case "Deployment":
		d, err := b.client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return facts{}, fmt.Errorf("read deployment %s/%s: %w", namespace, name, err)
		}
		meta, podMeta = d.ObjectMeta, d.Spec.Template.ObjectMeta
		containers = d.Spec.Template.Spec.Containers
		replicas = deploymentReplicas(d)
	case "StatefulSet":
		s, err := b.client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return facts{}, fmt.Errorf("read statefulset %s/%s: %w", namespace, name, err)
		}
		meta, podMeta = s.ObjectMeta, s.Spec.Template.ObjectMeta
		containers = s.Spec.Template.Spec.Containers
		if s.Spec.Replicas != nil {
			replicas = *s.Spec.Replicas
		}
	case "DaemonSet":
		d, err := b.client.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return facts{}, fmt.Errorf("read daemonset %s/%s: %w", namespace, name, err)
		}
		meta, podMeta = d.ObjectMeta, d.Spec.Template.ObjectMeta
		containers = d.Spec.Template.Spec.Containers
		replicas = d.Status.DesiredNumberScheduled
	default:
		return facts{}, fmt.Errorf("%w: %q is not a kind Burn executes against", execute.ErrNotEligible, kind)
	}

	hasPDB, err := b.coveredByPDB(ctx, namespace, podMeta.Labels)
	if err != nil {
		return facts{}, err
	}
	hasHPA, err := b.scaledByHPA(ctx, namespace, kind, name)
	if err != nil {
		return facts{}, err
	}

	return facts{
		target: state.TargetRef{Kind: kind, Namespace: namespace, Name: name,
			UID: string(meta.UID), ResourceVersion: meta.ResourceVersion,
			Generation: meta.Generation},
		subject: policy.Subject{Kind: kind, Namespace: namespace, Name: name,
			Replicas: replicas, HasPDB: hasPDB, HasHPA: hasHPA},
		labels:      meta.Labels,
		annotations: meta.Annotations,
		containers:  requestsOf(containers),
	}, nil
}

// requestsOf keeps an absent request apart from one of zero. Only requests are
// read; nothing else from a container may enter this path.
func requestsOf(containers []corev1.Container) []state.ContainerRequests {
	out := make([]state.ContainerRequests, 0, len(containers))
	for _, c := range containers {
		out = append(out, state.ContainerRequests{
			Name: c.Name,
			CPU:  quantityOf(c.Resources.Requests, corev1.ResourceCPU),
			Mem:  quantityOf(c.Resources.Requests, corev1.ResourceMemory),
		})
	}
	return out
}

func quantityOf(list corev1.ResourceList, name corev1.ResourceName) state.ResourceValue {
	q, ok := list[name]
	if !ok {
		return state.ResourceValue{}
	}
	return state.ResourceValue{Present: true, Quantity: q.String()}
}

// deploymentReplicas reports what the spec asks for. The API field is a pointer
// to distinguish explicit zero from unset, and an unset one defaults to 1.
func deploymentReplicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

func (b *Boundary) coveredByPDB(ctx context.Context, namespace string, podLabels map[string]string) (bool, error) {
	list, err := b.client.PolicyV1().PodDisruptionBudgets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list disruption budgets in %s: %w", namespace, err)
	}
	for _, p := range list.Items {
		if p.Spec.Selector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(p.Spec.Selector)
		if err != nil {
			continue
		}
		if sel.Matches(labels.Set(podLabels)) {
			return true, nil
		}
	}
	return false, nil
}

// scaledByHPA reports whether an autoscaler targets this workload. A failure to
// read is returned, never reported as absence.
func (b *Boundary) scaledByHPA(ctx context.Context, namespace, kind, name string) (bool, error) {
	list, err := b.client.AutoscalingV2().HorizontalPodAutoscalers(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list autoscalers in %s: %w", namespace, err)
	}
	for _, h := range list.Items {
		if h.Spec.ScaleTargetRef.Kind == kind && h.Spec.ScaleTargetRef.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// Observation is what the investigation saw. All of it is evidence about one
// moment, and none of it is recomputed later.
type Observation struct {
	Target   state.TargetRef
	PreState []state.ContainerState
	// Ownership is the cluster's own claim about who manages the workload,
	// recorded so a change of manager invalidates the run.
	Ownership *state.OwnershipRef
	// Baseline is what the provider billed. Nil when none was reached.
	Baseline *state.Baseline
}

// Save records a validated plan against the workload the investigation read.
//
// The observation comes from that investigation, not from a fresh lookup, and
// the store refuses to change it afterwards.
//
// Forward execution requires the generation, request presence and ownership
// recorded here. A run saved without them stays readable and reconcilable, and
// cannot dispatch.
func (b *Boundary) Save(p *plan.Plan, obs Observation) (*state.Run, error) {
	run, err := state.NewRun(p, obs.Target, obs.PreState, b.now())
	if err != nil {
		return nil, err
	}
	run.Ownership = obs.Ownership
	// A run with no baseline cannot be dispatched. Recording that no billing
	// evidence was reached is a statement that somebody looked, and it is only
	// correct when none was.
	run.Baseline = obs.Baseline
	if run.Baseline == nil {
		run.Baseline = state.UnavailableBaseline(b.now(),
			state.BaselineScope{Namespace: obs.Target.Namespace, Kind: obs.Target.Kind,
				Workload: obs.Target.Name},
			"no billing reconciliation was recorded for this run")
	}
	if err := b.store.Create(run); err != nil {
		return nil, err
	}
	return run, nil
}

// Proposal is what an operator is asked to authorize, resolved from trusted
// configuration and the workload as it stands now.
type Proposal struct {
	Run       *state.Run
	Subject   policy.Subject
	Current   state.TargetRef
	Mapping   *gitops.Resolution
	Operation execute.Operation
	Decision  policy.Decision
	// Live is the workload's requests as they stand now, read with the rest of
	// the evidence this proposal was judged on.
	Live []state.ContainerRequests
	// Digest identifies the operation above. It is what an approval binds to,
	// and on its own it authorizes nothing.
	Digest string
}

// Prepare resolves what would be executed without authorizing or writing
// anything. Approve and Apply recompute it rather than trusting a caller's copy.
func (b *Boundary) Prepare(ctx context.Context, runID string) (*Proposal, error) {
	run, err := b.store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Plan == nil {
		return nil, fmt.Errorf("%w: run %s carries no plan", execute.ErrNotEligible, runID)
	}

	f, err := b.read(ctx, run.Target.Kind, run.Target.Namespace, run.Target.Name)
	if err != nil {
		return nil, err
	}
	// Identity first: a workload recreated under the same name is a different
	// object and inherits nothing from this run.
	if !run.Target.SameObject(f.target) {
		return nil, fmt.Errorf("%w: %s now carries uid %q, not %q: the workload was replaced",
			execute.ErrNotEligible, run.Target, f.target.UID, run.Target.UID)
	}

	res, err := b.mapping.Resolve(gitops.WorkloadKey{
		Namespace: run.Target.Namespace, Kind: run.Target.Kind, Name: run.Target.Name,
	}, run.Target.UID, f.labels, f.annotations)
	if err != nil {
		return nil, err
	}
	// Checked for continuity, never believed: a different manager means the
	// manifest this run would change may no longer be the one in effect.
	// Dispatch checks it again against its own reading.
	if err := run.Ownership.Matches(ownershipOf(res)); err != nil {
		return nil, fmt.Errorf("%w: %v", execute.ErrNotEligible, err)
	}

	p := &Proposal{
		Run: run, Subject: f.subject, Current: f.target, Mapping: res,
		Live:     f.containers,
		Decision: policy.Evaluate(b.policy, f.subject, run.Plan),
	}

	// One preview is one moment: the grant below and the patch it produces are
	// evaluated against this instant, so a moving clock cannot expire an
	// approval before it is used.
	now := b.now()

	// An unapproved run still gets the concrete operation, so an operator can
	// inspect what would be written before authorizing it. The approval below
	// is provisional and never persisted; patch.Generate requires one because
	// it refuses to write for a plan nobody approved.
	approval := run.Approval
	if approval == nil {
		if !p.Decision.Allowed {
			return p, nil
		}
		provisional, err := policy.Grant(p.Decision, run.Plan, run.Target.UID, b.operator, now, time.Minute)
		if err != nil {
			return nil, err
		}
		approval = provisional
	}
	op, err := b.operationWith(run, approval, res, now)
	if err != nil {
		return nil, err
	}
	p.Operation, p.Digest = op, op.Digest()
	return p, nil
}

// ownershipOf carries the resolved reading into durable form, the one place
// markers become a record.
func ownershipOf(res *gitops.Resolution) state.OwnershipRef {
	if res == nil {
		return state.OwnershipRef{}
	}
	return state.OwnershipRef{
		Controller:  res.Ownership.Controller,
		Application: res.Ownership.Application,
		Conflicted:  res.Ownership.Conflicted,
	}
}

// isOperationDigest answers whether a string has the shape execute.Operation
// produces: a sha-256 as 64 lower-case hexadecimal characters.
func isOperationDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// operationWith rebuilds the concrete operation from the run and the resolved
// destination. patch.Generate is deterministic, so this reproduces the digest
// the approval was bound to rather than storing a second copy of it.
func (b *Boundary) operationWith(run *state.Run, approval *policy.Approval,
	res *gitops.Resolution, now time.Time) (execute.Operation, error) {

	pt, err := patch.Generate(patch.Request{
		Plan: run.Plan, Approval: approval, Target: run.Target,
		PreState: run.PreState, Now: now,
	})
	if err != nil {
		return execute.Operation{}, err
	}
	return execute.Operation{Source: res.Source, Target: run.Target,
		Container: pt.Container, Patch: pt.Document}, nil
}

// Approve records the operator's decision and binds it to one operation.
//
// Policy is evaluated against the workload as it stands now. The approval is
// bound to the operation digest, so it authorizes that repository, branch,
// path, container and patch and nothing else.
func (b *Boundary) Approve(ctx context.Context, runID string, ttl time.Duration, expect string) (*state.Run, error) {
	prop, err := b.Prepare(ctx, runID)
	if err != nil {
		return nil, err
	}
	run := prop.Run
	if run.Approval != nil {
		return nil, fmt.Errorf("%w: run %s is already approved", execute.ErrNotEligible, runID)
	}
	if !prop.Decision.Allowed {
		return nil, fmt.Errorf("%w: %s", execute.ErrNotEligible, prop.Decision.Error())
	}
	// The operator names the operation they inspected; without it an approval
	// would cover whatever the destination, patch and policy resolve to at
	// this instant. Required here rather than in the CLI so no caller can skip
	// it.
	switch {
	case expect == "":
		return nil, fmt.Errorf("%w: approving run %s needs the digest of the operation that was "+
			"inspected; `burn exec show %s` prints it", execute.ErrNotEligible, runID, runID)
	case !isOperationDigest(expect):
		return nil, fmt.Errorf("%w: %q is not an operation digest; it is 64 lower-case hexadecimal "+
			"characters, as `burn exec show %s` prints", execute.ErrNotEligible, expect, runID)
	case expect != prop.Digest:
		return nil, fmt.Errorf("%w: the operation now resolves to %s, not the %s that was inspected",
			execute.ErrNotEligible, prop.Digest, expect)
	}

	// Grant and patch share one instant, as in Prepare.
	now := b.now()
	approval, err := policy.Grant(prop.Decision, run.Plan, run.Target.UID, b.operator, now, ttl)
	if err != nil {
		return nil, err
	}
	// The approval has to exist before the patch, because patch.Generate
	// refuses to write for a plan nobody approved.
	op, err := b.operationWith(run, approval, prop.Mapping, now)
	if err != nil {
		return nil, err
	}
	if err := approval.Bind(op.Digest()); err != nil {
		return nil, err
	}

	return b.store.Update(runID, func(r *state.Run) error {
		if r.Approval != nil {
			return fmt.Errorf("%w: run %s was approved while this one was prepared",
				execute.ErrNotEligible, runID)
		}
		r.Approval = approval
		return r.To(state.PhaseApproved, b.now(), "approved by "+b.operator)
	})
}

// Apply executes the approved operation. Every precondition is re-checked
// against the record and the live workload immediately before dispatch, and
// again inside the claim transaction.
func (b *Boundary) Apply(ctx context.Context, runID string) (*state.OperationRecord, error) {
	prop, err := b.Prepare(ctx, runID)
	if err != nil {
		return nil, err
	}
	if prop.Run.Approval == nil {
		return nil, fmt.Errorf("%w: run %s has no approval", execute.ErrNotEligible, runID)
	}
	pf := execute.Preflight{
		Run: prop.Run, Policy: b.policy, Subject: prop.Subject, Current: prop.Current,
		Mapping: prop.Mapping, Operation: prop.Operation, Live: prop.Live, Now: b.now(),
	}
	pr, err := b.remote()
	if err != nil {
		return nil, err
	}
	return execute.Dispatch(ctx, pr, b.store, pf, b.clock())
}

// ApproveRollback records a second decision. The forward approval does not
// authorize undoing the change: policy is evaluated again, against the workload
// as it stands now.
func (b *Boundary) ApproveRollback(ctx context.Context, runID string, ttl time.Duration) (*state.Run, error) {
	run, err := b.store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if run.Operation == nil {
		return nil, fmt.Errorf("%w: run %s dispatched nothing to undo", execute.ErrNotEligible, runID)
	}
	if run.RollbackApproval != nil {
		return nil, fmt.Errorf("%w: run %s already has a rollback approval", execute.ErrNotEligible, runID)
	}

	f, err := b.read(ctx, run.Target.Kind, run.Target.Namespace, run.Target.Name)
	if err != nil {
		return nil, err
	}
	if !run.Target.SameObject(f.target) {
		return nil, fmt.Errorf("%w: %s now carries uid %q: the workload was replaced",
			execute.ErrNotEligible, run.Target, f.target.UID)
	}
	d := policy.EvaluateRollback(b.policy, f.subject)
	if !d.Allowed {
		return nil, fmt.Errorf("%w: %s", execute.ErrNotEligible, d.Error())
	}

	undo, err := execute.UndoOf(run)
	if err != nil {
		return nil, err
	}
	approval, err := policy.Grant(d, run.Plan, run.Target.UID, b.operator, b.now(), ttl)
	if err != nil {
		return nil, err
	}
	if err := approval.Bind(undo.Digest()); err != nil {
		return nil, err
	}

	return b.store.Update(runID, func(r *state.Run) error {
		if r.RollbackApproval != nil {
			return fmt.Errorf("%w: run %s was approved for rollback while this one was prepared",
				execute.ErrNotEligible, runID)
		}
		r.RollbackApproval = approval
		return nil
	})
}

// ApplyRollback restores the recorded values and opens a pull request for them.
func (b *Boundary) ApplyRollback(ctx context.Context, runID string) (*state.RollbackRecord, error) {
	run, err := b.store.Load(runID)
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	undo, err := execute.UndoOf(run)
	if err != nil {
		return nil, err
	}
	f, err := b.read(ctx, run.Target.Kind, run.Target.Namespace, run.Target.Name)
	if err != nil {
		return nil, err
	}
	res, err := b.mapping.Resolve(gitops.WorkloadKey{
		Namespace: run.Target.Namespace, Kind: run.Target.Kind, Name: run.Target.Name,
	}, run.Target.UID, f.labels, f.annotations)
	if err != nil {
		return nil, err
	}
	pf := execute.RollbackPreflight{
		Run: run, Policy: b.policy, Subject: f.subject, Current: f.target,
		Mapping: res, Operation: undo, Now: b.now(),
	}
	pr, err := b.remote()
	if err != nil {
		return nil, err
	}
	return execute.Rollback(ctx, pr, b.store, pf, b.clock())
}
