// Package policy evaluates execution eligibility and records authorization.
//
// It answers from operator configuration only, never from model output. The
// default is deny: an absent rule is not a permission, an empty configuration
// permits nothing, and every refusal names the rule that refused.
package policy

import (
	"fmt"
	"time"

	"github.com/tanrikuluozlem/burn/internal/plan"
)

// Config is the operator-supplied execution policy. Its zero value permits
// nothing.
type Config struct {
	// Namespaces is an allowlist. Empty denies everything.
	Namespaces []string `json:"namespaces"`
	// Kinds is an allowlist of controller kinds. Empty denies everything.
	Kinds []string `json:"kinds"`
	// MaxReductionPercent caps how far one resource may fall, per resource,
	// as a percentage of its current request. Zero denies every reduction.
	MaxReductionPercent float64 `json:"max_reduction_percent"`
	// MinReplicas refuses a workload running fewer replicas than this, so a
	// singleton is not rewritten by default.
	MinReplicas int32 `json:"min_replicas"`
	// RequirePDB refuses a workload with no PodDisruptionBudget.
	RequirePDB bool `json:"require_pdb"`
	// AllowHPA permits a workload with a HorizontalPodAutoscaler. False by
	// default: Burn does not collect enough to judge a change under an
	// autoscaler that reacts to requests.
	AllowHPA bool `json:"allow_hpa"`
}

// Subject is the workload as the cluster reported it, not as the model
// described it.
type Subject struct {
	Kind      string
	Namespace string
	Name      string
	Replicas  int32
	HasPDB    bool
	HasHPA    bool
}

// Decision carries the reasons that produced it. A denial always has one.
type Decision struct {
	Allowed bool
	Reasons []string
}

func (d Decision) Error() string {
	if d.Allowed {
		return ""
	}
	return fmt.Sprintf("policy refused: %v", d.Reasons)
}

