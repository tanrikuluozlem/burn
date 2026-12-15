// Package workload is the production implementation of rollout.Reader.
//
// It reads three kinds from the apps/v1 API and maps them onto the shape the
// accepted rollout contract expects. It reads; it never writes, it never
// watches, and it adds no deployment requirement: Burn stays agentless.
//
// The three kinds spell the same ideas with different field names and
// different meanings, and the one mistake this package exists to avoid is
// treating a status counter as a desired count. k8s.io/api v0.37.3 is
// explicit: DeploymentSpec.Replicas is "Number of desired pods", while
// DeploymentStatus.Replicas is the "Total number of non-terminating pods
// targeted by this deployment", which during a rollout counts the old ones
// too.
//
// Field meanings verified against k8s.io/api v0.37.3 apps/v1 — the module
// this build pins — read from the local module cache on 2026-12-14.
package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// Reader reads workloads through a Kubernetes client.
//
// The client is supplied by the command boundary and is the trust anchor: a
// verification is only as trustworthy as the Reader that produced it, and
// nothing in Burn authenticates a Reader.
type Reader struct {
	client kubernetes.Interface
}

// New builds a Reader from an already-configured client.
//
// It takes the interface rather than a kubeconfig path so the command
// boundary owns credential loading.
func New(client kubernetes.Interface) (*Reader, error) {
	if client == nil {
		return nil, fmt.Errorf("a workload reader needs a Kubernetes client")
	}
	return &Reader{client: client}, nil
}

// ReadWorkload reads one object and maps it.
//
// A workload that is not there is (nil, nil): the rollout contract reads that
// as "not found", which is an answer, where an error would be a failure to
// ask. Every other failure is an error, because a failure to read is not
// evidence about the workload.
func (r *Reader) ReadWorkload(ctx context.Context, ref state.TargetRef) (*rollout.Workload, error) {
	if err := ref.Validate(); err != nil {
		return nil, fmt.Errorf("read workload: %w", err)
	}
	get := metav1.GetOptions{}

	switch ref.Kind {
	case "Deployment":
		d, err := r.client.AppsV1().Deployments(ref.Namespace).Get(ctx, ref.Name, get)
		if err != nil {
			return nil, missing(err, ref)
		}
		return fromDeployment(d), nil

	case "StatefulSet":
		s, err := r.client.AppsV1().StatefulSets(ref.Namespace).Get(ctx, ref.Name, get)
		if err != nil {
			return nil, missing(err, ref)
		}
		return fromStatefulSet(s), nil

	case "DaemonSet":
		d, err := r.client.AppsV1().DaemonSets(ref.Namespace).Get(ctx, ref.Name, get)
		if err != nil {
			return nil, missing(err, ref)
		}
		return fromDaemonSet(d), nil
	}
	// An unsupported kind is reported as a workload the rollout package will
	// decline to interpret, rather than as a read failure: the object may
	// well exist and Burn simply does not know how its rollouts finish.
	return &rollout.Workload{Kind: ref.Kind, Namespace: ref.Namespace, Name: ref.Name, UID: ref.UID}, nil
}

func missing(err error, ref state.TargetRef) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("read %s: %w", ref, err)
}

func meta(m metav1.ObjectMeta, kind string) rollout.Workload {
	return rollout.Workload{
		Kind:            kind,
		Namespace:       m.Namespace,
		Name:            m.Name,
		UID:             string(m.UID),
		ResourceVersion: m.ResourceVersion,
		Generation:      m.Generation,
	}
}

// containers maps the pod template's containers, which is what a manifest
// change produces and what verification compares against. The running pods
// are deliberately not read: they lag the spec, and the question is whether
// the controller is converging on the right one.
//
// Presence is preserved. A request that is not set is absent from the map
// rather than present and zero, because Kubernetes treats those as different
// instructions and the accepted contract turns on the difference.
func containers(spec corev1.PodSpec) []rollout.Container {
	out := make([]rollout.Container, 0, len(spec.Containers))
	for _, c := range spec.Containers {
		mapped := rollout.Container{Name: c.Name}
		if len(c.Resources.Requests) > 0 {
			mapped.Requests = make(map[string]string, len(c.Resources.Requests))
			for name, q := range c.Resources.Requests {
				// Quantity.String is the canonical rendering; the accepted comparison is
				// semantic, so a rewritten spelling is not a difference.
				mapped.Requests[string(name)] = q.String()
			}
		}
		out = append(out, mapped)
	}
	return out
}

