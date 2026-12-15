package agent

import (
	"fmt"
	"strings"
)

// Scope is the investigation boundary the operator authorised, from flags or
// configuration and never from the goal text or anything the model produces.
// The zero value is cluster-wide, so restricting is always deliberate.
//
// It authorises nothing: a plan in scope is still a read-only proposal.
type Scope struct {
	Namespace string
	// Kind is required with Workload: one namespace can hold a Deployment and a
	// StatefulSet of the same name.
	Kind     string
	Workload string
}

// canonicalKinds is what resolveWorkloadOwner can produce. Scoping to a kind
// Burn never attributes would authorise an empty set.
var canonicalKinds = []string{"Deployment", "StatefulSet", "DaemonSet"}

func canonicalKind(kind string) bool {
	for _, k := range canonicalKinds {
		if k == kind {
			return true
		}
	}
	return false
}

func (s Scope) Restricted() bool { return s.Namespace != "" }

func (s Scope) String() string {
	switch {
	case s.Workload != "":
		return s.Kind + " " + s.Namespace + "/" + s.Workload
	case s.Namespace != "":
		return s.Namespace
	}
	return "cluster"
}

// validate rejects a scope that cannot mean anything. A workload without a
// namespace is an error rather than a silent widening.
func (s Scope) validate() error {
	switch {
	case s.Workload != "" && s.Namespace == "":
		return fmt.Errorf("scope: a workload needs the namespace it runs in")
	case s.Workload != "" && s.Kind == "":
		return fmt.Errorf("scope: a workload needs its kind, one of %s: "+
			"a name alone can match more than one workload", strings.Join(canonicalKinds, ", "))
	case s.Kind != "" && s.Workload == "":
		return fmt.Errorf("scope: a kind restricts nothing on its own; name the workload too")
	case s.Kind != "" && !canonicalKind(s.Kind):
		return fmt.Errorf("scope: kind %q is not one Burn attributes workloads to; use one of %s",
			s.Kind, strings.Join(canonicalKinds, ", "))
	}
	if err := checkNamespace("scope", s.Namespace); err != nil {
		return err
	}
	return checkWorkloadName("scope", s.Workload)
}

// allowsNamespace reports whether work covering ns is inside the scope. A
// cluster-wide request is refused under a restricted scope rather than
// narrowed, so the attempt is visible.
func (s Scope) allowsNamespace(ns string) bool {
	if s.Namespace == "" {
		return true
	}
	return ns == s.Namespace
}

// allowsWorkload reports whether one workload is inside the scope. Identity
// is the whole triple.
func (s Scope) allowsWorkload(kind, namespace, name string) bool {
	if !s.allowsNamespace(namespace) {
		return false
	}
	if s.Workload == "" {
		return true
	}
	return s.Workload == name && s.Kind == kind
}

// allowsClusterEvidence reports whether tools that reach past a single
// namespace may run. Billing reconciliation and spot readiness report on the
// whole cluster, which a namespace-scoped investigation does not authorise.
func (s Scope) allowsClusterEvidence() bool { return !s.Restricted() }

// outOfScope names the boundary and nothing else: a refusal is not an
// invitation to probe for what exists.
func (s Scope) outOfScope(what string) error {
	return fmt.Errorf("%s is outside this investigation's scope (%s)", what, s)
}
