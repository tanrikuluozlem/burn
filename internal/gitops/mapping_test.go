package gitops

import (
	"errors"
	"strings"
	"testing"
)

func key() WorkloadKey { return WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"} }

func source() Source {
	return Source{RepoURL: "https://git.synthetic.invalid/org/infra", Branch: "main", Path: "apps/prod/api"}
}

func config() Config { return Config{Rules: []Rule{{Workload: key(), Source: source()}}} }

func TestResolveFindsTheOneRule(t *testing.T) {
	r, err := config().Resolve(key(), "uid-1", nil, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Source != source() || r.TargetUID != "uid-1" {
		t.Errorf("resolution = %+v", r)
	}
}

func TestUnmappedWorkloadIsRefused(t *testing.T) {
	_, err := config().Resolve(WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "other"}, "uid-1", nil, nil)
	if !errors.Is(err, ErrNoMapping) {
		t.Errorf("Resolve of an unmapped workload = %v, want ErrNoMapping", err)
	}
	if _, err := (Config{}).Resolve(key(), "uid-1", nil, nil); !errors.Is(err, ErrNoMapping) {
		t.Errorf("an empty config = %v, want ErrNoMapping", err)
	}
}

func TestResolutionDistinguishesWorkloadIdentity(t *testing.T) {
	for _, k := range []WorkloadKey{
		{Namespace: "prod", Kind: "StatefulSet", Name: "api"},
		{Namespace: "staging", Kind: "Deployment", Name: "api"},
		{Namespace: "prod", Kind: "Deployment", Name: "api-2"},
	} {
		if _, err := config().Resolve(k, "uid-1", nil, nil); !errors.Is(err, ErrNoMapping) {
			t.Errorf("%s resolved against another workload's rule", k)
		}
	}
}

func TestAmbiguousAndInvalidRulesAreRefused(t *testing.T) {
	dup := Config{Rules: []Rule{{Workload: key(), Source: source()}, {Workload: key(), Source: source()}}}
	if err := dup.Validate(); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("duplicate rules = %v, want ErrAmbiguous", err)
	}

	for _, tc := range []struct {
		name string
		src  Source
	}{
		{"no repo", Source{Branch: "main", Path: "a"}},
		{"no branch", Source{RepoURL: "r", Path: "a"}},
		{"no path", Source{RepoURL: "r", Branch: "main"}},
		{"escaping path", Source{RepoURL: "r", Branch: "main", Path: "../../etc"}},
		{"absolute path", Source{RepoURL: "r", Branch: "main", Path: "/etc/passwd"}},
	} {
		c := Config{Rules: []Rule{{Workload: key(), Source: tc.src}}}
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v, want ErrInvalid", tc.name, err)
		}
	}

	bad := Config{Rules: []Rule{{Workload: WorkloadKey{Namespace: "prod"}, Source: source()}}}
	if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
		t.Errorf("an incomplete workload key = %v, want ErrInvalid", err)
	}
}

func TestAnnotationsCannotRedirectTheSource(t *testing.T) {
	hostileLabels := map[string]string{
		"kustomize.toolkit.fluxcd.io/name": "attacker-app",
		"burn.io/repo":                     "https://git.attacker.invalid/evil",
	}
	hostileAnnotations := map[string]string{
		"argocd.argoproj.io/tracking-id": "elsewhere:apps/Deployment:other/other",
		"burn.io/repo":                   "https://git.attacker.invalid/evil",
	}
	r, err := config().Resolve(key(), "uid-1", hostileLabels, hostileAnnotations)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Source != source() {
		t.Fatalf("metadata changed the source to %+v", r.Source)
	}
	if strings.Contains(r.Source.RepoURL, "attacker") {
		t.Fatal("the resolved repository came from cluster metadata")
	}
	// It is still reported, because a disagreement is worth surfacing.
	if r.Ownership.Application != "attacker-app" {
		t.Errorf("ownership = %+v; the observation should survive", r.Ownership)
	}
}

