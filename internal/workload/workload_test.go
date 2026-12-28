package workload

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// These tests drive the fake clientset from the pinned client-go, so they
// exercise the real apps/v1 types and the real field names.

func ref(kind string) state.TargetRef {
	return state.TargetRef{Kind: kind, Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021"}
}

func n(v int32) *int32 { return &v }

func objectMeta() metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: "prod", Name: "api", UID: types.UID("uid-1"),
		ResourceVersion: "80021", Generation: 7}
}

// template carries one container with requests and one without, so presence
// semantics are exercised rather than assumed.
func template() corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "api", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		}},
		{Name: "sidecar"},
	}}}
}

func read(t *testing.T, objs []any, r state.TargetRef) *rollout.Workload {
	t.Helper()
	client := fake.NewSimpleClientset(objects(objs)...)
	reader, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	w, err := reader.ReadWorkload(context.Background(), r)
	if err != nil {
		t.Fatalf("ReadWorkload: %v", err)
	}
	return w
}

// objects turns the fixture's values into the runtime objects the fake
// clientset seeds from.
func objects(in []any) []runtime.Object {
	out := make([]runtime.Object, 0, len(in))
	for _, o := range in {
		out = append(out, o.(runtime.Object))
	}
	return out
}

func TestDeploymentFieldsAreMapped(t *testing.T) {
	d := &appsv1.Deployment{
		ObjectMeta: objectMeta(),
		Spec: appsv1.DeploymentSpec{
			Replicas: n(3), MinReadySeconds: 30, Paused: true,
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType},
			Template: template(),
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 6,
			Replicas:           5, // old and new together, not the desired count
			UpdatedReplicas:    3, ReadyReplicas: 2, AvailableReplicas: 2, UnavailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
				Reason: "ProgressDeadlineExceeded", Message: "too slow"}},
		},
	}
	w := read(t, []any{d}, ref("Deployment"))

	switch {
	case w.Kind != "Deployment" || w.Namespace != "prod" || w.Name != "api":
		t.Errorf("identity = %+v", w)
	case w.UID != "uid-1" || w.ResourceVersion != "80021":
		t.Errorf("uid/version = %q %q", w.UID, w.ResourceVersion)
	case w.Generation != 7 || w.ObservedGeneration != 6:
		t.Errorf("generations = %d %d", w.Generation, w.ObservedGeneration)
	case w.DesiredReplicas == nil || *w.DesiredReplicas != 3:
		t.Errorf("desired = %v; it must come from the SPEC", w.DesiredReplicas)
	case w.StatusReplicas != 5:
		t.Errorf("status replicas = %d; it must come from the STATUS", w.StatusReplicas)
	case w.UpdatedReplicas != 3 || w.ReadyReplicas != 2 || w.AvailableReplicas != 2 ||
		w.UnavailableReplicas != 1:
		t.Errorf("counters = %+v", w)
	case w.MinReadySeconds != 30 || !w.Paused:
		t.Errorf("minReadySeconds=%d paused=%v", w.MinReadySeconds, w.Paused)
	case w.UpdateStrategy != "RollingUpdate":
		t.Errorf("strategy = %q", w.UpdateStrategy)
	case len(w.Conditions) != 1 || w.Conditions[0].Reason != "ProgressDeadlineExceeded":
		t.Errorf("conditions = %+v", w.Conditions)
	}

	// A desired count the spec does not state stays nil rather than becoming
	// zero: the accepted contract reads nil as "cannot be measured against".
	d.Spec.Replicas = nil
	if w := read(t, []any{d}, ref("Deployment")); w.DesiredReplicas != nil {
		t.Errorf("an unstated replica count became %v", *w.DesiredReplicas)
	}
}

func TestContainerRequestPresenceIsPreserved(t *testing.T) {
	d := &appsv1.Deployment{ObjectMeta: objectMeta(),
		Spec: appsv1.DeploymentSpec{Replicas: n(1), Template: template()}}
	w := read(t, []any{d}, ref("Deployment"))

	if len(w.Containers) != 2 {
		t.Fatalf("containers = %+v", w.Containers)
	}
	api, side := w.Containers[0], w.Containers[1]
	switch {
	case api.Name != "api" || side.Name != "sidecar":
		t.Fatalf("names = %q %q", api.Name, side.Name)
	case api.Requests["cpu"] != "500m" || api.Requests["memory"] != "1Gi":
		t.Errorf("requests = %v", api.Requests)
	case len(api.Requests) != 2:
		t.Errorf("limits leaked into requests: %v", api.Requests)
	case side.Requests != nil:
		t.Errorf("a container with no requests got %v", side.Requests)
	}
}

