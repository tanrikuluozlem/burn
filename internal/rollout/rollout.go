// Package rollout observes whether a change reached the cluster. It reads; it
// never writes, and it never runs resident.
//
// The six questions below are deliberately separate, because collapsing them
// is how a tool reports success it has not seen:
//
//	source accepted     a pull request was merged
//	synchronized        a GitOps controller wrote the change to the cluster
//	observed            the workload controller has seen the new spec
//	progressing         it is acting on it
//	complete            every replica runs the new spec
//	healthy             those replicas are actually available
//
// A merged pull request is not a synchronized cluster. A synchronized cluster
// is not an observed generation. Ready replicas are not a verified
// application. Each step is reported on its own.
package rollout

import (
	"context"
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// Phase is how far an observation got. An observation that cannot answer
// stays at Unknown rather than becoming a success.
type Phase string

const (
	PhaseUnknown     Phase = "unknown"
	PhaseNotObserved Phase = "not_observed"
	PhaseProgressing Phase = "progressing"
	PhaseComplete    Phase = "complete"
	PhaseFailed      Phase = "failed"
	PhaseReplaced    Phase = "replaced"
)

// Workload is the controller status Burn reads. The fields are the union of
// what the three supported kinds expose, which is why Observe switches on the
// kind rather than treating them alike.
type Workload struct {
	Kind            string
	Namespace       string
	Name            string
	UID             string
	ResourceVersion string

	// Generation and ObservedGeneration answer whether the controller has
	// seen this spec: the Deployment docs define that as
	// status.observedGeneration equalling metadata.generation.
	Generation         int64
	ObservedGeneration int64

	// DesiredReplicas is spec.replicas: what the object asks for. It is a
	// pointer because the API field is one — "a pointer to distinguish
	// between explicit zero and not specified" (k8s.io/api v0.37.3) — and a
	// controller reporting no desired count leaves a question Burn refuses.
	DesiredReplicas *int32

	// The status counters, which are observations and never the desired
	// count. k8s.io/api v0.37.3 defines DeploymentStatus.Replicas as the
	// "total number of non-terminating pods targeted by this deployment", so
	// during a rollout it counts old and new pods together. Conflating the
	// two is how a half-finished rollout reads as complete.
	StatusReplicas      int32
	UpdatedReplicas     int32
	ReadyReplicas       int32
	AvailableReplicas   int32
	UnavailableReplicas int32

	// MinReadySeconds is carried for the reader, not for arithmetic:
	// AvailableReplicas already means ready for at least minReadySeconds.
	MinReadySeconds int32

	// Partition is spec.updateStrategy.rollingUpdate.partition. "During a
	// rolling update, all pods from ordinal Replicas-1 to Partition are
	// updated. All pods from ordinal Partition-1 to 0 remain untouched."
	// (k8s.io/api v0.37.3)
	Partition *int32

	// A StatefulSet rolling update is finished when the current revision has
	// caught up with the update revision.
	CurrentRevision string
	UpdateRevision  string

	// DaemonSet counts, named differently and meaning different things from a
	// Deployment's.
	DesiredNumberScheduled int32
	CurrentNumberScheduled int32
	UpdatedNumberScheduled int32
	NumberAvailable        int32
	NumberUnavailable      int32
	// NumberMisscheduled counts pods on nodes that should not run them. It
	// does not bear on whether the update converged.
	NumberMisscheduled int32

	// Conditions as the controller set them. Only Deployments carry
	// Progressing.
	Conditions []Condition

	// UpdateStrategy is spec.updateStrategy.type for a StatefulSet or
	// DaemonSet and spec.strategy.type for a Deployment. Some values mean a
	// template change never propagates on its own, which is a different
	// answer from a rollout that has not finished.
	UpdateStrategy string
	Paused         bool

	// Containers is the pod template's, not the running pods'. Verification
	// compares against the spec the controller is converging towards.
	Containers []Container
}

// Container is one pod-template container's resource requests as the spec
// states them. The quantities are kept as written: an absent request and a
// request of zero are different instructions.
type Container struct {
	Name     string
	Requests map[string]string
}

type Condition struct {
	Type    string
	Status  string
	Reason  string
	Message string
}

func (w Workload) condition(name string) (Condition, bool) {
	for _, c := range w.Conditions {
		if c.Type == name {
			return c, true
		}
	}
	return Condition{}, false
}

type Reader interface {
	ReadWorkload(ctx context.Context, ref state.TargetRef) (*Workload, error)
}

type Observation struct {
	At     time.Time
	Phase  Phase
	Reason string

	// Observed says the controller has seen the spec Burn is asking about.
	// Everything below it is meaningless until this is true.
	Observed bool
	Complete bool
	// Healthy says those replicas are available: a statement about replica
	// counts, not about whether the application works.
	Healthy bool

	Updated, Ready, Available, Unavailable, Desired int32
	// Existing is the status count of pods that exist, which is not the
	// desired count and is reported separately.
	Existing int32
}

// Succeeded is the only place a caller should ask whether it worked, and it
// is deliberately strict: unknown is not success.
func (o Observation) Succeeded() bool {
	return o.Phase == PhaseComplete && o.Observed && o.Complete && o.Healthy
}

// Observe reads once and reports what that read establishes. Waiting is the
// caller's business and bounded by its context; nothing here sleeps, polls or
// outlives the call.
func Observe(ctx context.Context, r Reader, ref state.TargetRef) (*Observation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w, err := r.ReadWorkload(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", ref, err)
	}
	if w == nil {
		return &Observation{At: time.Now().UTC(), Phase: PhaseUnknown,
			Reason: "the workload was not found"}, nil
	}

	// Identity first: a workload deleted and recreated under the same name is
	// a different object.
	if !ref.SameObject(state.TargetRef{UID: w.UID}) {
		return &Observation{At: time.Now().UTC(), Phase: PhaseReplaced,
			Reason: fmt.Sprintf("%s was replaced: the object now carries a different uid", ref)}, nil
	}

	// Has the controller seen the spec at all?
	if w.ObservedGeneration < w.Generation {
		return &Observation{At: time.Now().UTC(), Phase: PhaseNotObserved,
			Reason: fmt.Sprintf("the controller has observed generation %d of %d",
				w.ObservedGeneration, w.Generation)}, nil
	}

	switch w.Kind {
	case "Deployment":
		return observeDeployment(w), nil
	case "StatefulSet":
		return observeStatefulSet(w), nil
	case "DaemonSet":
		return observeDaemonSet(w), nil
	}
	return &Observation{At: time.Now().UTC(), Phase: PhaseUnknown,
		Reason: fmt.Sprintf("Burn does not know how %s rollouts finish", w.Kind)}, nil
}

// The three observers below follow kubectl's own rollout-status conditions,
// read from kubernetes/kubectl at tag v0.33.0,
// pkg/polymorphichelpers/rollout_status.go (fetched 2026-12-14), and the field
// meanings in k8s.io/api v0.37.3 apps/v1. Where Burn is stricter the comment
// says so.

// observeDeployment follows kubectl's condition set:
//
//	UpdatedReplicas   >= *spec.Replicas
//	status.Replicas   == UpdatedReplicas      (no old or surge pods left)
//	AvailableReplicas >= UpdatedReplicas
//
// The middle clause is the one counters alone get wrong: during a rolling
// update status.Replicas counts old and new pods together, so comparing
// UpdatedReplicas against it reports completion before the old pods go away.
func observeDeployment(w *Workload) *Observation {
	o := &Observation{At: time.Now().UTC(), Observed: true,
		Updated: w.UpdatedReplicas, Ready: w.ReadyReplicas,
		Available: w.AvailableReplicas, Unavailable: w.UnavailableReplicas,
		Existing: w.StatusReplicas}

	if c, ok := w.condition("Progressing"); ok && c.Status == "False" {
		o.Phase, o.Reason = PhaseFailed, deploymentFailure(c)
		return o
	}
	if w.DesiredReplicas == nil {
		o.Phase, o.Reason = PhaseUnknown, "the controller reported no desired replica count"
		return o
	}
	want := *w.DesiredReplicas
	o.Desired = want
	if want == 0 {
		o.Phase, o.Reason = PhaseUnknown, "the Deployment asks for no replicas"
		return o
	}

	o.Complete = w.UpdatedReplicas >= want && w.StatusReplicas == w.UpdatedReplicas
	o.Healthy = o.Complete && w.AvailableReplicas >= w.UpdatedReplicas && w.UnavailableReplicas == 0

	switch {
	case o.Complete && o.Healthy:
		o.Phase = PhaseComplete
		o.Reason = fmt.Sprintf("all %d replicas run the new spec and %d are available",
			w.UpdatedReplicas, w.AvailableReplicas)
	case w.UpdatedReplicas < want:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d of %d replicas updated", w.UpdatedReplicas, want)
	case w.StatusReplicas != w.UpdatedReplicas:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d replicas exist and %d run the new spec: %d old or surplus pods "+
			"have not gone away", w.StatusReplicas, w.UpdatedReplicas, w.StatusReplicas-w.UpdatedReplicas)
	default:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d of %d updated replicas are available, %d unavailable",
			w.AvailableReplicas, w.UpdatedReplicas, w.UnavailableReplicas)
	}
	return o
}

