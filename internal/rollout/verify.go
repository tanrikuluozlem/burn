package rollout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// Result is what a verification established about one operation's change.
//
// It is deliberately not a boolean: a healthy workload is not an answer to
// "did this change land", and the difference between "not yet" and "cannot be
// answered" is the difference between waiting and stopping.
type Result string

const (
	// ResultVerified means the intended workload's spec carries exactly the
	// expected values, the controller has observed that spec, and the rollout
	// reached its healthy state for this kind.
	ResultVerified Result = "verified"
	// ResultSpecOnly means the spec carries the expected values and the
	// rollout has not finished or is not healthy.
	ResultSpecOnly Result = "spec_only"
	ResultPending  Result = "pending"
	// ResultContradicted means what is there is not what was authorized: a
	// different object, or different values in the named container.
	ResultContradicted Result = "contradicted"
	ResultInconclusive Result = "inconclusive"
	// ResultUnsupported means this workload's configuration cannot establish
	// the guarantee at all, however long anyone waits.
	ResultUnsupported Result = "unsupported"
)

// Expectation is what a verification is asked about: the run and the
// operation as well as the workload.
//
// Without the run and operation, a verification is a statement about a
// workload, and a workload is shared: an unrelated healthy rollout of the
// same Deployment would satisfy a question asked about this run's change.
type Expectation struct {
	RunID           string
	OperationDigest string
	// Target carries the UID the change was authorized against. Name and
	// namespace are not identity.
	Target    state.TargetRef
	Container string
	// Want is the change in the shape the execution boundary records it.
	// Only Changed and the To side are read.
	Want state.ResourceDelta
}

func (e Expectation) validate() error {
	switch {
	case e.RunID == "":
		return fmt.Errorf("a verification must name the run it is for")
	case e.OperationDigest == "":
		return fmt.Errorf("a verification must name the operation it is for")
	case e.Container == "":
		return fmt.Errorf("a verification must name the container")
	case len(e.Want.Changed) == 0:
		return fmt.Errorf("a verification must name the resources it expects")
	}
	if err := e.Target.Validate(); err != nil {
		return fmt.Errorf("a verification needs the object it is about: %w", err)
	}
	// Checked by the same rule the persistence boundary uses, so a
	// malformed, duplicated, empty or out-of-scope delta is refused here
	// exactly as it would be there.
	if err := e.Want.Validate(); err != nil {
		return fmt.Errorf("a verification cannot be asked about this change: %w", err)
	}
	return nil
}