func TestStatefulSetFieldsAreMapped(t *testing.T) {
	s := &appsv1.StatefulSet{
		ObjectMeta: objectMeta(),
		Spec: appsv1.StatefulSetSpec{
			Replicas: n(5), MinReadySeconds: 10, Template: template(),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: n(2)},
			},
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 7, Replicas: 5, UpdatedReplicas: 3,
			ReadyReplicas: 5, AvailableReplicas: 4, // ready is not available
			CurrentRevision: "rev-1", UpdateRevision: "rev-2",
		},
	}
	w := read(t, []any{s}, ref("StatefulSet"))

	switch {
	case w.DesiredReplicas == nil || *w.DesiredReplicas != 5:
		t.Errorf("desired = %v", w.DesiredReplicas)
	case w.Partition == nil || *w.Partition != 2:
		t.Errorf("partition = %v", w.Partition)
	case w.UpdateStrategy != "RollingUpdate":
		t.Errorf("strategy = %q", w.UpdateStrategy)
	case w.CurrentRevision != "rev-1" || w.UpdateRevision != "rev-2":
		t.Errorf("revisions = %q %q", w.CurrentRevision, w.UpdateRevision)
	case w.ReadyReplicas != 5 || w.AvailableReplicas != 4:
		t.Errorf("ready=%d available=%d; the two are different fields",
			w.ReadyReplicas, w.AvailableReplicas)
	case w.StatusReplicas != 5:
		t.Errorf("status replicas = %d", w.StatusReplicas)
	}

	// OnDelete carries no RollingUpdate block, so Partition stays nil.
	s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type: appsv1.OnDeleteStatefulSetStrategyType}
	w = read(t, []any{s}, ref("StatefulSet"))
	if w.UpdateStrategy != "OnDelete" || w.Partition != nil {
		t.Errorf("OnDelete = %q partition=%v", w.UpdateStrategy, w.Partition)
	}
}

func TestDaemonSetFieldsAreMapped(t *testing.T) {
	d := &appsv1.DaemonSet{
		ObjectMeta: objectMeta(),
		Spec: appsv1.DaemonSetSpec{
			MinReadySeconds: 5, Template: template(),
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.RollingUpdateDaemonSetStrategyType},
		},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     7,
			DesiredNumberScheduled: 4, CurrentNumberScheduled: 4, UpdatedNumberScheduled: 2,
			NumberAvailable: 3, NumberUnavailable: 1, NumberMisscheduled: 2,
		},
	}
	w := read(t, []any{d}, ref("DaemonSet"))

	switch {
	// A DaemonSet has no spec.replicas: how many pods it wants is a function
	// of the nodes it selects.
	case w.DesiredReplicas != nil:
		t.Errorf("a DaemonSet reported a desired replica count: %v", *w.DesiredReplicas)
	case w.DesiredNumberScheduled != 4 || w.CurrentNumberScheduled != 4:
		t.Errorf("scheduled = %d %d", w.DesiredNumberScheduled, w.CurrentNumberScheduled)
	case w.UpdatedNumberScheduled != 2 || w.NumberAvailable != 3 || w.NumberUnavailable != 1:
		t.Errorf("counters = %+v", w)
	case w.NumberMisscheduled != 2:
		t.Errorf("misscheduled = %d", w.NumberMisscheduled)
	case w.UpdateStrategy != "RollingUpdate":
		t.Errorf("strategy = %q", w.UpdateStrategy)
	}
}

func TestAMissingWorkloadIsNotAnError(t *testing.T) {
	client := fake.NewSimpleClientset()
	reader, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Deployment", "StatefulSet", "DaemonSet"} {
		w, err := reader.ReadWorkload(context.Background(), ref(kind))
		if err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		if w != nil {
			t.Errorf("%s: a missing workload returned %+v", kind, w)
		}
	}
}

func TestAnUnsupportedKindIsNotARead(t *testing.T) {
	w := read(t, nil, ref("Rollout"))
	if w == nil || w.Kind != "Rollout" {
		t.Fatalf("workload = %+v", w)
	}
	if len(w.Containers) != 0 || w.DesiredReplicas != nil {
		t.Errorf("an unsupported kind reported spec detail: %+v", w)
	}
}

func TestAnIncompleteReferenceIsRefused(t *testing.T) {
	reader, err := New(fake.NewSimpleClientset())
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.ReadWorkload(context.Background(),
		state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api"})
	if err == nil || !strings.Contains(err.Error(), "uid") {
		t.Fatalf("ReadWorkload = %v", err)
	}
	if _, err := New(nil); err == nil {
		t.Error("a reader was built with no client")
	}
}
