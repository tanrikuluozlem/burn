// Package patch builds a typed strategic-merge patch over container resource
// requests from a validated, approved plan.
//
// The document is constructed here, not authored by a model: the plan supplies
// two numbers already resolved against evidence.
//
// Contract limit: a plan proposes requests for a workload, not a container, and
// Burn does not collect container-level requests. A workload with two
// containers has no unambiguous reading and is refused. See
// ErrAmbiguousContainer.
package patch

import (
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

var (
	// ErrAmbiguousContainer means the plan cannot say which container it means.
	ErrAmbiguousContainer = fmt.Errorf("ambiguous container target")
	// ErrNotAuthorized means the approval does not cover these inputs.
	ErrNotAuthorized = fmt.Errorf("not authorized")
	// ErrNothingToChange means the plan proposes no resource change.
	ErrNothingToChange = fmt.Errorf("nothing to change")
	// ErrUnsupported means the inputs are a shape this package will not patch.
	ErrUnsupported = fmt.Errorf("unsupported")
)

// Request is everything needed to write a patch. Each field is already
// trusted: the plan was validated, the approval granted against it, and the
// pre-change state recorded with the run.
type Request struct {
	Plan     *plan.Plan
	Approval *policy.Approval
	Target   state.TargetRef
	PreState []state.ContainerState
	Now      time.Time
}

type Patch struct {
	// Document is the strategic-merge patch, as canonical JSON.
	Document []byte
	// Container is the one container the change applies to.
	Container string
	// Target is the object the patch was written against, carried whole.
	// Nothing is applied here; the dispatch gate re-reads the workload and
	// refuses when its desired state or its recorded requests have moved. The
	// resource version travels as evidence of that read and is not compared,
	// because it moves on any write to the object, status included.
	Target state.TargetRef
	// PreState is what the container held before, carried so a revert has the
	// values without re-reading a cluster that may have moved on.
	PreState state.ContainerState
	Changed  []string
}

// Generate is deterministic: the same Request produces byte-identical output,
// because the document is typed and marshalled rather than assembled as text.
func Generate(req Request) (*Patch, error) {
	if req.Plan == nil {
		return nil, fmt.Errorf("%w: no plan", ErrUnsupported)
	}
	// A patch for an unapproved plan, or a different object, is not written.
	if err := req.Approval.Covers(req.Plan, req.Target.UID, req.Now); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotAuthorized, err)
	}
	if req.Plan.Target.Kind != req.Target.Kind ||
		req.Plan.Target.Namespace != req.Target.Namespace ||
		req.Plan.Target.Name != req.Target.Name {
		return nil, fmt.Errorf("%w: the plan targets %s %s/%s but the patch was asked for %s",
			ErrNotAuthorized, req.Plan.Target.Kind, req.Plan.Target.Namespace,
			req.Plan.Target.Name, req.Target)
	}

	// The contract limit. One container is the only unambiguous case.
	switch len(req.PreState) {
	case 0:
		return nil, fmt.Errorf("%w: no container state was recorded for %s", ErrUnsupported, req.Target)
	case 1:
	default:
		return nil, fmt.Errorf("%w: %s has %d containers and the plan proposes requests for the workload, "+
			"not for a container; Burn does not collect container-level requests, so there is nothing that "+
			"says which container these figures are about",
			ErrAmbiguousContainer, req.Target, len(req.PreState))
	}
	pre := req.PreState[0]
	if pre.Name == "" {
		return nil, fmt.Errorf("%w: the recorded container has no name", ErrUnsupported)
	}

	requests, changed, err := requestedQuantities(req.Plan)
	if err != nil {
		return nil, err
	}

	// Only requests, only on the one container. Everything else is absent from
	// the document, so a strategic merge leaves it alone.
	doc := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name": pre.Name,
							"resources": map[string]any{
								"requests": requests,
							},
						},
					},
				},
			},
		},
	}

	// encoding/json sorts map keys, so this is stable across runs.
	encoded, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode patch: %w", err)
	}

	p := &Patch{
		Document:  encoded,
		Container: pre.Name,
		Target:    req.Target,
		PreState:  pre,
		Changed:   changed,
	}
	if err := p.verify(req.Plan); err != nil {
		return nil, err
	}
	return p, nil
}