func deploymentFailure(c Condition) string {
	if c.Reason == "ProgressDeadlineExceeded" {
		return "the rollout exceeded its progress deadline"
	}
	if c.Reason != "" {
		return "the controller reports Progressing=False: " + c.Reason
	}
	return "the controller reports Progressing=False"
}

// observeStatefulSet has no Progressing condition. kubectl waits for
// updateRevision to become currentRevision, and for a partitioned update
// compares UpdatedReplicas against spec.Replicas minus the partition.
//
// Burn is stricter in one place: availability is read from
// AvailableReplicas, not ReadyReplicas. k8s.io/api v0.37.3 defines the first
// as pods "ready for at least minReadySeconds" and the second as pods merely
// carrying a Ready condition.
func observeStatefulSet(w *Workload) *Observation {
	o := &Observation{At: time.Now().UTC(), Observed: true,
		Updated: w.UpdatedReplicas, Ready: w.ReadyReplicas,
		Available: w.AvailableReplicas, Existing: w.StatusReplicas}

	if w.UpdateRevision == "" {
		o.Phase, o.Reason = PhaseUnknown, "the controller reported no update revision"
		return o
	}
	if w.DesiredReplicas == nil {
		o.Phase, o.Reason = PhaseUnknown, "the controller reported no desired replica count"
		return o
	}
	want := *w.DesiredReplicas
	o.Desired = want
	if want == 0 {
		o.Phase, o.Reason = PhaseUnknown, "the StatefulSet asks for no replicas"
		return o
	}

	// A partitioned update is a canary by design: the pods below the
	// partition keep the old spec and will never be updated. kubectl calls
	// that complete, which is right for kubectl's question and not for
	// Burn's: the workload is deliberately running two specs.
	if w.Partition != nil && *w.Partition > 0 {
		o.Phase = PhaseUnknown
		o.Reason = fmt.Sprintf("the update is partitioned at ordinal %d of %d replicas, so pods below "+
			"it keep the previous spec by design; whether this change is in effect has no single answer",
			*w.Partition, want)
		return o
	}

	o.Complete = w.CurrentRevision == w.UpdateRevision && w.UpdatedReplicas >= want
	o.Healthy = o.Complete && w.AvailableReplicas >= want

	switch {
	case o.Complete && o.Healthy:
		o.Phase = PhaseComplete
		o.Reason = fmt.Sprintf("the current revision is the update revision and all %d pods are "+
			"available", w.AvailableReplicas)
	case w.CurrentRevision != w.UpdateRevision:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("the current revision has not caught up with the update revision "+
			"(%d of %d pods updated)", w.UpdatedReplicas, want)
	case w.UpdatedReplicas < want:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d of %d pods updated", w.UpdatedReplicas, want)
	default:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d of %d pods are available (%d are ready but not yet available for "+
			"minReadySeconds=%d)", w.AvailableReplicas, want, w.ReadyReplicas-w.AvailableReplicas,
			w.MinReadySeconds)
	}
	return o
}