func conditions[T any](items []T, read func(T) rollout.Condition) []rollout.Condition {
	out := make([]rollout.Condition, 0, len(items))
	for _, c := range items {
		out = append(out, read(c))
	}
	return out
}

func fromDeployment(d *appsv1.Deployment) *rollout.Workload {
	w := meta(d.ObjectMeta, "Deployment")

	w.DesiredReplicas = d.Spec.Replicas // nil when the spec does not say
	w.MinReadySeconds = d.Spec.MinReadySeconds
	w.Paused = d.Spec.Paused
	w.UpdateStrategy = string(d.Spec.Strategy.Type)
	w.Containers = containers(d.Spec.Template.Spec)

	w.ObservedGeneration = d.Status.ObservedGeneration
	w.StatusReplicas = d.Status.Replicas
	w.UpdatedReplicas = d.Status.UpdatedReplicas
	w.ReadyReplicas = d.Status.ReadyReplicas
	w.AvailableReplicas = d.Status.AvailableReplicas
	w.UnavailableReplicas = d.Status.UnavailableReplicas

	w.Conditions = conditions(d.Status.Conditions, func(c appsv1.DeploymentCondition) rollout.Condition {
		return rollout.Condition{Type: string(c.Type), Status: string(c.Status),
			Reason: c.Reason, Message: c.Message}
	})
	return &w
}

func fromStatefulSet(s *appsv1.StatefulSet) *rollout.Workload {
	w := meta(s.ObjectMeta, "StatefulSet")

	w.DesiredReplicas = s.Spec.Replicas
	w.MinReadySeconds = s.Spec.MinReadySeconds
	w.UpdateStrategy = string(s.Spec.UpdateStrategy.Type)
	// Partition is only meaningful under a rolling update, and it is the
	// thing that makes a finished rollout a deliberate canary.
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil {
		w.Partition = ru.Partition
	}
	w.Containers = containers(s.Spec.Template.Spec)

	w.ObservedGeneration = s.Status.ObservedGeneration
	w.StatusReplicas = s.Status.Replicas
	w.UpdatedReplicas = s.Status.UpdatedReplicas
	w.ReadyReplicas = s.Status.ReadyReplicas
	// AvailableReplicas is "ready for at least minReadySeconds" and is not
	// ReadyReplicas. The accepted convergence rule depends on the difference.
	w.AvailableReplicas = s.Status.AvailableReplicas
	w.CurrentRevision = s.Status.CurrentRevision
	w.UpdateRevision = s.Status.UpdateRevision

	w.Conditions = conditions(s.Status.Conditions, func(c appsv1.StatefulSetCondition) rollout.Condition {
		return rollout.Condition{Type: string(c.Type), Status: string(c.Status),
			Reason: c.Reason, Message: c.Message}
	})
	return &w
}

func fromDaemonSet(d *appsv1.DaemonSet) *rollout.Workload {
	w := meta(d.ObjectMeta, "DaemonSet")

	w.MinReadySeconds = d.Spec.MinReadySeconds
	w.UpdateStrategy = string(d.Spec.UpdateStrategy.Type)
	w.Containers = containers(d.Spec.Template.Spec)

	// A DaemonSet has no spec.replicas: how many pods it wants is a function
	// of the nodes it selects, and the controller reports that as
	// desiredNumberScheduled. DesiredReplicas stays nil on purpose.
	w.ObservedGeneration = d.Status.ObservedGeneration
	w.DesiredNumberScheduled = d.Status.DesiredNumberScheduled
	w.CurrentNumberScheduled = d.Status.CurrentNumberScheduled
	w.UpdatedNumberScheduled = d.Status.UpdatedNumberScheduled
	w.NumberAvailable = d.Status.NumberAvailable
	w.NumberUnavailable = d.Status.NumberUnavailable
	w.NumberMisscheduled = d.Status.NumberMisscheduled

	w.Conditions = conditions(d.Status.Conditions, func(c appsv1.DaemonSetCondition) rollout.Condition {
		return rollout.Condition{Type: string(c.Type), Status: string(c.Status),
			Reason: c.Reason, Message: c.Message}
	})
	return &w
}

// Compile-time check that this satisfies the rollout.Reader contract.
var _ rollout.Reader = (*Reader)(nil)
