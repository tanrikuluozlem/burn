// Package gitops resolves which repository defines a workload, from an explicit
// mapping the operator writes.
//
// Reading Argo CD Application resources was rejected: it would widen Burn's
// ClusterRole to argoproj.io resources it otherwise never reads, and bind Burn
// to one controller. Both reads are read-only; the objection is the breadth of
// the access, not its kind.
//
// Cluster metadata is never an authorization input. Markers are read only to
// notice disagreement with the mapping; they never choose a repository, branch
// or path.
package gitops

import (
	"fmt"
	"sort"
	"strings"
)

// Source is where a workload is defined. Every field is operator-supplied.
type Source struct {
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	Path    string `json:"path"`
}

func (s Source) String() string { return s.RepoURL + "@" + s.Branch + ":" + s.Path }

func (s Source) validate() error {
	switch {
	case s.RepoURL == "":
		return fmt.Errorf("repo_url required")
	case s.Branch == "":
		return fmt.Errorf("branch required: Burn does not assume a default")
	case s.Path == "":
		return fmt.Errorf("path required")
	case strings.Contains(s.Path, ".."):
		return fmt.Errorf("path %q escapes the repository", s.Path)
	case strings.HasPrefix(s.Path, "/"):
		return fmt.Errorf("path %q must be relative to the repository root", s.Path)
	}
	return nil
}