func allowed(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// Evaluate is pure: the same configuration and subject give the same decision,
// and nothing it reads can be influenced by a model.
func Evaluate(cfg Config, s Subject, p *plan.Plan) Decision {
	var reasons []string

	if p == nil {
		return Decision{Reasons: []string{"no plan"}}
	}
	if p.Readiness != plan.ReadinessInvestigation {
		reasons = append(reasons, fmt.Sprintf("readiness %q is not supported", p.Readiness))
	}
	if p.Target.Kind != s.Kind || p.Target.Namespace != s.Namespace || p.Target.Name != s.Name {
		reasons = append(reasons, fmt.Sprintf("the plan targets %s %s/%s but policy was asked about %s %s/%s",
			p.Target.Kind, p.Target.Namespace, p.Target.Name, s.Kind, s.Namespace, s.Name))
	}

	reasons = append(reasons, workloadReasons(cfg, s)...)
	reasons = append(reasons, reductionReasons(cfg, p)...)

	return Decision{Allowed: len(reasons) == 0, Reasons: reasons}
}

// EvaluateRollback judges whether Burn may write to this workload at all, with
// no plan involved. A restoration raises requests back, so the reduction cap
// does not apply. The subject is the current one: a plan recorded days ago
// establishes nothing about the workload today.
func EvaluateRollback(cfg Config, s Subject) Decision {
	reasons := workloadReasons(cfg, s)
	return Decision{Allowed: len(reasons) == 0, Reasons: reasons}
}

// workloadReasons are the constraints about the workload rather than about a
// proposed change. Both evaluations share them.
func workloadReasons(cfg Config, s Subject) []string {
	var reasons []string
	if !allowed(cfg.Namespaces, s.Namespace) {
		reasons = append(reasons, fmt.Sprintf("namespace %q is not in the allowlist", s.Namespace))
	}
	if !allowed(cfg.Kinds, s.Kind) {
		reasons = append(reasons, fmt.Sprintf("kind %q is not in the allowlist", s.Kind))
	}
	if s.Replicas < cfg.MinReplicas {
		reasons = append(reasons, fmt.Sprintf("%d replicas is below the required %d", s.Replicas, cfg.MinReplicas))
	}
	if cfg.RequirePDB && !s.HasPDB {
		reasons = append(reasons, "no PodDisruptionBudget")
	}
	if s.HasHPA && !cfg.AllowHPA {
		reasons = append(reasons, "a HorizontalPodAutoscaler manages this workload")
	}
	return reasons
}

// reductionReasons caps each resource separately.
func reductionReasons(cfg Config, p *plan.Plan) []string {
	var reasons []string
	for _, r := range []struct {
		name             string
		current, propose *plan.Value
	}{
		{"cpu", p.Current.CPUMillicores, p.Proposed.CPUMillicores},
		{"memory", p.Current.MemoryBytes, p.Proposed.MemoryBytes},
	} {
		if r.current == nil || r.propose == nil {
			continue
		}
		if r.current.Amount <= 0 {
			reasons = append(reasons, fmt.Sprintf("%s has no current request to reduce", r.name))
			continue
		}
		if r.propose.Amount >= r.current.Amount {
			continue // an increase is not a reduction; the cap does not apply
		}
		cut := (r.current.Amount - r.propose.Amount) / r.current.Amount * 100
		if cut > cfg.MaxReductionPercent {
			reasons = append(reasons, fmt.Sprintf(
				"%s falls %.1f%%, above the permitted %.1f%%", r.name, cut, cfg.MaxReductionPercent))
		}
	}
	return reasons
}

// Approval is an operator's decision about one exact plan.
//
// Trust model: a local file. It establishes that someone with write access to
// the state directory approved a plan, not who, and it is not tamper-proof —
// the plan hash detects an edited plan, not a forged approval. The trust
// boundary is the filesystem and the operator account.
type Approval struct {
	// PlanHash binds the approval to one exact plan. A plan edited afterwards
	// hashes differently and the approval no longer matches it.
	PlanHash string `json:"plan_hash"`
	// TargetUID binds it to one exact object. A workload recreated under the
	// same name is a different object and inherits nothing.
	TargetUID string `json:"target_uid"`
	// Operator is an attribution, not an authentication.
	Operator string `json:"operator"`
	// Scope records the resources the approval covers, so a widened change
	// cannot ride on it.
	Resources []string `json:"resources"`

	// OperationDigest binds the approval to one repository, branch, manifest
	// path, container and patch; without it the same approval could write a
	// different file elsewhere. Empty until Bind, and an empty one authorises no
	// dispatch.
	OperationDigest string `json:"operation_digest,omitempty"`

	GrantedAt time.Time `json:"granted_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Reasons   []string  `json:"policy_reasons,omitempty"`
}

// Bind records the one operation this approval authorises. It is separate from
// Grant because the operation is known only after the mapping is resolved and
// the patch generated. Rebinding is refused.
func (a *Approval) Bind(digest string) error {
	switch {
	case a == nil:
		return ErrNoApproval
	case digest == "":
		return fmt.Errorf("%w: an operation digest is required", ErrNoApproval)
	case a.OperationDigest != "" && a.OperationDigest != digest:
		return fmt.Errorf("%w: this approval is already bound to another operation", ErrNoApproval)
	}
	a.OperationDigest = digest
	return nil
}

// Authorizes is Covers plus the operation binding, asked immediately before an
// external side effect so a caller cannot dispatch on the weaker question.
func (a *Approval) Authorizes(p *plan.Plan, targetUID, operationDigest string, now time.Time) error {
	if err := a.Covers(p, targetUID, now); err != nil {
		return err
	}
	switch {
	case operationDigest == "":
		return fmt.Errorf("%w: nothing identifies the operation being authorised", ErrNoApproval)
	case a.OperationDigest == "":
		return fmt.Errorf("%w: the approval is not bound to an operation", ErrNoApproval)
	case a.OperationDigest != operationDigest:
		return fmt.Errorf("%w: the approval authorises a different operation", ErrNoApproval)
	}
	return nil
}

// ErrNoApproval is the default answer when nobody approved anything.
var ErrNoApproval = fmt.Errorf("no approval")

// Grant refuses to record an approval for a plan policy denied, so a denial
// cannot be read back as permission.
func Grant(d Decision, p *plan.Plan, targetUID, operator string, now time.Time, ttl time.Duration) (*Approval, error) {
	if !d.Allowed {
		return nil, fmt.Errorf("%w: %s", ErrNoApproval, d.Error())
	}
	if p == nil || targetUID == "" || operator == "" {
		return nil, fmt.Errorf("%w: an approval needs a plan, a target uid and an operator", ErrNoApproval)
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("%w: an approval needs an expiry", ErrNoApproval)
	}
	hash, err := p.Hash()
	if err != nil {
		return nil, fmt.Errorf("hash plan: %w", err)
	}

	return &Approval{
		PlanHash:  hash,
		TargetUID: targetUID,
		Operator:  operator,
		Resources: changedResources(p),
		GrantedAt: now.UTC(),
		ExpiresAt: now.UTC().Add(ttl),
	}, nil
}

// changedResources names what the plan alters, so a CPU approval cannot cover
// a memory change.
func changedResources(p *plan.Plan) []string {
	var out []string
	if p.Proposed.CPUMillicores != nil {
		out = append(out, "cpu")
	}
	if p.Proposed.MemoryBytes != nil {
		out = append(out, "memory")
	}
	return out
}

// Covers reports whether this approval still authorises exactly this plan
// against exactly this object. Every clause refuses by default.
func (a *Approval) Covers(p *plan.Plan, targetUID string, now time.Time) error {
	if a == nil {
		return ErrNoApproval
	}
	if p == nil {
		return fmt.Errorf("%w: nothing to check an approval against", ErrNoApproval)
	}
	hash, err := p.Hash()
	if err != nil {
		return fmt.Errorf("hash plan: %w", err)
	}
	switch {
	case a.PlanHash == "" || a.PlanHash != hash:
		return fmt.Errorf("%w: the plan changed after it was approved", ErrNoApproval)
	case a.TargetUID == "" || a.TargetUID != targetUID:
		return fmt.Errorf("%w: the approval names a different object", ErrNoApproval)
	case !now.Before(a.ExpiresAt):
		return fmt.Errorf("%w: the approval expired at %s", ErrNoApproval, a.ExpiresAt.Format(time.RFC3339))
	}
	// Scope is checked explicitly, though the hash check would also catch it.
	want := changedResources(p)
	if len(want) != len(a.Resources) {
		return fmt.Errorf("%w: the approval covers %v, the plan changes %v", ErrNoApproval, a.Resources, want)
	}
	for i := range want {
		if want[i] != a.Resources[i] {
			return fmt.Errorf("%w: the approval covers %v, the plan changes %v", ErrNoApproval, a.Resources, want)
		}
	}
	return nil
}
