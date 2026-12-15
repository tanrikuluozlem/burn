package execute

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tanrikuluozlem/burn/internal/patch"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// maxDepth bounds the nesting a document may have. The manifest comes from
// the operator's own repository, so this is not a defence against an attacker;
// it stops a pathological file turning a recursive walk into a stack
// overflow.
const maxDepth = 100

// decode reads a JSON document the way Burn has to read one it will write
// back.
//
// UseNumber keeps every number as the text the file holds: a default decode
// into map[string]any turns them all into float64, silently rewriting any
// integer a float64 cannot hold exactly. Duplicate keys and trailing content
// are refused rather than resolved, because encoding/json keeps the last key
// without complaint and a file holding two documents has no single meaning.
func decode(data []byte, what string) (map[string]any, error) {
	if err := noDuplicateKeys(data); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrNotEligible, what, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %s is not a JSON object: %v", ErrNotEligible, what, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: %s holds more than one document", ErrNotEligible, what)
	}
	return doc, nil
}

func noDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return walk(dec, "", 0)
}

func walk(dec *json.Decoder, path string, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("the document nests deeper than %d levels", maxDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if seen[name] {
				return fmt.Errorf("the object at %s names %q twice", where(path), name)
			}
			seen[name] = true
			if err := walk(dec, path+"."+name, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := walk(dec, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

func where(path string) string {
	if path == "" {
		return "the top level"
	}
	return strings.TrimPrefix(path, ".")
}

// quantityOf reads one request from a manifest's request map. Absent,
// explicitly zero and positive are three different states: Kubernetes treats
// absent and zero as different instructions, and an int64 cannot carry the
// difference.
func quantityOf(requests map[string]any, name string) (state.ResourceValue, resource.Quantity, error) {
	raw, ok := requests[name]
	if !ok || raw == nil {
		return state.ResourceValue{}, resource.Quantity{}, nil
	}
	text, ok := raw.(string)
	if !ok {
		return state.ResourceValue{}, resource.Quantity{},
			fmt.Errorf("%w: the %s request is %T, not a quantity string", ErrNotEligible, name, raw)
	}
	q, err := resource.ParseQuantity(text)
	if err != nil {
		return state.ResourceValue{}, resource.Quantity{},
			fmt.Errorf("%w: the %s request %q is not a valid quantity: %v", ErrNotEligible, name, text, err)
	}
	return state.ResourceValue{Present: true, Quantity: text}, q, nil
}

// sameQuantity compares two recorded values semantically. "1" and "1000m"
// are the same request written differently.
func sameQuantity(a, b state.ResourceValue) (bool, error) {
	if a.Present != b.Present {
		return false, nil
	}
	if !a.Present {
		return true, nil
	}
	qa, err := resource.ParseQuantity(a.Quantity)
	if err != nil {
		return false, fmt.Errorf("%w: %q is not a valid quantity: %v", ErrNotEligible, a.Quantity, err)
	}
	qb, err := resource.ParseQuantity(b.Quantity)
	if err != nil {
		return false, fmt.Errorf("%w: %q is not a valid quantity: %v", ErrNotEligible, b.Quantity, err)
	}
	return qa.Cmp(qb) == 0, nil
}

// planDelta states what the operation changes, taken from the approved patch
// and bound to the plan policy actually evaluated.
//
// Policy, the approval and the saving estimate are about the plan, while the
// bytes written come from the patch, so the two must be bound. The comparison
// is semantic and the rendering is patch.Requests, the conversion
// patch.Generate writes with.
func planDelta(r *state.Run, op Operation) (state.ResourceDelta, error) {
	var d state.ResourceDelta

	requests, err := patchRequests(op.Patch)
	if err != nil {
		return d, err
	}
	proposed, changed, err := patch.Requests(r.Plan.Proposed)
	if err != nil {
		return d, fmt.Errorf("%w: the plan's proposal cannot be rendered as requests: %v", ErrNotEligible, err)
	}
	if len(changed) == 0 {
		return d, fmt.Errorf("%w: the plan proposes no request, so the patch authorizes nothing", ErrNotEligible)
	}

	// Membership first: exactly the resources the plan proposes, no more.
	for name := range requests {
		if _, ok := proposed[name]; !ok {
			return d, fmt.Errorf("%w: the patch sets the %s request, which the plan does not propose",
				ErrNotEligible, name)
		}
	}
	for _, name := range changed {
		if _, ok := requests[name]; !ok {
			return d, fmt.Errorf("%w: the plan proposes a %s request that the patch does not set",
				ErrNotEligible, name)
		}
	}

	// Then the values, in the plan's own order so the result is deterministic.
	for _, name := range changed {
		have, q, err := quantityOf(requests, name)
		if err != nil {
			return d, err
		}
		if !have.Present {
			return d, fmt.Errorf("%w: the patch sets the %s request to null, which states no value",
				ErrNotEligible, name)
		}
		if q.Sign() < 0 {
			return d, fmt.Errorf("%w: the patch asks for a %s request of %s", ErrNotEligible, name, have.Quantity)
		}
		want, err := resource.ParseQuantity(proposed[name])
		if err != nil {
			return d, fmt.Errorf("%w: the plan's %s proposal rendered as %q, which is not a valid quantity: %v",
				ErrNotEligible, name, proposed[name], err)
		}
		if q.Cmp(want) != 0 {
			return d, fmt.Errorf("%w: the patch would write a %s request of %s but the approved plan proposes %s",
				ErrNotEligible, name, have.Quantity, proposed[name])
		}
		d.Changed = append(d.Changed, name)
		switch name {
		case "cpu":
			d.CPUTo = have
		case "memory":
			d.MemTo = have
		}
	}
	return d, nil
}

// expectedFrom states the pre-change values the plan was built against.
//
// The plan's Current comes from live workload evidence; the manifest is the
// authorized source. They can legitimately differ — admission defaulting, a
// field the manifest omits — so Burn fails closed rather than treating the
// difference as an authorized change. It renders through patch.Requests, so a
// figure that cannot be expressed as a request is refused rather than
// truncated.
func expectedFrom(p *plan.Plan, resourceName string) (state.ResourceValue, error) {
	current, _, err := patch.Requests(p.Current)
	if err != nil {
		return state.ResourceValue{}, fmt.Errorf(
			"%w: the plan's current %s request cannot be read as a quantity: %v",
			ErrNotEligible, resourceName, err)
	}
	q, ok := current[resourceName]
	if !ok {
		return state.ResourceValue{}, fmt.Errorf(
			"%w: the plan records no current %s request, so the pre-change state cannot be established",
			ErrNotEligible, resourceName)
	}
	return state.ResourceValue{Present: true, Quantity: q}, nil
}

// Apply validates the whole change and returns the new manifest. It writes
// nothing.
//
// delta is filled in with the pre-change values the manifest actually holds,
// so the caller persists what was there rather than what it hoped was there.
func Apply(manifest []byte, op Operation, p *plan.Plan, delta *state.ResourceDelta) ([]byte, error) {
	if looksLikeYAML(manifest) {
		return nil, fmt.Errorf("%w: %s is YAML; Burn writes JSON manifests only, because rewriting YAML "+
			"without losing comments and ordering is a manifest engine this does not have",
			ErrNotEligible, op.Source.Path)
	}
	doc, err := decode(manifest, op.Source.Path)
	if err != nil {
		return nil, err
	}
	if err := describes(doc, op.Source.Path, op.Target); err != nil {
		return nil, err
	}
	container, err := theContainer(doc, op.Source.Path, op.Container)
	if err != nil {
		return nil, err
	}

	resources, _ := container["resources"].(map[string]any)
	current, _ := resources["requests"].(map[string]any)
	if current == nil {
		current = map[string]any{}
	}

	// Drift: the manifest must hold what the plan was built against,
	// compared semantically. A conditional blob write cannot see a change
	// made before the read, which is what this catches.
	for _, name := range delta.Changed {
		have, _, err := quantityOf(current, name)
		if err != nil {
			return nil, err
		}
		want, err := expectedFrom(p, name)
		if err != nil {
			return nil, err
		}
		same, err := sameQuantity(have, want)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, fmt.Errorf("%w: %s holds %s for %s but the plan was built against %s",
				ErrSourceDrift, op.Source.Path, have, name, want)
		}
		switch name {
		case "cpu":
			delta.CPUFrom = have
		case "memory":
			delta.MemFrom = have
		}
	}

	// Write only what is in scope, leaving every other request alone.
	merged := map[string]any{}
	for k, v := range current {
		merged[k] = v
	}
	if delta.Changes("cpu") {
		merged["cpu"] = delta.CPUTo.Quantity
	}
	if delta.Changes("memory") {
		merged["memory"] = delta.MemTo.Quantity
	}
	if resources == nil {
		resources = map[string]any{}
		container["resources"] = resources
	}
	resources["requests"] = merged

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	return append(out, '\n'), nil
}

func describes(doc map[string]any, path string, target state.TargetRef) error {
	kind, _ := doc["kind"].(string)
	meta, _ := doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	namespace, _ := meta["namespace"].(string)

	if kind != target.Kind || name != target.Name {
		return fmt.Errorf("%w: %s holds %s %q but the operation is for %s %q",
			ErrNotEligible, path, kind, name, target.Kind, target.Name)
	}
	if namespace != "" && namespace != target.Namespace {
		return fmt.Errorf("%w: %s holds namespace %q but the operation is for %q",
			ErrNotEligible, path, namespace, target.Namespace)
	}
	return nil
}

// theContainer returns the one container the operation names, refusing zero
// matches and more than one rather than taking the first.
func theContainer(doc map[string]any, path, container string) (map[string]any, error) {
	spec, _ := doc["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	tspec, _ := tmpl["spec"].(map[string]any)
	list, ok := tspec["containers"].([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("%w: the manifest has no pod template containers", ErrNotEligible)
	}

	var found map[string]any
	var n int
	for _, raw := range list {
		c, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: a container in %s is not an object", ErrNotEligible, path)
		}
		if c["name"] == container {
			found = c
			n++
		}
	}
	if n != 1 {
		return nil, fmt.Errorf("%w: %s names the container %q %d times",
			ErrNotEligible, path, container, n)
	}
	return found, nil
}

// checkPatchScope refuses a patch reaching past cpu and memory requests on
// the one approved container. It is applied at the execution boundary as well
// as in patch.Generate, so a patch built elsewhere cannot widen the change.
func checkPatchScope(document []byte, container string) error {
	doc, err := decode(document, "the patch")
	if err != nil {
		return err
	}
	spec, ok := doc["spec"].(map[string]any)
	if !ok || len(doc) != 1 {
		return fmt.Errorf("the patch sets %d top-level keys; only spec is in scope", len(doc))
	}
	tmpl, ok := spec["template"].(map[string]any)
	if !ok || len(spec) != 1 {
		return fmt.Errorf("the patch reaches past spec.template")
	}
	tspec, ok := tmpl["spec"].(map[string]any)
	if !ok || len(tmpl) != 1 {
		return fmt.Errorf("the patch reaches past spec.template.spec")
	}
	list, ok := tspec["containers"].([]any)
	if !ok || len(tspec) != 1 {
		return fmt.Errorf("the patch reaches past the container list")
	}
	if len(list) != 1 {
		return fmt.Errorf("the patch names %d containers; exactly one is in scope", len(list))
	}
	c, _ := list[0].(map[string]any)
	if c["name"] != container {
		return fmt.Errorf("the patch names container %v but the operation is for %q", c["name"], container)
	}
	if len(c) != 2 {
		return fmt.Errorf("the patch sets fields on the container beyond name and resources")
	}
	res, ok := c["resources"].(map[string]any)
	if !ok {
		return fmt.Errorf("the patch sets no resources")
	}
	if _, bad := res["limits"]; bad || len(res) != 1 {
		return fmt.Errorf("the patch reaches past resources.requests")
	}
	requests, ok := res["requests"].(map[string]any)
	if !ok || len(requests) == 0 {
		return fmt.Errorf("the patch sets no request")
	}
	for name := range requests {
		if name != "cpu" && name != "memory" {
			return fmt.Errorf("the patch sets the %q request; only cpu and memory are in scope", name)
		}
	}
	return nil
}

func patchRequests(document []byte) (map[string]any, error) {
	doc, err := decode(document, "the patch")
	if err != nil {
		return nil, err
	}
	spec, _ := doc["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	tspec, _ := tmpl["spec"].(map[string]any)
	list, _ := tspec["containers"].([]any)
	if len(list) != 1 {
		return nil, fmt.Errorf("%w: the patch does not name exactly one container", ErrNotEligible)
	}
	c, _ := list[0].(map[string]any)
	res, _ := c["resources"].(map[string]any)
	req, _ := res["requests"].(map[string]any)
	if len(req) == 0 {
		return nil, fmt.Errorf("%w: the patch sets no request", ErrNotEligible)
	}
	return req, nil
}

func looksLikeYAML(b []byte) bool {
	trimmed := strings.TrimSpace(string(b))
	return trimmed != "" && !strings.HasPrefix(trimmed, "{")
}

// ApplyRestore validates the whole restoration and returns the new manifest.
// It writes nothing.
//
// Only the resources the forward operation changed are touched, and the values
// come from its immutable record of what the source manifest held, never from
// the live workload or the plan. Absence is restored as absence: a key the
// manifest did not have is deleted rather than written as zero, which is a
// different instruction to Kubernetes.
//
// The manifest must still hold what the forward operation wrote, or somebody
// else has changed that resource since.
func ApplyRestore(manifest []byte, op RollbackOperation) ([]byte, error) {
	if looksLikeYAML(manifest) {
		return nil, fmt.Errorf("%w: %s is YAML; Burn writes JSON manifests only", ErrNotEligible, op.Source.Path)
	}
	doc, err := decode(manifest, op.Source.Path)
	if err != nil {
		return nil, err
	}
	if err := describes(doc, op.Source.Path, op.Target); err != nil {
		return nil, err
	}
	container, err := theContainer(doc, op.Source.Path, op.Container)
	if err != nil {
		return nil, err
	}

	resources, _ := container["resources"].(map[string]any)
	current, _ := resources["requests"].(map[string]any)
	if current == nil {
		current = map[string]any{}
	}

	if len(op.Restore.Changed) == 0 {
		return nil, fmt.Errorf("%w: the rollback restores no resource", ErrNotEligible)
	}
	for _, name := range op.Restore.Changed {
		if name != "cpu" && name != "memory" {
			return nil, fmt.Errorf("%w: the rollback names %q; only cpu and memory requests are in scope",
				ErrNotEligible, name)
		}
		have, _, err := quantityOf(current, name)
		if err != nil {
			return nil, err
		}
		want := restoreFrom(op.Restore, name)
		same, err := sameQuantity(have, want)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, fmt.Errorf("%w: %s holds %s for %s but the operation being undone wrote %s; "+
				"restoring would discard a change this rollback does not authorize",
				ErrSourceDrift, op.Source.Path, have, name, want)
		}
	}

	// Write only what is in scope, leaving every other request alone.
	merged := map[string]any{}
	for k, v := range current {
		merged[k] = v
	}
	for _, name := range op.Restore.Changed {
		to := restoreTo(op.Restore, name)
		if to.Present {
			merged[name] = to.Quantity
			continue
		}
		delete(merged, name)
	}

	if resources == nil {
		resources = map[string]any{}
		container["resources"] = resources
	}
	// A requests block that is now empty is removed rather than left as {}:
	// the manifest said nothing there before, and an empty object is not the
	// same text.
	if len(merged) == 0 {
		delete(resources, "requests")
		if len(resources) == 0 {
			delete(container, "resources")
		}
	} else {
		resources["requests"] = merged
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	return append(out, '\n'), nil
}

func restoreFrom(d state.ResourceDelta, name string) state.ResourceValue {
	if name == "cpu" {
		return d.CPUFrom
	}
	return d.MemFrom
}

func restoreTo(d state.ResourceDelta, name string) state.ResourceValue {
	if name == "cpu" {
		return d.CPUTo
	}
	return d.MemTo
}