// WorkloadKey identifies the controller a rule is about. The key is the
// namespace/kind/name triple because a config file cannot hold a UID; the UID
// is checked where the object is resolved.
type WorkloadKey struct {
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

func (k WorkloadKey) String() string { return k.Kind + " " + k.Namespace + "/" + k.Name }

type Rule struct {
	Workload WorkloadKey `json:"workload"`
	Source   Source      `json:"source"`
	// Expect is what the operator says manages this workload. It is optional;
	// stated, it is checked against the cluster's own markers, and a
	// disagreement refuses rather than being resolved in either direction.
	// Markers still never choose a repository.
	Expect ExpectedOwnership `json:"expect,omitempty"`
}

// ExpectedOwnership is the operator's statement, written in the mapping file
// rather than read from the cluster.
type ExpectedOwnership struct {
	Controller  string `json:"controller,omitempty"`
	Application string `json:"application,omitempty"`
}

func (e ExpectedOwnership) ownership() Ownership {
	return Ownership{Controller: e.Controller, Application: e.Application}
}

// Config is the whole mapping. Its zero value maps nothing, so an unmapped
// workload is refused rather than guessed.
type Config struct {
	Rules []Rule `json:"rules"`
}

// Errors are distinct because the operator's next action differs for each.
var (
	// ErrNoMapping means nobody said where this workload is defined.
	ErrNoMapping = fmt.Errorf("no mapping")
	// ErrAmbiguous means more than one rule claims it.
	ErrAmbiguous = fmt.Errorf("ambiguous mapping")
	// ErrInvalid means a rule is not usable as written.
	ErrInvalid = fmt.Errorf("invalid mapping")
	// ErrConflict means the cluster's own metadata disagrees with the mapping.
	ErrConflict = fmt.Errorf("mapping conflicts with cluster metadata")
)

// Validate checks the whole configuration before anything is resolved, so a
// typo surfaces at load rather than at use.
func (c Config) Validate() error {
	seen := map[WorkloadKey]int{}
	for i, r := range c.Rules {
		if r.Workload.Namespace == "" || r.Workload.Kind == "" || r.Workload.Name == "" {
			return fmt.Errorf("%w: rule %d needs a namespace, kind and name", ErrInvalid, i)
		}
		if err := r.Source.validate(); err != nil {
			return fmt.Errorf("%w: rule %d (%s): %v", ErrInvalid, i, r.Workload, err)
		}
		if prev, dup := seen[r.Workload]; dup {
			return fmt.Errorf("%w: rules %d and %d both claim %s", ErrAmbiguous, prev, i, r.Workload)
		}
		seen[r.Workload] = i
	}
	return nil
}

// Ownership markers live in the map upstream writes them to; reading a label
// from the annotation map finds nothing and reads as "unmanaged". Verified
// against upstream on 2026-12-15:
//
//   - Argo CD writes argocd.argoproj.io/tracking-id as an ANNOTATION and
//     app.kubernetes.io/instance as a LABEL, selected by
//     application.resourceTrackingMethod; the label key itself is
//     configurable through application.instanceLabelKey.
//     argo-cd.readthedocs.io/en/stable/user-guide/resource_tracking/
//   - Flux sets <group>/name and <group>/namespace as LABELS, in
//     fluxcd/pkg ssa.ResourceManager.SetOwnerLabels, which ends in
//     object.SetLabels; kustomize-controller passes
//     kustomize.toolkit.fluxcd.io and helm-controller helm.toolkit.fluxcd.io.
//   - Helm 3 sets app.kubernetes.io/managed-by=Helm as a LABEL and
//     meta.helm.sh/release-name and -namespace as ANNOTATIONS, in
//     helm/helm pkg/action/validate.go, which checkOwnership reads back.
//
// Each list is the minimum that identifies a supported controller.
var ownershipAnnotations = []string{
	"argocd.argoproj.io/tracking-id",
	"meta.helm.sh/release-name",
	"meta.helm.sh/release-namespace",
}

var ownershipLabels = []string{
	"app.kubernetes.io/instance",
	"app.kubernetes.io/managed-by",
	"helm.toolkit.fluxcd.io/name",
	"helm.toolkit.fluxcd.io/namespace",
	"kustomize.toolkit.fluxcd.io/name",
	"kustomize.toolkit.fluxcd.io/namespace",
}

// OwnershipAnnotations returns the allowlist the collector records.
func OwnershipAnnotations() []string { return append([]string(nil), ownershipAnnotations...) }

// OwnershipLabels is the same contract for labels; labels are not copied
// wholesale, because a label value can name a person or a team.
func OwnershipLabels() []string { return append([]string(nil), ownershipLabels...) }

// Ownership is what the cluster claims about who manages a workload: an
// observation, not a permission.
type Ownership struct {
	// Controller names the GitOps system, when one is recognisable.
	Controller string
	// Application is the GitOps system's own name, a third identity distinct from
	// the controller and the repository.
	Application string
	// Conflicted means more than one controller claims the workload; the
	// application name is then withheld.
	Conflicted bool
}

// trackingID reads Argo CD's tracking annotation, documented as
//
//	argocd.argoproj.io/tracking-id: my-app:apps/Deployment:default/my-deployment
//
// that is, <app>:<group>/<kind>:<namespace>/<name>. The tail is checked against
// the object in hand, so a marker copied from another resource is refused. The
// group is not compared: upstream does not document its spelling for core
// resources.
func trackingID(v string, k WorkloadKey) (string, bool) {
	parts := strings.Split(v, ":")
	if len(parts) != 3 {
		return "", false
	}
	app := parts[0]
	_, kind, ok := strings.Cut(parts[1], "/")
	if !ok || app == "" {
		return "", false
	}
	namespace, name, ok := strings.Cut(parts[2], "/")
	if !ok {
		return "", false
	}
	if kind != k.Kind || namespace != k.Namespace || name != k.Name {
		return "", false
	}
	return app, true
}

// ReadOwnership interprets the allowlisted markers for one workload. An absent
// or unrecognised marker yields an empty Ownership — not known, rather than
// unmanaged. Two controllers claiming one workload yields Conflicted.
func ReadOwnership(labels, annotations map[string]string, k WorkloadKey) Ownership {
	var found []Ownership

	if app, ok := trackingID(annotations["argocd.argoproj.io/tracking-id"], k); ok {
		found = append(found, Ownership{Controller: "argocd", Application: app})
	}
	if n := labels["kustomize.toolkit.fluxcd.io/name"]; n != "" {
		found = append(found, Ownership{Controller: "flux", Application: n})
	}
	if n := labels["helm.toolkit.fluxcd.io/name"]; n != "" {
		found = append(found, Ownership{Controller: "flux-helm", Application: n})
	}
	// Helm's own ownership check requires the managed-by label alongside the
	// release annotations.
	if n := annotations["meta.helm.sh/release-name"]; n != "" &&
		annotations["meta.helm.sh/release-namespace"] != "" &&
		labels["app.kubernetes.io/managed-by"] == "Helm" {
		found = append(found, Ownership{Controller: "helm", Application: n})
	}

	switch len(found) {
	case 0:
	case 1:
		return found[0]
	default:
		return Ownership{Conflicted: true}
	}

	// A bare instance label last and with no controller: it is a
	// Kubernetes-recommended label any tool may set.
	if app := labels["app.kubernetes.io/instance"]; app != "" {
		return Ownership{Application: app}
	}
	return Ownership{}
}

type Resolution struct {
	Workload  WorkloadKey
	TargetUID string
	Source    Source
	Ownership Ownership
}

// Resolve finds the one rule for a workload. targetUID is carried through
// rather than matched, because a config file cannot hold a UID; binding it here
// lets a later step confirm the same object.
func (c Config) Resolve(k WorkloadKey, targetUID string, labels, annotations map[string]string) (*Resolution, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if targetUID == "" {
		return nil, fmt.Errorf("%w: resolving %s needs the object's uid", ErrInvalid, k)
	}

	var found []Rule
	for _, r := range c.Rules {
		if r.Workload == k {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w: nothing maps %s to a repository", ErrNoMapping, k)
	case 1:
	default:
		return nil, fmt.Errorf("%w: %d rules claim %s", ErrAmbiguous, len(found), k)
	}

	res := &Resolution{
		Workload:  k,
		TargetUID: targetUID,
		Source:    found[0].Source,
		Ownership: ReadOwnership(labels, annotations, k),
	}
	if err := res.CheckOwnership(found[0].Expect.ownership()); err != nil {
		return nil, err
	}
	return res, nil
}

// CheckOwnership reports a disagreement between the mapping and what the
// cluster says manages the workload. A mismatch is surfaced so a human
// decides, because believing the marker is how an attacker redirects a change.
func (r *Resolution) CheckOwnership(expected Ownership) error {
	if expected.Controller != "" && expected.Controller != r.Ownership.Controller {
		return fmt.Errorf("%w: the mapping expects %s to be managed by %q and the cluster reports %q",
			ErrConflict, r.Workload, expected.Controller, r.Ownership.Controller)
	}
	if expected.Application == "" {
		return nil // the operator stated no expectation
	}
	if r.Ownership.Conflicted {
		return fmt.Errorf("%w: the mapping expects %s to be managed by %q, and more than one controller "+
			"claims it", ErrConflict, r.Workload, expected.Application)
	}
	if r.Ownership.Application == "" {
		return fmt.Errorf("%w: the mapping expects %s to be managed by %q, and the cluster says nothing",
			ErrConflict, r.Workload, expected.Application)
	}
	if r.Ownership.Application != expected.Application {
		return fmt.Errorf("%w: the mapping expects %q but the cluster reports %q for %s",
			ErrConflict, expected.Application, r.Ownership.Application, r.Workload)
	}
	return nil
}

// Supported states what this mapping can and cannot express, so a caller can
// print it rather than imply universal coverage.
func Supported() (supported, unsupported []string) {
	supported = []string{
		"one Kubernetes controller defined by one path in one repository and branch",
		"plain manifests and overlays, where the path holds the file that sets requests",
	}
	unsupported = []string{
		"a workload rendered from a Helm chart, where the path holds values rather than the resource",
		"a workload generated by an ApplicationSet, a chart dependency or any templating Burn cannot see",
		"one path defining several workloads that must change independently",
		"a workload whose source is chosen at render time rather than written down",
	}
	sort.Strings(supported)
	sort.Strings(unsupported)
	return supported, unsupported
}