// Fingerprint identifies what was asked, not merely who asked it.
//
// The run, the operation digest, the object, the container and the exact
// changed-resource membership, presence and quantities all go into it, so a
// consumer can recompute it from its own persisted authorization and refuse
// an answer produced against anything else. Correct identity labels over
// different expected values produce a different fingerprint.
//
// Quantities are canonicalised before hashing, so "0.5" and "500m" are one
// expectation.
func (e Expectation) Fingerprint() string {
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s\n", len(s), s) }
	write("burn.rollout.expectation.v1")
	write(e.RunID)
	write(e.OperationDigest)
	write(e.Target.Kind)
	write(e.Target.Namespace)
	write(e.Target.Name)
	write(e.Target.UID)
	write(e.Container)

	fmt.Fprintf(h, "%d:\n", len(e.Want.Changed))
	for _, name := range e.Want.Changed {
		write(name)
		v := wantValue(e.Want, name)
		if !v.Present {
			write("absent")
			continue
		}
		write("present")
		write(canonical(v.Quantity))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// canonical renders a quantity the one way apimachinery renders it, so two
// spellings of one request hash alike. An unparseable value is hashed as
// itself: validate has already refused it, and normalising a malformed value
// would be worse.
func canonical(q string) string {
	parsed, err := resource.ParseQuantity(q)
	if err != nil {
		return "unparseable:" + q
	}
	return parsed.String()
}

// Verification is one bound answer, carrying the identity it was asked about
// so a caller cannot hand it to a question it does not answer.
type Verification struct {
	Result Result
	Reason string

	RunID           string
	OperationDigest string
	Target          state.TargetRef
	Container       string

	// Expectation is the fingerprint of the question this answer was produced
	// for. Identity labels are what a caller says; this is what was actually
	// compared.
	Expectation string

	// Generation and ObservedGeneration are the object's own, as read,
	// carried so a consumer can see which spec was being converged on rather
	// than taking "observed" on trust.
	Generation         int64
	ObservedGeneration int64

	At time.Time

	// SpecMatches says the pod template's named container holds exactly the
	// expected requests and the controller has observed that spec; Healthy
	// says the rollout finished and its pods are available. Separate, because
	// a restored spec is not a restored workload.
	SpecMatches bool
	Healthy     bool

	// fromVerify is provenance, and it is unexported on purpose.
	//
	// Expectation answers which question was asked. It does not answer whether
	// anybody looked at a cluster: a fingerprint is computed from values anyone
	// holds. This field can only be set by Verify, after a Reader has been
	// consulted, so a caller's literal or a decoded value arrives unset.
	//
	// It does not establish the Reader's authenticity. Within one process it is a
	// real boundary; across processes it says nothing, because a Verification is
	// never persisted or transmitted.
	fromVerify bool

	// Observation is the rollout read this answer rests on, nil when the
	// question was refused before reading health.
	Observation *Observation
}

// Answers checks the labels, which is necessary and not sufficient; Verifies
// checks what was compared.
func (v *Verification) Answers(runID, operationDigest string) bool {
	return v != nil && v.RunID != "" && v.RunID == runID &&
		v.OperationDigest != "" && v.OperationDigest == operationDigest
}

// Verifies reports whether this answer was produced for exactly this
// question — the same object, container and expected values, not merely the
// same run and operation names. FromVerify is the other half, and a consumer
// about to persist a lifecycle fact needs both.
func (v *Verification) Verifies(want Expectation) bool {
	return v != nil && v.Expectation != "" && v.Expectation == want.Fingerprint()
}

func (v *Verification) FromVerify() bool { return v != nil && v.fromVerify }

// Coherent refuses an answer whose fields contradict each other. They are
// separate so they can say different things, which means they can also say
// impossible ones: a verified result that did not match the spec, a healthy
// workload whose spec is somebody else's. Verify never produces those.
func (v *Verification) Coherent() error {
	if v == nil {
		return fmt.Errorf("no verification")
	}
	switch {
	case v.Healthy && !v.SpecMatches:
		return fmt.Errorf("the verification reports a healthy rollout of a spec it also reports does "+
			"not carry the expected requests (result %q)", v.Result)
	case v.Result == ResultVerified && !(v.SpecMatches && v.Healthy):
		return fmt.Errorf("the verification reports %q with spec_matches=%t and healthy=%t",
			v.Result, v.SpecMatches, v.Healthy)
	case v.Result == ResultSpecOnly && (!v.SpecMatches || v.Healthy):
		return fmt.Errorf("the verification reports %q with spec_matches=%t and healthy=%t",
			v.Result, v.SpecMatches, v.Healthy)
	case (v.Result == ResultContradicted || v.Result == ResultUnsupported ||
		v.Result == ResultPending) && (v.SpecMatches || v.Healthy):
		return fmt.Errorf("the verification reports %q with spec_matches=%t and healthy=%t",
			v.Result, v.SpecMatches, v.Healthy)
	case v.At.IsZero():
		return fmt.Errorf("the verification records no time it was taken")
	case v.ObservedGeneration < 0 || v.Generation < 0:
		return fmt.Errorf("the verification records a negative generation")
	}
	return nil
}

// Succeeded is the only place a caller should ask whether this change landed
// and is healthy, and it is deliberately strict.
func (v *Verification) Succeeded() bool {
	return v != nil && v.Result == ResultVerified && v.SpecMatches && v.Healthy
}

// Verify reads the workload once and answers whether this operation's change
// is present and whether the rollout for this kind has finished.
//
// It will not infer a finished rollout from counters: matching replica counts
// say some spec rolled out, not which. The spec is compared first, against
// the authorized UID and the exact container changed.
func Verify(ctx context.Context, r Reader, want Expectation, now func() time.Time) (*Verification, error) {
	if now == nil {
		return nil, fmt.Errorf("a verification needs a clock")
	}
	if err := want.validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v := &Verification{RunID: want.RunID, OperationDigest: want.OperationDigest,
		Target: want.Target, Container: want.Container,
		Expectation: want.Fingerprint(), At: now().UTC(), fromVerify: true}

	w, err := r.ReadWorkload(ctx, want.Target)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", want.Target, err)
	}
	if w != nil {
		v.Generation, v.ObservedGeneration = w.Generation, w.ObservedGeneration
	}
	if w == nil {
		v.Result, v.Reason = ResultInconclusive, fmt.Sprintf("%s was not found", want.Target)
		return v, nil
	}

	// Identity first, and by UID: a workload deleted and recreated under the
	// same name is a different object.
	if !want.Target.SameObject(state.TargetRef{UID: w.UID}) {
		v.Result = ResultContradicted
		v.Reason = fmt.Sprintf("%s now carries uid %q, not %q: the workload was replaced, so this "+
			"operation's change cannot be traced to it", want.Target, w.UID, want.Target.UID)
		return v, nil
	}

	// A configuration that cannot propagate a template change is not a slow
	// rollout but a question with no answer. k8s.io/api v0.37.3 documents
	// OnDelete for both kinds as updating pods only when they are deleted.
	if why := unsupported(w); why != "" {
		v.Result, v.Reason = ResultUnsupported, why
		return v, nil
	}

	// Has the controller seen the spec that is there now?
	if w.ObservedGeneration < w.Generation {
		v.Result = ResultPending
		v.Reason = fmt.Sprintf("the controller has observed generation %d of %d, so what it is acting "+
			"on is not what the object says", w.ObservedGeneration, w.Generation)
		return v, nil
	}

	// The spec itself: the binding that counters cannot provide.
	if bad, why := specCarries(w, want); bad != "" {
		v.Result, v.Reason = bad, why
		return v, nil
	}
	v.SpecMatches = true

	// A workload that runs nothing cannot demonstrate that anything runs the
	// spec. Not a rollout in progress and not a failure.
	n, known := desired(w)
	switch {
	case !known && (w.Kind == "Deployment" || w.Kind == "StatefulSet"):
		v.Result = ResultInconclusive
		v.Reason = fmt.Sprintf("%s carries this operation's requests and the controller reported no "+
			"desired replica count, so there is nothing to measure convergence against", want.Target)
		return v, nil
	case known && n == 0:
		v.Result = ResultInconclusive
		v.Reason = fmt.Sprintf("%s carries this operation's requests and asks for no replicas, so no "+
			"pod runs that spec and the rollout cannot demonstrate it", want.Target)
		return v, nil
	}

	obs := observeKind(w)
	v.Observation = obs
	v.Healthy = obs.Succeeded()

	switch {
	case v.Healthy:
		v.Result = ResultVerified
		v.Reason = fmt.Sprintf("%s carries this operation's requests on container %q and %s",
			want.Target, want.Container, obs.Reason)
	case obs.Phase == PhaseFailed:
		v.Result = ResultContradicted
		v.Reason = fmt.Sprintf("the spec carries this operation's requests and the rollout failed: %s", obs.Reason)
	case obs.Phase == PhaseUnknown:
		v.Result = ResultInconclusive
		v.Reason = fmt.Sprintf("the spec carries this operation's requests and the rollout could not be "+
			"established: %s", obs.Reason)
	default:
		v.Result = ResultSpecOnly
		v.Reason = fmt.Sprintf("the spec carries this operation's requests; the rollout is not finished: %s",
			obs.Reason)
	}
	return v, nil
}

// unsupported names the configurations in which a template change does not
// propagate on its own, so no amount of waiting makes the question
// answerable.
//
// Verified against k8s.io/api v0.37.3, apps/v1:
//
//	OnDeleteStatefulSetStrategyType "disables ordered rolling restarts...
//	Pods are recreated from the StatefulSetSpec when they are manually deleted."
//	OnDeleteDaemonSetStrategyType   "Replace the old daemons only when it's killed"
//
// A paused Deployment is the same answer for a different reason: the
// controller is not acting on the spec.
func unsupported(w *Workload) string {
	switch w.Kind {
	case "StatefulSet", "DaemonSet":
		if w.UpdateStrategy == "OnDelete" {
			return fmt.Sprintf("the %s uses the OnDelete update strategy: its pods are replaced only "+
				"when somebody deletes them, so a template change does not roll out on its own and "+
				"this cannot be verified by observation", w.Kind)
		}
	case "Deployment":
		if w.Paused {
			return "the Deployment is paused, so the controller is not acting on its spec"
		}
	}
	if w.Kind == "StatefulSet" && w.UpdateStrategy == "Recreate" {
		return "the StatefulSet uses the alpha Recreate update strategy, whose convergence signal " +
			"Burn has not established; it is behind the StatefulSetRecreateStrategy feature gate"
	}
	return ""
}

// specCarries compares the pod template's named container against what was
// authorized. The two refusals are different answers: wrong values
// contradict the change, while a container that cannot be found, is named
// twice, or whose quantity does not parse leaves the question unanswered. An
// empty first return means the spec carries what was authorized.
func specCarries(w *Workload, want Expectation) (Result, string) {
	var found *Container
	var n int
	for i := range w.Containers {
		if w.Containers[i].Name == want.Container {
			found = &w.Containers[i]
			n++
		}
	}
	switch {
	case len(w.Containers) == 0:
		return ResultInconclusive,
			"the controller reported no pod template containers, so the spec cannot be compared"
	case n == 0:
		return ResultInconclusive, fmt.Sprintf("the pod template has no container named %q", want.Container)
	case n > 1:
		return ResultInconclusive,
			fmt.Sprintf("the pod template names the container %q %d times", want.Container, n)
	}

	for _, name := range want.Want.Changed {
		expected := wantValue(want.Want, name)
		have, present := found.Requests[name]

		if !expected.Present {
			if present {
				return ResultContradicted, fmt.Sprintf("container %q requests %s %q; this operation's "+
					"change leaves it unset", want.Container, name, have)
			}
			continue
		}
		if !present {
			return ResultContradicted, fmt.Sprintf("container %q sets no %s request; this operation's "+
				"change writes %s", want.Container, name, expected.Quantity)
		}
		same, err := sameQuantity(have, expected.Quantity)
		if err != nil {
			return ResultInconclusive, fmt.Sprintf("container %q's %s request is %q, which is not a "+
				"valid quantity: %v", want.Container, name, have, err)
		}
		if !same {
			return ResultContradicted, fmt.Sprintf("container %q requests %s %q; this operation's "+
				"change writes %s", want.Container, name, have, expected.Quantity)
		}
	}
	return "", ""
}

func wantValue(d state.ResourceDelta, name string) state.ResourceValue {
	if name == "cpu" {
		return d.CPUTo
	}
	return d.MemTo
}

// sameQuantity compares two requests semantically. "1" and "1000m" are the
// same request written differently, and admission may rewrite one into the
// other.
func sameQuantity(have, want string) (bool, error) {
	a, err := resource.ParseQuantity(have)
	if err != nil {
		return false, err
	}
	b, err := resource.ParseQuantity(want)
	if err != nil {
		return false, err
	}
	return a.Cmp(b) == 0, nil
}

// desired is how many pods this kind asks for, read from the spec rather than
// a status counter. The second return is false when the question cannot be
// answered.
func desired(w *Workload) (int32, bool) {
	switch w.Kind {
	case "Deployment", "StatefulSet":
		if w.DesiredReplicas == nil {
			return 0, false
		}
		return *w.DesiredReplicas, true
	case "DaemonSet":
		return w.DesiredNumberScheduled, true
	}
	return 0, false
}

func observeKind(w *Workload) *Observation {
	switch w.Kind {
	case "Deployment":
		return observeDeployment(w)
	case "StatefulSet":
		return observeStatefulSet(w)
	case "DaemonSet":
		return observeDaemonSet(w)
	}
	return &Observation{At: time.Now().UTC(), Phase: PhaseUnknown,
		Reason: fmt.Sprintf("Burn does not know how %s rollouts finish", w.Kind)}
}
