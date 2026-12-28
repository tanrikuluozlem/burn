package rollout

import (
	"context"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/state"
)

type fixture struct {
	w   *Workload
	err error
}

func (f fixture) ReadWorkload(context.Context, state.TargetRef) (*Workload, error) {
	return f.w, f.err
}

// n is a pointer to an int32, which is how the API expresses a desired count
// that may be explicitly zero.
func n(v int32) *int32 { return &v }

func ref() state.TargetRef {
	return state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021"}
}

func deployment() *Workload {
	return &Workload{Kind: "Deployment", Namespace: "prod", Name: "api", UID: "uid-1",
		Generation: 7, ObservedGeneration: 7,
		DesiredReplicas: n(3), StatusReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3,
		Conditions: []Condition{{Type: "Progressing", Status: "True", Reason: "NewReplicaSetAvailable"}}}
}

func observe(t *testing.T, w *Workload) *Observation {
	t.Helper()
	o, err := Observe(context.Background(), fixture{w: w}, ref())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	return o
}

func TestCompleteDeploymentIsTheOnlySuccess(t *testing.T) {
	o := observe(t, deployment())
	if o.Phase != PhaseComplete || !o.Succeeded() {
		t.Fatalf("observation = %+v", o)
	}
}

func TestNothingShortOfCompleteSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Workload)
		phase  Phase
	}{
		{"controller has not seen the spec", func(w *Workload) { w.ObservedGeneration = 6 }, PhaseNotObserved},
		{"half the replicas updated", func(w *Workload) { w.UpdatedReplicas = 1 }, PhaseProgressing},
		{"updated but not available", func(w *Workload) {
			w.AvailableReplicas, w.UnavailableReplicas = 1, 2
		}, PhaseProgressing},
		{"progress deadline exceeded", func(w *Workload) {
			w.Conditions = []Condition{{Type: "Progressing", Status: "False", Reason: "ProgressDeadlineExceeded"}}
		}, PhaseFailed},
		{"object replaced", func(w *Workload) { w.UID = "uid-2" }, PhaseReplaced},
	} {
		w := deployment()
		tc.mutate(w)
		o := observe(t, w)
		if o.Phase != tc.phase {
			t.Errorf("%s: phase = %q, want %q", tc.name, o.Phase, tc.phase)
		}
		if o.Succeeded() {
			t.Errorf("%s: reported success", tc.name)
		}
	}

	// A workload that is simply absent is unknown, not failed and not healthy.
	o, err := Observe(context.Background(), fixture{w: nil}, ref())
	if err != nil {
		t.Fatal(err)
	}
	if o.Phase != PhaseUnknown || o.Succeeded() {
		t.Errorf("absent workload = %+v", o)
	}
}

func TestKindsAreObservedByTheirOwnSemantics(t *testing.T) {
	// A StatefulSet is finished when the current revision caught up, which a
	// Deployment has no concept of.
	ss := &Workload{Kind: "StatefulSet", UID: "uid-1", Generation: 3, ObservedGeneration: 3,
		DesiredReplicas: n(3), StatusReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3,
		AvailableReplicas: 3, CurrentRevision: "rev-2", UpdateRevision: "rev-2"}
	if o := observe(t, ss); !o.Succeeded() {
		t.Errorf("a finished StatefulSet = %+v", o)
	}
	ss.CurrentRevision = "rev-1"
	if o := observe(t, ss); o.Phase != PhaseProgressing || o.Succeeded() {
		t.Errorf("a mid-update StatefulSet = %+v", o)
	}
	// Replica counts alone must not be read as success.
	noRev := &Workload{Kind: "StatefulSet", UID: "uid-1", Generation: 1, ObservedGeneration: 1,
		DesiredReplicas: n(3), StatusReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3,
		AvailableReplicas: 3}
	if o := observe(t, noRev); o.Phase != PhaseUnknown || o.Succeeded() {
		t.Errorf("a StatefulSet with no update revision = %+v", o)
	}

	// A DaemonSet counts nodes under different field names entirely.
	ds := &Workload{Kind: "DaemonSet", UID: "uid-1", Generation: 2, ObservedGeneration: 2,
		DesiredNumberScheduled: 4, UpdatedNumberScheduled: 4, NumberAvailable: 4}
	if o := observe(t, ds); !o.Succeeded() {
		t.Errorf("a finished DaemonSet = %+v", o)
	}
	ds.NumberAvailable, ds.NumberUnavailable = 3, 1
	if o := observe(t, ds); o.Phase != PhaseProgressing || o.Succeeded() {
		t.Errorf("a DaemonSet with an unavailable node = %+v", o)
	}
	// Replica fields a Deployment would use are meaningless here and must not
	// produce a success.
	empty := &Workload{Kind: "DaemonSet", UID: "uid-1", Generation: 1, ObservedGeneration: 1,
		DesiredReplicas: n(3), StatusReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3}
	if o := observe(t, empty); o.Phase != PhaseUnknown || o.Succeeded() {
		t.Errorf("a DaemonSet scheduled nowhere = %+v", o)
	}

	// An unsupported kind is unknown, never assumed to behave like a Deployment.
	other := &Workload{Kind: "Rollout", UID: "uid-1", Generation: 1, ObservedGeneration: 1,
		DesiredReplicas: n(1), StatusReplicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1,
		AvailableReplicas: 1}
	if o := observe(t, other); o.Phase != PhaseUnknown || o.Succeeded() {
		t.Errorf("an unsupported kind = %+v", o)
	}
}

func TestObservationIsBoundedByContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Observe(ctx, fixture{w: deployment()}, ref()); err == nil {
		t.Error("a cancelled context still produced an observation")
	}
}
