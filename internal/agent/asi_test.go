package agent

import (
	"reflect"
	"sort"
	"testing"
)

// Cases named for the OWASP Top 10 for Agentic Applications 2026 category they
// exercise. They pin what a model decision can reach, which the behavioural
// tests leave implicit.

// ASI02 Tool Misuse and Exploitation. A tool is reachable only if toolSpecs
// declares it: decodeArgs refuses a call whose name has no schema, and
// schemaFor reads toolSpecs. knownTool is an earlier filter whose accept-set
// is not enumerable here, so only the necessary condition is asserted.
func TestASI02ReachabilityRequiresDeclaration(t *testing.T) {
	for _, name := range []string{
		"apply_patch", "exec", "write_file", "merge_pull_request", "delete", "",
	} {
		if _, ok := schemaFor(name); ok {
			t.Errorf("%q has a schema but is not a declared tool", name)
		}
		if argFor(name) != nil {
			t.Errorf("%q has an argument validator but is not a declared tool", name)
		}
	}

	for _, s := range toolSpecs() {
		if _, ok := schemaFor(s.Name); !ok {
			t.Errorf("declared tool %q has no schema", s.Name)
		}
		if argFor(s.Name) == nil {
			t.Errorf("declared tool %q has no argument validator", s.Name)
		}
		if !knownTool(s.Name) {
			t.Errorf("declared tool %q is refused by knownTool", s.Name)
		}
	}
}

// ASI02. The declared surface is read-only: a tool added here becomes
// reachable.
func TestASI02ModelFacingSurfaceIsExactlyTheReadOnlyTools(t *testing.T) {
	want := []string{
		toolAnalyze, toolDecline, toolGetEvidence, toolListWorkloads,
		toolReconcile, toolSpot, toolSubmitPlan,
	}
	sort.Strings(want)

	var got []string
	for _, s := range toolSpecs() {
		got = append(got, s.Name)
	}
	sort.Strings(got)

	if !reflect.DeepEqual(got, want) {
		t.Errorf("the model-facing tool surface is %v, want %v. Every tool here "+
			"reads; one that mutates must not appear in this list.", got, want)
	}
}

// ASI02 and ASI10. The loop hands a model decision to Tools, so its exported
// surface is what that decision can reach.
func TestASI02ToolsExposeNoMutatingMethod(t *testing.T) {
	allowed := map[string]bool{
		"Analyze": true, "SpotReadiness": true, "Reconcile": true,
		"Discovered": true, "Reconciled": true,
	}
	tp := reflect.TypeOf(NewTools(Config{}, nil))
	for i := 0; i < tp.NumMethod(); i++ {
		if name := tp.Method(i).Name; !allowed[name] {
			t.Errorf("Tools exposes %q; a mutating method here would be reachable "+
				"from a model decision", name)
		}
	}
	if tp.NumMethod() != len(allowed) {
		t.Errorf("Tools exposes %d methods, want the %d allowlisted",
			tp.NumMethod(), len(allowed))
	}
}

// ASI10 Rogue Agents. The agent holds nothing across invocations, so a
// poisoned observation cannot outlive the process that recorded it.
func TestASI10AFreshToolsCarriesNothingForward(t *testing.T) {
	first := NewTools(Config{}, nil)
	first.record("evidence-1", workloadAt("uid-1", "100", 2000))
	if _, ok := first.Discovered("evidence-1", "Deployment", "prod", "api"); !ok {
		t.Fatal("the fixture did not record")
	}

	second := NewTools(Config{}, nil)
	if _, ok := second.Discovered("evidence-1", "Deployment", "prod", "api"); ok {
		t.Error("a new Tools answered with the previous one's evidence")
	}
	if len(second.discovered) != 0 || len(second.reconciled) != 0 {
		t.Errorf("a new Tools starts with %d discovered and %d reconciled entries",
			len(second.discovered), len(second.reconciled))
	}
}