func TestOwnershipIsAThirdIdentity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		labels     map[string]string
		ann        map[string]string
		controller string
		app        string
		conflicted bool
	}{
		// Argo CD's default method is the annotation.
		{"argo tracking-id", nil,
			map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:prod/api"},
			"argocd", "shop", false},
		// The label method, which is a bare name and says nothing about who set it.
		{"argo instance label", map[string]string{"app.kubernetes.io/instance": "shop"}, nil,
			"", "shop", false},
		{"flux kustomize", map[string]string{"kustomize.toolkit.fluxcd.io/name": "shop"}, nil,
			"flux", "shop", false},
		{"flux helm", map[string]string{"helm.toolkit.fluxcd.io/name": "shop"}, nil,
			"flux-helm", "shop", false},
		// Helm's own check wants the managed-by label with the annotations.
		{"helm", map[string]string{"app.kubernetes.io/managed-by": "Helm"},
			map[string]string{"meta.helm.sh/release-name": "shop", "meta.helm.sh/release-namespace": "prod"},
			"helm", "shop", false},
		{"helm without managed-by", nil,
			map[string]string{"meta.helm.sh/release-name": "shop", "meta.helm.sh/release-namespace": "prod"},
			"", "", false},
		{"nothing", nil, nil, "", "", false},
		{"unrecognised", map[string]string{"mycompany.io/owner": "shop"}, nil, "", "", false},
		// A marker in the wrong map is not evidence.
		{"flux marker as annotation", nil,
			map[string]string{"kustomize.toolkit.fluxcd.io/name": "shop"}, "", "", false},
		{"helm marker as label",
			map[string]string{"meta.helm.sh/release-name": "shop"}, nil, "", "", false},
		// Two controllers claiming one workload is a disagreement.
		{"two controllers",
			map[string]string{"kustomize.toolkit.fluxcd.io/name": "a", "helm.toolkit.fluxcd.io/name": "b"},
			nil, "", "", true},
	} {
		got := ReadOwnership(tc.labels, tc.ann, key())
		if got.Controller != tc.controller || got.Application != tc.app || got.Conflicted != tc.conflicted {
			t.Errorf("%s: ownership = %+v", tc.name, got)
		}
	}
}

// A tracking-id that does not name the object in hand was copied from another
// resource, and believing it is how an attacker would borrow an identity.
func TestTrackingIDMustNameTheWorkloadItIsOn(t *testing.T) {
	for _, tc := range []struct {
		name, value string
	}{
		{"another namespace", "shop:apps/Deployment:staging/api"},
		{"another name", "shop:apps/Deployment:prod/other"},
		{"another kind", "shop:apps/StatefulSet:prod/api"},
		{"no app", ":apps/Deployment:prod/api"},
		{"too few fields", "shop:apps/Deployment"},
		{"too many fields", "shop:apps/Deployment:prod/api:extra"},
		{"no kind separator", "shop:Deployment:prod/api"},
		{"no name separator", "shop:apps/Deployment:prod"},
		{"empty", ""},
	} {
		got := ReadOwnership(nil, map[string]string{"argocd.argoproj.io/tracking-id": tc.value}, key())
		if got.Controller != "" || got.Application != "" {
			t.Errorf("%s: %q was believed, giving %+v", tc.name, tc.value, got)
		}
	}
}