// Requests renders a plan's resource block as Kubernetes quantities, exactly as
// Generate writes the proposed one. It is exported so the execution boundary
// uses this one conversion rather than a second implementation.
//
// A resource the block does not state is absent from the map, not zero: absent
// leaves it alone to a strategic merge, zero would request nothing. changed is
// ordered cpu, memory.
func Requests(r plan.Resources) (map[string]string, []string, error) {
	requests := map[string]string{}
	var changed []string

	if v := r.CPUMillicores; v != nil {
		q, err := milliQuantity(v.Amount, "cpu")
		if err != nil {
			return nil, nil, err
		}
		requests["cpu"] = q
		changed = append(changed, "cpu")
	}
	if v := r.MemoryBytes; v != nil {
		q, err := byteQuantity(v.Amount, "memory")
		if err != nil {
			return nil, nil, err
		}
		requests["memory"] = q
		changed = append(changed, "memory")
	}
	return requests, changed, nil
}

// requestedQuantities is Requests over the proposed block, which must state
// something: a patch that changes nothing is not a patch.
func requestedQuantities(p *plan.Plan) (map[string]any, []string, error) {
	rendered, changed, err := Requests(p.Proposed)
	if err != nil {
		return nil, nil, err
	}
	if len(changed) == 0 {
		return nil, nil, fmt.Errorf("%w: the plan proposes no request", ErrNothingToChange)
	}
	requests := make(map[string]any, len(rendered))
	for k, v := range rendered {
		requests[k] = v
	}
	return requests, changed, nil
}

// milliQuantity renders CPU as Kubernetes writes it. The plan carries a float
// because evidence does, so rounding happens here rather than in a formatter.
func milliQuantity(amount float64, name string) (string, error) {
	if err := usable(amount, name); err != nil {
		return "", err
	}
	milli := int64(amount + 0.5)
	if float64(milli) != amount && amount-float64(int64(amount)) != 0 {
		// A fractional millicore is not expressible; rounding would change the
		// request the plan priced.
		return "", fmt.Errorf("%w: %s request %v is not a whole number of millicores", ErrUnsupported, name, amount)
	}
	return resource.NewMilliQuantity(milli, resource.DecimalSI).String(), nil
}

func byteQuantity(amount float64, name string) (string, error) {
	if err := usable(amount, name); err != nil {
		return "", err
	}
	bytes := int64(amount)
	if float64(bytes) != amount {
		return "", fmt.Errorf("%w: %s request %v is not a whole number of bytes", ErrUnsupported, name, amount)
	}
	return resource.NewQuantity(bytes, resource.BinarySI).String(), nil
}

func usable(amount float64, name string) error {
	switch {
	case amount != amount: // NaN
		return fmt.Errorf("%w: %s request is not a number", ErrUnsupported, name)
	case amount < 0:
		return fmt.Errorf("%w: %s request %v is negative", ErrUnsupported, name, amount)
	case amount > 1<<62:
		return fmt.Errorf("%w: %s request %v is out of range", ErrUnsupported, name, amount)
	}
	return nil
}

// verify reads the document back and checks it says what the plan said: it
// catches a patch that is well-formed and wrong.
func (p *Patch) verify(pl *plan.Plan) error {
	var doc struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name      string `json:"name"`
						Resources struct {
							Requests map[string]string `json:"requests"`
							Limits   map[string]string `json:"limits"`
						} `json:"resources"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(p.Document, &doc); err != nil {
		return fmt.Errorf("the generated patch does not decode: %w", err)
	}

	cs := doc.Spec.Template.Spec.Containers
	if len(cs) != 1 || cs[0].Name != p.Container {
		return fmt.Errorf("the generated patch names %d containers, want only %q", len(cs), p.Container)
	}
	if cs[0].Resources.Limits != nil {
		return fmt.Errorf("the generated patch touches limits")
	}

	want := map[string]bool{}
	for _, r := range p.Changed {
		want[r] = true
	}
	if len(cs[0].Resources.Requests) != len(want) {
		return fmt.Errorf("the generated patch sets %d requests, want %d",
			len(cs[0].Resources.Requests), len(want))
	}
	for name := range cs[0].Resources.Requests {
		if !want[name] {
			return fmt.Errorf("the generated patch sets an unapproved resource %q", name)
		}
	}

	// Values are re-derived from the plan rather than trusted.
	if v := pl.Proposed.CPUMillicores; v != nil {
		q, err := milliQuantity(v.Amount, "cpu")
		if err != nil || cs[0].Resources.Requests["cpu"] != q {
			return fmt.Errorf("the generated cpu request is not the plan's: %q", cs[0].Resources.Requests["cpu"])
		}
	}
	if v := pl.Proposed.MemoryBytes; v != nil {
		q, err := byteQuantity(v.Amount, "memory")
		if err != nil || cs[0].Resources.Requests["memory"] != q {
			return fmt.Errorf("the generated memory request is not the plan's: %q", cs[0].Resources.Requests["memory"])
		}
	}
	return nil
}