// observeDaemonSet counts nodes, not replicas. kubectl's conditions are
// UpdatedNumberScheduled >= DesiredNumberScheduled and NumberAvailable >=
// DesiredNumberScheduled.
func observeDaemonSet(w *Workload) *Observation {
	o := &Observation{At: time.Now().UTC(), Observed: true,
		Updated: w.UpdatedNumberScheduled, Ready: w.NumberAvailable,
		Available: w.NumberAvailable, Unavailable: w.NumberUnavailable,
		Desired: w.DesiredNumberScheduled, Existing: w.CurrentNumberScheduled}

	if w.DesiredNumberScheduled == 0 {
		o.Phase, o.Reason = PhaseUnknown, "the DaemonSet is scheduled onto no nodes"
		return o
	}
	o.Complete = w.UpdatedNumberScheduled >= w.DesiredNumberScheduled
	o.Healthy = o.Complete && w.NumberAvailable >= w.DesiredNumberScheduled && w.NumberUnavailable == 0

	// Misscheduled pods say nothing about whether the update converged, so
	// they are reported and not treated as failure.
	misscheduled := ""
	if w.NumberMisscheduled > 0 {
		misscheduled = fmt.Sprintf(" (%d pods are misscheduled)", w.NumberMisscheduled)
	}

	switch {
	case o.Complete && o.Healthy:
		o.Phase = PhaseComplete
		o.Reason = fmt.Sprintf("all %d scheduled nodes run the new spec and are available%s",
			w.DesiredNumberScheduled, misscheduled)
	case o.Complete:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("all %d nodes updated, %d available, %d unavailable%s",
			w.DesiredNumberScheduled, w.NumberAvailable, w.NumberUnavailable, misscheduled)
	default:
		o.Phase = PhaseProgressing
		o.Reason = fmt.Sprintf("%d of %d nodes updated%s",
			w.UpdatedNumberScheduled, w.DesiredNumberScheduled, misscheduled)
	}
	return o
}