// A conflict must not read as silence: both refuse, but they refuse differently.
func TestConflictedOwnershipIsRefusedAgainstAnExpectation(t *testing.T) {
	r, err := config().Resolve(key(), "uid-1",
		map[string]string{"kustomize.toolkit.fluxcd.io/name": "a", "helm.toolkit.fluxcd.io/name": "b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = r.CheckOwnership(Ownership{Application: "expected-app"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("a conflicted claim = %v, want ErrConflict", err)
	}
	if !strings.Contains(err.Error(), "more than one controller") {
		t.Errorf("the error does not say what went wrong: %v", err)
	}
	if r.Source != source() {
		t.Error("a conflict changed the resolved source")
	}
}

func TestOwnershipConflictIsSurfacedNotObeyed(t *testing.T) {
	r, err := config().Resolve(key(), "uid-1", nil,
		map[string]string{"argocd.argoproj.io/tracking-id": "actually-this:apps/Deployment:prod/api"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CheckOwnership(Ownership{Application: "expected-app"}); !errors.Is(err, ErrConflict) {
		t.Errorf("a mismatch = %v, want ErrConflict", err)
	}
	if err := r.CheckOwnership(Ownership{Application: "actually-this"}); err != nil {
		t.Errorf("a match = %v", err)
	}
	if err := r.CheckOwnership(Ownership{}); err != nil {
		t.Errorf("no expectation = %v, want no error", err)
	}

	// Silence from the cluster where the operator expected a manager is also
	// a disagreement.
	quiet, _ := config().Resolve(key(), "uid-1", nil, nil)
	if err := quiet.CheckOwnership(Ownership{Application: "expected-app"}); !errors.Is(err, ErrConflict) {
		t.Errorf("silence against an expectation = %v, want ErrConflict", err)
	}

	// The source is untouched either way.
	if r.Source != source() {
		t.Error("a conflict changed the resolved source")
	}
}

func TestResolveNeedsTheObjectIdentity(t *testing.T) {
	if _, err := config().Resolve(key(), "", nil, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("Resolve without a uid = %v, want ErrInvalid", err)
	}
}

// The allowlists carry no key that would hold a credential.
func TestOwnershipAllowlistIsNarrow(t *testing.T) {
	for _, l := range []struct {
		what string
		get  func() []string
	}{{"annotations", OwnershipAnnotations}, {"labels", OwnershipLabels}} {
		keys := l.get()
		if len(keys) == 0 {
			t.Fatalf("the %s allowlist is empty", l.what)
		}
		for _, k := range keys {
			if !strings.Contains(k, "/") {
				t.Errorf("%q is not a namespaced key", k)
			}
			for _, smell := range []string{"token", "secret", "key", "password", "config"} {
				if strings.Contains(strings.ToLower(k), smell) {
					t.Errorf("%q looks like it could carry a credential", k)
				}
			}
		}
		// Mutating the returned slice must not change the allowlist.
		keys[0] = "mutated"
		if l.get()[0] == "mutated" {
			t.Errorf("the %s allowlist is aliased to its callers", l.what)
		}
	}
}

// Every key Burn looks for is one an upstream project documents, in the map
// that project writes it to.
func TestAllowlistsMatchUpstreamPlacement(t *testing.T) {
	annotations := map[string]bool{
		"argocd.argoproj.io/tracking-id": true, // Argo CD, annotation method
		"meta.helm.sh/release-name":      true, // Helm 3, pkg/action/validate.go
		"meta.helm.sh/release-namespace": true,
	}
	labels := map[string]bool{
		"app.kubernetes.io/instance":            true, // Argo CD, label method
		"app.kubernetes.io/managed-by":          true, // Helm 3
		"helm.toolkit.fluxcd.io/name":           true, // Flux, SetOwnerLabels
		"helm.toolkit.fluxcd.io/namespace":      true,
		"kustomize.toolkit.fluxcd.io/name":      true,
		"kustomize.toolkit.fluxcd.io/namespace": true,
	}
	for _, k := range OwnershipAnnotations() {
		if !annotations[k] {
			t.Errorf("%q is read as an annotation; upstream does not write it as one", k)
		}
		delete(annotations, k)
	}
	for _, k := range OwnershipLabels() {
		if !labels[k] {
			t.Errorf("%q is read as a label; upstream does not write it as one", k)
		}
		delete(labels, k)
	}
	for k := range annotations {
		t.Errorf("%q is documented upstream and is not collected", k)
	}
	for k := range labels {
		t.Errorf("%q is documented upstream and is not collected", k)
	}
}

func TestSupportedCasesAreStatedExplicitly(t *testing.T) {
	supported, unsupported := Supported()
	if len(supported) == 0 || len(unsupported) == 0 {
		t.Fatal("coverage must name both what works and what does not")
	}
	joined := strings.ToLower(strings.Join(unsupported, " "))
	for _, want := range []string{"helm", "applicationset"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the unsupported list does not mention %q", want)
		}
	}
}

// The operator's statement is the expectation; the cluster's markers are read
// only to notice disagreement. A marker that changed after the mapping was
// written must refuse rather than quietly redirect or be believed.
func TestResolveRefusesWhenTheClusterContradictsTheStatedOwner(t *testing.T) {
	key := WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"}
	cfg := Config{Rules: []Rule{{
		Workload: key,
		Source: Source{RepoURL: "https://git.synthetic.invalid/org/infra",
			Branch: "main", Path: "apps/api.json"},
		Expect: ExpectedOwnership{Application: "shop"},
	}}}

	agreeing := map[string]string{"app.kubernetes.io/instance": "shop"}
	if _, err := cfg.Resolve(key, "uid-1", agreeing, nil); err != nil {
		t.Fatalf("the stated owner was refused: %v", err)
	}

	for name, labels := range map[string]map[string]string{
		"a different application": {"app.kubernetes.io/instance": "someone-elses-app"},
		"nothing at all":          {},
	} {
		_, err := cfg.Resolve(key, "uid-1", labels, nil)
		if !errors.Is(err, ErrConflict) {
			t.Errorf("%s: err = %v, want %v", name, err, ErrConflict)
		}
	}
}

// A controller the operator did not state is a disagreement too: Helm taking
// over a workload Argo CD used to manage is not a detail.
func TestResolveRefusesWhenTheControllerIsNotTheStatedOne(t *testing.T) {
	key := WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"}
	cfg := Config{Rules: []Rule{{
		Workload: key,
		Source: Source{RepoURL: "https://git.synthetic.invalid/org/infra",
			Branch: "main", Path: "apps/api.json"},
		Expect: ExpectedOwnership{Controller: "argocd", Application: "shop"},
	}}}

	argo := map[string]string{"argocd.argoproj.io/tracking-id": "shop:apps/Deployment:prod/api"}
	if _, err := cfg.Resolve(key, "uid-1", nil, argo); err != nil {
		t.Fatalf("the stated controller was refused: %v", err)
	}

	helmLabels := map[string]string{"app.kubernetes.io/managed-by": "Helm"}
	helmAnnotations := map[string]string{
		"meta.helm.sh/release-name":      "shop",
		"meta.helm.sh/release-namespace": "prod",
	}
	_, err := cfg.Resolve(key, "uid-1", helmLabels, helmAnnotations)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want %v", err, ErrConflict)
	}
	if !strings.Contains(err.Error(), "argocd") {
		t.Errorf("the refusal does not name what was expected: %v", err)
	}
}

// Stating no expectation keeps the previous behaviour: markers are recorded
// and never asked to agree with anything.
func TestResolveWithNoStatedOwnerStillResolves(t *testing.T) {
	key := WorkloadKey{Namespace: "prod", Kind: "Deployment", Name: "api"}
	cfg := Config{Rules: []Rule{{
		Workload: key,
		Source: Source{RepoURL: "https://git.synthetic.invalid/org/infra",
			Branch: "main", Path: "apps/api.json"},
	}}}
	res, err := cfg.Resolve(key, "uid-1",
		map[string]string{"app.kubernetes.io/instance": "whatever"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Ownership.Application != "whatever" {
		t.Errorf("the marker was not recorded: %+v", res.Ownership)
	}
}
