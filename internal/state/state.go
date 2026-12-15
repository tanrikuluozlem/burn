// Package state records what Burn intends to change, so a decision taken in
// one process can still be acted on, or refused, in another.
//
// It holds no authority: a record says an investigation produced a plan and
// what happened to it since, never that anyone approved the change.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
)

// SchemaVersion is the layout this package can read. A record written at any
// other version is refused rather than guessed at, and left exactly as it is
// on disk.
//
// Each boundary is a refusal rather than a migration because the older record
// lacks evidence that cannot be defaulted without inventing it: version 1 has
// no authorized operation, version 2 no content identity, revision or step
// record, version 3 no rollback record of its own, and version 4 no
// settlement evidence or merge time.
const SchemaVersion = 5

// Phase is where a run has got to. The names come from the roadmap's
// milestones, so each corresponds to something Burn will actually observe.
type Phase string

const (
	// PhaseRecorded is a validated plan and nothing more.
	PhaseRecorded Phase = "recorded"

	PhaseApproved Phase = "approved"

	PhasePRCreated Phase = "pr_created"
	PhasePRMerged  Phase = "pr_merged"
	PhaseDeploying Phase = "deploying"
	PhaseDeployed  Phase = "deployed"
	PhaseVerifying Phase = "verifying"

	// "verified" is deliberately absent: ADR-004 refuses it.
	PhaseEstimated    Phase = "estimated"
	PhaseInconclusive Phase = "inconclusive"
	PhaseRegressed    Phase = "regressed"

	// Rolling back is a phase of its own because a proposal is not a
	// restoration: a run is rolling_back from the moment a rollback is
	// claimed, and rolled_back only once the restoration is observed healthy.
	PhaseRollingBack Phase = "rolling_back"

	// Terminals reachable from most of the run.
	PhaseRolledBack Phase = "rolled_back"
	PhaseAbandoned  Phase = "abandoned"
)

// transitions is the whole machine; a phase absent from the map is terminal.
// Data rather than a switch, so a test can enumerate it.
var transitions = map[Phase][]Phase{
	PhaseRecorded:  {PhaseApproved, PhaseAbandoned},
	PhaseApproved:  {PhasePRCreated, PhaseAbandoned},
	PhasePRCreated: {PhasePRMerged, PhaseRollingBack, PhaseAbandoned},
	PhasePRMerged:  {PhaseDeploying, PhaseRollingBack},
	PhaseDeploying: {PhaseDeployed, PhaseRollingBack},
	PhaseDeployed:  {PhaseVerifying, PhaseRollingBack},
	PhaseVerifying: {PhaseEstimated, PhaseInconclusive, PhaseRegressed, PhaseRollingBack},
	PhaseRegressed: {PhaseRollingBack},

	// rolled_back is reachable only from rolling_back: nothing jumps
	// straight to it on the strength of a revert request existing.
	PhaseRollingBack: {PhaseRolledBack, PhaseAbandoned},
}

// Phases lists every phase, so a test can assert the machine is closed.
func Phases() []Phase {
	return []Phase{
		PhaseRecorded, PhaseApproved, PhasePRCreated, PhasePRMerged,
		PhaseDeploying, PhaseDeployed, PhaseVerifying,
		PhaseEstimated, PhaseInconclusive, PhaseRegressed,
		PhaseRollingBack, PhaseRolledBack, PhaseAbandoned,
	}
}

func known(p Phase) bool {
	for _, k := range Phases() {
		if k == p {
			return true
		}
	}
	return false
}

func CanTransition(from, to Phase) bool {
	for _, allowed := range transitions[from] {
		if allowed == to {
			return true
		}
	}
	return false
}

// TargetRef identifies the object a change would be written against.
//
// Namespace, kind and name are not identity: a Deployment deleted and
// recreated under the same name is a different object, and only the UID says
// so.
//
// ResourceVersion is opaque. Kubernetes documents it as a value clients pass
// back unmodified and must not parse, used for optimistic concurrency. Burn
// stores it to tell unchanged from changed, never to decide which of two
// versions is newer.
type TargetRef struct {
	Kind            string `json:"kind"`
	Namespace       string `json:"namespace"`
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resource_version"`
}

func (t TargetRef) String() string {
	return fmt.Sprintf("%s %s/%s", t.Kind, t.Namespace, t.Name)
}

// SameObject reports whether two references name the same object. Identity is
// the UID; the rest is description.
func (t TargetRef) SameObject(other TargetRef) bool {
	return t.UID != "" && t.UID == other.UID
}

// Unchanged is an equality test on an opaque value, never an ordering one.
func (t TargetRef) Unchanged(other TargetRef) bool {
	return t.SameObject(other) && t.ResourceVersion != "" &&
		t.ResourceVersion == other.ResourceVersion
}

// Validate is exported because rollout verification is asked about a target
// and must refuse an incomplete one before comparing anything.
func (t TargetRef) Validate() error {
	switch {
	case t.Kind == "" || t.Namespace == "" || t.Name == "":
		return fmt.Errorf("target needs kind, namespace and name")
	case t.UID == "":
		return fmt.Errorf("target needs a uid: name alone is not identity")
	case t.ResourceVersion == "":
		return fmt.Errorf("target needs the resource version it was read at")
	}
	return nil
}

// ContainerState is one container's resource block as it stood before any
// change, recorded when the plan was validated and never recomputed.
type ContainerState struct {
	Name          string `json:"name"`
	CPURequest    int64  `json:"cpu_request_millicores"`
	CPULimit      int64  `json:"cpu_limit_millicores"`
	MemoryRequest int64  `json:"memory_request_bytes"`
	MemoryLimit   int64  `json:"memory_limit_bytes"`
}

// Transition is one move, kept so a run reads back as a history rather than a
// single current value.
type Transition struct {
	From Phase     `json:"from"`
	To   Phase     `json:"to"`
	At   time.Time `json:"at"`
	Note string    `json:"note,omitempty"`
}

// Run is one optimization from plan to outcome: the plan, the identity of
// what it is about, the pre-change resource state a revert would need, and an
// optional financial baseline.
//
// It deliberately carries no workload annotations or labels: recording
// arbitrary author-supplied text into durable state would persist more than
// anyone asked for.
type Run struct {
	SchemaVersion int        `json:"schema_version"`
	ID            string     `json:"id"`
	Phase         Phase      `json:"phase"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	Plan          *plan.Plan `json:"plan"`
	PlanHash      string     `json:"plan_hash"`

	Target   TargetRef        `json:"target"`
	PreState []ContainerState `json:"pre_state"`

	Baseline *Baseline `json:"baseline,omitempty"`

	// Approval is absent until an operator grants one. Its absence is the
	// default answer to "may this be executed".
	Approval *policy.Approval `json:"approval,omitempty"`

	// Operation is the external operation, absent until one is claimed. The
	// claim is persisted before the first remote mutation, so a crash leaves a
	// record saying an owner was chosen rather than nothing.
	Operation *OperationRecord `json:"operation,omitempty"`

	// RollbackApproval is a second operator decision. The forward approval
	// does not authorise it: an approval is bound to one operation digest,
	// and undoing a change is a mutation somebody has to decide on in its own
	// right, against policy as it stands then.
	RollbackApproval *policy.Approval `json:"rollback_approval,omitempty"`

	Rollback *RollbackRecord `json:"rollback,omitempty"`

	History []Transition `json:"history"`
}

// Operation statuses. Claimed is written before the first remote mutation and
// is durable; every other status is reached only by an owner proving its
// claim.
const (
	// OperationClaimed means one execution owner has been chosen and the
	// intent is on disk. A remote mutation may be in flight.
	OperationClaimed    = "claimed"
	OperationDispatched = "dispatched"
)

// Rollback statuses.
//
// They are separate from the forward operation's because a rollback is a
// separate mutation with its own authorization, its own owner and its own
// remote artifacts. Each one is a fact somebody established, and the
// distinctions are the point: a proposal is not a merge, a merge is not a
// restoration, and a restoration is not a healthy workload.
const (
	// RollbackClaimed means an owner was chosen and the intent is on disk. A
	// remote mutation may be in flight.
	RollbackClaimed = "claimed"
	// RollbackProposed means the revert pull request is confirmed open.
	RollbackProposed = "proposed"
	// RollbackMerged means that request was observed merged. The restoration
	// is in the source of truth; it is not yet in the cluster.
	RollbackMerged = "merged"
	// RollbackRestored means the intended workload was observed carrying the
	// authorized restoration values.
	RollbackRestored = "restored"
	// RollbackComplete means the restoration is present and the rollout
	// reached its healthy state. Only this status justifies PhaseRolledBack.
	RollbackComplete = "complete"
)

// ResourceValue is one request as the source manifest states it. Presence is
// carried separately because an absent request and a request of zero are
// different instructions to Kubernetes.
type ResourceValue struct {
	Present  bool   `json:"present"`
	Quantity string `json:"quantity,omitempty"`
}

func (v ResourceValue) String() string {
	if !v.Present {
		return "absent"
	}
	return v.Quantity
}

// validate refuses a value that does not mean one thing. Absent with a
// quantity, and present without one, are both records two readers would read
// differently.
func (v ResourceValue) validate(what string) error {
	switch {
	case !v.Present && v.Quantity != "":
		return fmt.Errorf("%s is recorded absent and also holds %q", what, v.Quantity)
	case !v.Present:
		return nil
	case v.Quantity == "":
		return fmt.Errorf("%s is recorded present with no quantity", what)
	}
	if _, err := resource.ParseQuantity(v.Quantity); err != nil {
		return fmt.Errorf("%s holds %q, which is not a valid quantity: %w", what, v.Quantity, err)
	}
	return nil
}

// ResourceDelta is what the operation changes, and only that. A field absent
// from Changed is not touched by the forward operation and must not be
// touched by a revert.
type ResourceDelta struct {
	Changed []string      `json:"changed"` // "cpu", "memory"
	CPUFrom ResourceValue `json:"cpu_from"`
	CPUTo   ResourceValue `json:"cpu_to"`
	MemFrom ResourceValue `json:"memory_from"`
	MemTo   ResourceValue `json:"memory_to"`
}

func (d ResourceDelta) Changes(name string) bool {
	for _, c := range d.Changed {
		if c == name {
			return true
		}
	}
	return false
}

// Validate checks that the delta says exactly one thing about each resource
// it claims to change, and nothing about any other: a resource named in
// Changed with no value to write, or a value recorded for a resource that is
// not changed, would let a later reader believe the operation did something
// it did not.
//
// It is exported because rollout verification is asked about a delta and has
// to refuse a malformed one before comparing anything.
func (d ResourceDelta) Validate() error {
	if len(d.Changed) == 0 {
		return fmt.Errorf("the expected change names no resource")
	}
	seen := map[string]bool{}
	for _, c := range d.Changed {
		switch c {
		case "cpu", "memory":
		default:
			return fmt.Errorf("the expected change names %q; only cpu and memory requests are in scope", c)
		}
		if seen[c] {
			return fmt.Errorf("the expected change names %q twice", c)
		}
		seen[c] = true
	}

	for _, f := range []struct {
		name     string
		from, to ResourceValue
	}{
		{"cpu", d.CPUFrom, d.CPUTo},
		{"memory", d.MemFrom, d.MemTo},
	} {
		if err := f.from.validate("the pre-change " + f.name + " request"); err != nil {
			return err
		}
		if err := f.to.validate("the " + f.name + " request to be written"); err != nil {
			return err
		}
		if seen[f.name] {
			if !f.to.Present {
				// The forward operation writes a value; removing a request is not
				// something Burn does, so an absent destination means the record does
				// not describe the change it claims.
				return fmt.Errorf("the expected change names %s but records no value to write", f.name)
			}
			continue
		}
		if f.from.Present || f.to.Present {
			return fmt.Errorf("the expected change records a %s value but does not change %s", f.name, f.name)
		}
	}
	return nil
}

// AuthorizedOperation is what an operator authorized, fixed at claim time.
//
// It is immutable: DirStore refuses a write that alters it once set. Recovery
// and rollback read their destination from here and never from a caller, so a
// later invocation cannot be pointed at a different repository, branch, path
// or container. It holds identifiers and quantities, and no credential.
type AuthorizedOperation struct {
	// Digest is policy.Approval.OperationDigest, the binding between the
	// approval and this exact operation.
	Digest   string `json:"digest"`
	PlanHash string `json:"plan_hash"`

	RepoURL string `json:"repo_url"`
	Base    string `json:"base_branch"`
	Path    string `json:"manifest_path"`
	Head    string `json:"head_branch"`

	Target    TargetRef `json:"target"`
	Container string    `json:"container"`

	// BaseCommit is the commit the head branch is created from and the
	// manifest was read at; BlobSHA is that manifest's blob.
	BaseCommit string `json:"base_commit"`
	BlobSHA    string `json:"blob_sha"`

	PatchSHA256 string `json:"patch_sha256"`
	// ContentSHA256 is the sha256 of the exact manifest bytes this operation
	// writes, computed before anything remote is touched. It lets
	// reconciliation ask whether what is on a branch is the authorized change
	// rather than whether it touches the authorized path.
	ContentSHA256 string `json:"content_sha256"`
	// Expected is the manifest change: what the source said and what it will
	// say. Its provenance is the source manifest, never the live workload.
	Expected ResourceDelta `json:"expected"`

	ClaimID   string    `json:"claim_id"`
	ClaimedAt time.Time `json:"claimed_at"`
	Attempt   int       `json:"attempt"`
}

// fingerprint hashes a value's JSON form. A value that cannot be marshalled
// gets a constant no real value produces, so an encoding failure reads as
// changed rather than unchanged.
func fingerprint(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unmarshalable"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// fingerprint is what DirStore compares to enforce immutability. It covers
// every field, so any alteration is detected.
func (a *AuthorizedOperation) fingerprint() string {
	if a == nil {
		return ""
	}
	return fingerprint(*a)
}

// isHex64 reports whether s is a SHA-256 as Burn writes one: 64 lower-case
// hex characters, no prefix, no abbreviation.
//
// It is not applied to Git object identifiers: those are the host's, are
// sha-1 or sha-256 depending on the repository, and are abbreviated by hosts.
func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxOpaqueID bounds an identifier Burn did not choose the format of. A
// sanity bound on a persisted record, not a parse.
const maxOpaqueID = 256

// opaqueID checks an identifier whose format belongs to the Git host:
// present, bounded, and free of whitespace and control characters.
func opaqueID(s, what string) error {
	switch {
	case s == "":
		return fmt.Errorf("%s is empty", what)
	case len(s) > maxOpaqueID:
		return fmt.Errorf("%s is %d characters long", what, len(s))
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c == 0x7f {
			return fmt.Errorf("%s holds a space or control character", what)
		}
	}
	return nil
}

func (a *AuthorizedOperation) validate() error {
	if a == nil {
		return nil
	}
	switch {
	case a.Digest == "":
		return fmt.Errorf("authorized operation needs the approval's operation digest")
	case a.PlanHash == "":
		return fmt.Errorf("authorized operation needs a plan hash")
	case a.RepoURL == "" || a.Base == "" || a.Path == "":
		return fmt.Errorf("authorized operation needs a repository, base branch and path")
	case a.Head == "":
		return fmt.Errorf("authorized operation needs a head branch")
	case a.Container == "":
		return fmt.Errorf("authorized operation needs a container")
	case a.PatchSHA256 == "":
		return fmt.Errorf("authorized operation needs the approved patch identity")
	case !isHex64(a.PatchSHA256):
		return fmt.Errorf("authorized operation records a patch identity %q, which is not a sha-256: "+
			"64 lower-case hexadecimal characters are required", a.PatchSHA256)
	case a.ContentSHA256 == "":
		return fmt.Errorf("authorized operation needs the identity of the content it writes")
	case !isHex64(a.ContentSHA256):
		return fmt.Errorf("authorized operation records a content identity %q, which is not a sha-256: "+
			"64 lower-case hexadecimal characters are required", a.ContentSHA256)
	case a.ClaimID == "":
		return fmt.Errorf("authorized operation needs a claim")
	case a.ClaimedAt.IsZero():
		return fmt.Errorf("authorized operation needs the time it was claimed")
	case a.Attempt < 1:
		return fmt.Errorf("authorized operation records attempt %d", a.Attempt)
	case a.Head == a.Base:
		return fmt.Errorf("authorized operation would propose %q into itself", a.Head)
	}
	// Host identifiers, so they are checked for being usable rather than for
	// being a particular hash.
	if err := opaqueID(a.BaseCommit, "the base commit"); err != nil {
		return fmt.Errorf("authorized operation: %w", err)
	}
	if err := opaqueID(a.BlobSHA, "the base blob"); err != nil {
		return fmt.Errorf("authorized operation: %w", err)
	}
	if err := a.Expected.Validate(); err != nil {
		return fmt.Errorf("authorized operation: %w", err)
	}
	return a.Target.Validate()
}

// Remote steps, recorded as each completes under the owner's claim. They
// exist because the artifacts are not all self-describing: a commit has a sha
// to record, a created branch has nothing but the fact that it was created,
// and without that fact recovery cannot tell "never got that far" from "got
// that far and the process died".
const (
	StepBranch      = "branch"
	StepCommit      = "commit"
	StepPullRequest = "pull_request"
)

func stepOrder() []string { return []string{StepBranch, StepCommit, StepPullRequest} }

// Observation is what a read-only reconciliation established, kept apart from
// the owner's progress. Writing what it saw into Status or PRURL would make
// an observation indistinguishable from the owner's own record, and an
// observation is always of the past.
type Observation struct {
	// TakenAt is when the observer read the record, and what observations are
	// ordered by. Ordering by completion time would be wrong: two
	// reconciliations can overlap, and the one that started first can finish
	// last.
	TakenAt time.Time `json:"taken_at"`
	// At is when the observation was completed and recorded. The gap between
	// the two is how long the remote questions took.
	At      time.Time `json:"at"`
	Finding string    `json:"finding"`
	Detail  string    `json:"detail"`

	HeadCommit string `json:"head_commit,omitempty"`
	PRNumber   int    `json:"pr_number,omitempty"`
	PRURL      string `json:"pr_url,omitempty"`
}

func (o Observation) validate() error {
	switch {
	case o.TakenAt.IsZero():
		return fmt.Errorf("an observation needs the time it was taken")
	case o.At.IsZero():
		return fmt.Errorf("an observation needs the time it was recorded")
	case o.At.Before(o.TakenAt):
		return fmt.Errorf("an observation recorded at %s was taken later, at %s",
			o.At.Format(time.RFC3339Nano), o.TakenAt.Format(time.RFC3339Nano))
	case o.Finding == "":
		return fmt.Errorf("an observation needs a finding")
	case o.Detail == "":
		return fmt.Errorf("an observation needs a detail")
	}
	return nil
}

// ObservedMerged is the one finding the persisted lifecycle turns on, so its
// spelling lives with the record rather than in the package that produces it.
const ObservedMerged = "merged"

// OperationSeen is the operation an observer read, named so the store can
// refuse an observation of a record that has since moved.
//
// ClaimID here is an identifier, not a credential: it answers which operation
// was looked at, never whether the observer may write.
//
// Revision is why a claim and a status are not enough. Progress moves within
// a status — a dispatch records the branch, then the commit, staying
// "claimed" throughout — so only the revision tells an observation apart from
// one taken against a record that no longer exists.
type OperationSeen struct {
	ClaimID  string
	Status   string
	Revision int
}

// AuthorizedRollback is what an operator authorized for the rollback, fixed
// at claim time and immutable afterwards.
//
// It is a separate type from AuthorizedOperation because it authorises a
// different thing: the forward authorization says write these new values,
// this says put these recorded values back. Collapsing them would let the
// forward digest stand for either. It holds no credential.
type AuthorizedRollback struct {
	// Digest is policy.Approval.OperationDigest for the rollback, binding the
	// second approval to this exact restoration.
	Digest string `json:"digest"`
	// Forward is the forward Digest this undoes and ForwardClaimID the
	// attempt that performed it: which mutation is being reversed, not merely
	// which workload.
	Forward        string `json:"forward_digest"`
	ForwardClaimID string `json:"forward_claim_id"`

	PlanHash string `json:"plan_hash"`

	RepoURL string `json:"repo_url"`
	Base    string `json:"base_branch"`
	Path    string `json:"manifest_path"`
	Head    string `json:"head_branch"`

	Target TargetRef `json:"target"`
	// Prepared is the same object as it stood when this rollback was
	// prepared. Its uid is Target's, but its resource version is not and must
	// not be: a successful forward rollout moves it, as does any controller
	// status write.
	Prepared  TargetRef `json:"prepared"`
	Container string    `json:"container"`

	// BaseCommit is the commit the revert branch is created from and the
	// manifest was read at; BlobSHA is that manifest's blob. Neither is the
	// forward operation's: the rollback reads the source as it stands now.
	BaseCommit string `json:"base_commit"`
	BlobSHA    string `json:"blob_sha"`

	// ContentSHA256 is the sha256 of the exact manifest bytes the rollback
	// writes, computed before anything remote is touched.
	ContentSHA256 string `json:"content_sha256"`

	// Restore is the change the rollback makes, in the same direction as any
	// other: From is what the source holds now, To is the forward
	// operation's recorded pre-change value, and Changed names exactly the
	// resources the forward operation changed.
	Restore ResourceDelta `json:"restore"`

	ClaimID   string    `json:"claim_id"`
	ClaimedAt time.Time `json:"claimed_at"`
	Attempt   int       `json:"attempt"`
}

func (a *AuthorizedRollback) fingerprint() string {
	if a == nil {
		return ""
	}
	return fingerprint(*a)
}

func (a *AuthorizedRollback) validate() error {
	if a == nil {
		return nil
	}
	switch {
	case a.Digest == "":
		return fmt.Errorf("authorized rollback needs the approval's operation digest")
	case a.Forward == "":
		return fmt.Errorf("authorized rollback needs the digest of the operation it undoes")
	case a.ForwardClaimID == "":
		return fmt.Errorf("authorized rollback needs the claim of the operation it undoes")
	case a.Digest == a.Forward:
		return fmt.Errorf("authorized rollback carries the forward operation's own digest; " +
			"the forward approval does not authorise undoing it")
	case a.PlanHash == "":
		return fmt.Errorf("authorized rollback needs a plan hash")
	case a.RepoURL == "" || a.Base == "" || a.Path == "":
		return fmt.Errorf("authorized rollback needs a repository, base branch and path")
	case a.Head == "":
		return fmt.Errorf("authorized rollback needs a head branch")
	case a.Head == a.Base:
		return fmt.Errorf("authorized rollback would propose %q into itself", a.Head)
	case a.Container == "":
		return fmt.Errorf("authorized rollback needs a container")
	case a.ContentSHA256 == "":
		return fmt.Errorf("authorized rollback needs the identity of the content it writes")
	case !isHex64(a.ContentSHA256):
		return fmt.Errorf("authorized rollback records a content identity %q, which is not a sha-256: "+
			"64 lower-case hexadecimal characters are required", a.ContentSHA256)
	case a.ClaimID == "":
		return fmt.Errorf("authorized rollback needs a claim")
	case a.Prepared.UID != a.Target.UID:
		return fmt.Errorf("authorized rollback was prepared against object %s but is for %s",
			a.Prepared.UID, a.Target.UID)
	case a.Prepared.ResourceVersion == "":
		return fmt.Errorf("authorized rollback records no resource version for the workload it was " +
			"prepared against")
	case a.ClaimID == a.ForwardClaimID:
		return fmt.Errorf("authorized rollback reuses the forward operation's claim; " +
			"a rollback is a separate attempt with its own owner")
	case a.ClaimedAt.IsZero():
		return fmt.Errorf("authorized rollback needs the time it was claimed")
	case a.Attempt < 1:
		return fmt.Errorf("authorized rollback records attempt %d", a.Attempt)
	}
	if err := opaqueID(a.BaseCommit, "the base commit"); err != nil {
		return fmt.Errorf("authorized rollback: %w", err)
	}
	if err := opaqueID(a.BlobSHA, "the base blob"); err != nil {
		return fmt.Errorf("authorized rollback: %w", err)
	}
	if err := a.Restore.Validate(); err != nil {
		return fmt.Errorf("authorized rollback: %w", err)
	}
	return a.Target.Validate()
}

// Progress is what an owner has done remotely and what an observer saw,
// shared by the forward operation and the rollback because both record the
// same kind of fact.
//
// It holds no behaviour beyond reporting on itself: the store decides who may
// write which part, and the two records' statuses and authorizations stay
// their own.
type Progress struct {
	Status    string    `json:"status"`
	StartedAt time.Time `json:"started_at"`

	// Revision counts the writes an owner has made to this progress. The
	// claim is revision 1 and every accepted owner write that changes
	// progress is the next; an observation names the revision it was taken
	// against.
	//
	// It is not a lock and not a fence: it orders writes the store's lock has
	// already serialised.
	Revision int `json:"revision"`

	// Completed names the remote steps known to have happened, in order.
	Completed []string `json:"completed,omitempty"`

	CommitSHA string `json:"commit_sha,omitempty"`
	PRNumber  int    `json:"pr_number,omitempty"`
	PRURL     string `json:"pr_url,omitempty"`

	// Recovery is the owner's note about a step that failed or could not be
	// classified. Advisory text for an operator, never an input to a decision.
	Recovery string `json:"recovery,omitempty"`

	// Observed is the most recent read-only reconciliation, written by the
	// store's observation path and nothing else.
	Observed *Observation `json:"observed,omitempty"`
}

// OperationRecord is the run's record of the forward operation: the immutable
// authorization and the mutable progress, in one place so the two cannot
// disagree.
type OperationRecord struct {
	Authorized AuthorizedOperation `json:"authorized"`
	Progress
}

// RollbackRecord is a second record rather than more fields on the first,
// because a rollback is a separate mutation: a different authorization,
// operator decision, branch, commit and pull request, performed by a
// different owner. Keeping its identities on the forward record would mean
// the rollback's owner writing into the forward owner's progress.
type RollbackRecord struct {
	Authorized AuthorizedRollback `json:"authorized"`
	Progress

	// MergedAt is when the revert request was observed merged, taken from the
	// observation that established it. It is the boundary restoration
	// evidence has to come after: a healthy workload observed before this
	// instant was the forward change, not the restoration.
	MergedAt time.Time `json:"merged_at,omitempty"`

	// Evidence records what each status rested on and when, so a reader can
	// tell a rollback that was watched from one that was asserted.
	Evidence []SettlementEvidence `json:"evidence,omitempty"`
}

// SettlementFingerprint covers the rollback fields that are neither the
// authorization nor the owner's progress. Only a settlement may change them.
func (b *RollbackRecord) SettlementFingerprint() string {
	if b == nil {
		return ""
	}
	return fingerprint(struct {
		MergedAt time.Time
		Evidence []SettlementEvidence
	}{b.MergedAt, b.Evidence})
}

type SettlementEvidence struct {
	Status string `json:"status"`
	// TakenAt is when the evidence was observed; RecordedAt is when it was
	// written down. The gap between them is how stale the decision was.
	TakenAt    time.Time `json:"taken_at"`
	RecordedAt time.Time `json:"recorded_at"`
	// Revision is the rollback revision the evidence was taken against.
	Revision int    `json:"revision"`
	Detail   string `json:"detail"`
}

func (e SettlementEvidence) validate() error {
	switch {
	case e.Status == "":
		return fmt.Errorf("settlement evidence names no status")
	case e.TakenAt.IsZero():
		return fmt.Errorf("settlement evidence records no time it was taken")
	case e.RecordedAt.IsZero():
		return fmt.Errorf("settlement evidence records no time it was written")
	case e.RecordedAt.Before(e.TakenAt):
		return fmt.Errorf("settlement evidence was written at %s and taken later, at %s",
			e.RecordedAt.Format(time.RFC3339Nano), e.TakenAt.Format(time.RFC3339Nano))
	case e.Revision < 1:
		return fmt.Errorf("settlement evidence records revision %d", e.Revision)
	case e.Detail == "":
		return fmt.Errorf("settlement evidence records no detail")
	}
	return nil
}

// operationStatusOrder and rollbackStatusOrder are the orders their statuses
// happen in. A status moves forward through its order or stays; going back
// would mean something that happened has un-happened.
func operationStatusOrder() []string {
	return []string{OperationClaimed, OperationDispatched}
}

func rollbackStatusOrder() []string {
	return []string{RollbackClaimed, RollbackProposed, RollbackMerged, RollbackRestored, RollbackComplete}
}

func rank(order []string, status string) int {
	for i, s := range order {
		if s == status {
			return i
		}
	}
	return -1
}

// StatusRank is where a forward operation status sits in its order, or -1.
func StatusRank(status string) int { return rank(operationStatusOrder(), status) }

// RollbackStatusRank is where a rollback status sits in its order, or -1.
func RollbackStatusRank(status string) int { return rank(rollbackStatusOrder(), status) }

// ProgressFingerprint covers everything an owner writes, so the store can
// tell a write that touched progress from one that did not. The observation
// is deliberately outside it: progress belongs to the owner, an observation to
// an observer.
func (p *Progress) ProgressFingerprint() string {
	if p == nil {
		return ""
	}
	return fingerprint(struct {
		Status    string
		StartedAt time.Time
		Revision  int
		Completed []string
		CommitSHA string
		PRNumber  int
		PRURL     string
		Recovery  string
	}{p.Status, p.StartedAt, p.Revision, p.Completed, p.CommitSHA, p.PRNumber, p.PRURL, p.Recovery})
}

// ObservedFingerprint covers the observation and nothing else.
func (p *Progress) ObservedFingerprint() string {
	if p == nil {
		return ""
	}
	return fingerprint(p.Observed)
}

func (p *Progress) Did(step string) bool {
	if p == nil {
		return false
	}
	for _, s := range p.Completed {
		if s == step {
			return true
		}
	}
	return false
}

// Claimed reports whether an owner holds this operation and the remote
// outcome is not yet confirmed. A claimed run is never re-dispatched.
func (o *OperationRecord) Claimed() bool {
	return o != nil && o.Status == OperationClaimed
}

// OwnedBy is the guard every later write passes: ownership is proven, never
// assumed, and never transferred on a timer.
func (o *OperationRecord) OwnedBy(claimID string) bool {
	return o != nil && claimID != "" && o.Authorized.ClaimID == claimID
}

// Claimed reports whether a rollback is under way and unconfirmed.
func (b *RollbackRecord) Claimed() bool {
	return b != nil && b.Status == RollbackClaimed
}

// OwnedBy reports whether claimID owns this rollback. The forward
// operation's claim grants nothing here.
func (b *RollbackRecord) OwnedBy(claimID string) bool {
	return b != nil && claimID != "" && b.Authorized.ClaimID == claimID
}

// validateProgress is the part of validity both records share: a status in a
// known order, a start time, steps in order, and identities that agree with
// the steps that produced them.
func (p *Progress) validateProgress(order []string, what string) error {
	if rank(order, p.Status) < 0 {
		return fmt.Errorf("unknown %s status %q", what, p.Status)
	}
	if p.StartedAt.IsZero() {
		return fmt.Errorf("%s records no start time", what)
	}
	if p.Revision < 1 {
		return fmt.Errorf("%s records revision %d; the claim is revision 1", what, p.Revision)
	}

	steps := stepOrder()
	if len(p.Completed) > len(steps) {
		return fmt.Errorf("%s records %d completed steps; there are %d", what, len(p.Completed), len(steps))
	}
	for i, step := range p.Completed {
		if step != steps[i] {
			return fmt.Errorf("%s records step %q at position %d; the steps are %v in order",
				what, step, i, steps)
		}
	}
	if p.Did(StepCommit) && p.CommitSHA == "" {
		return fmt.Errorf("%s records a completed commit with no commit identity", what)
	}
	if p.CommitSHA != "" {
		if !p.Did(StepCommit) {
			return fmt.Errorf("%s records commit %s without recording the commit step", what, p.CommitSHA)
		}
		if err := opaqueID(p.CommitSHA, "the commit"); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	if (p.PRURL != "" || p.PRNumber != 0) && !p.Did(StepPullRequest) {
		return fmt.Errorf("%s records a pull request without recording the pull request step", what)
	}
	if p.Observed != nil {
		if err := p.Observed.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (o *OperationRecord) validate() error {
	if o == nil {
		return nil
	}
	if err := o.validateProgress(operationStatusOrder(), "operation"); err != nil {
		return err
	}

	// Progress and status have to say the same thing: a pull request recorded
	// against a claim, or a status claiming a pull request without one, would
	// each read as a fact nothing established.
	hasPR := o.PRURL != "" || o.PRNumber != 0
	switch o.Status {
	case OperationClaimed:
		if hasPR {
			return fmt.Errorf("operation is %q and records pull request %d %q; "+
				"a claim is the state before a request is confirmed", o.Status, o.PRNumber, o.PRURL)
		}
	default:
		if o.PRURL == "" || o.PRNumber <= 0 {
			return fmt.Errorf("operation is %q with no pull request recorded", o.Status)
		}
		if !o.Did(StepPullRequest) {
			return fmt.Errorf("operation is %q but does not record the pull request step as completed", o.Status)
		}
	}
	return o.Authorized.validate()
}

// SettledStatuses are the statuses a rollback reaches by settlement rather
// than by its owner doing remote work. Each must have evidence behind it.
func SettledStatuses(status string) []string {
	order := rollbackStatusOrder()
	first := rank(order, RollbackProposed) + 1
	at := rank(order, status)
	if at < first {
		return nil
	}
	return order[first : at+1]
}

// validateEvidence makes the evidence chain a property of the record rather
// than of whoever wrote it. The chain is what distinguishes a rollback
// somebody watched from one somebody asserted, so it has to be complete, in
// order, and consistent with the status it supports.
func (b *RollbackRecord) validateEvidence() error {
	want := SettledStatuses(b.Status)
	if len(b.Evidence) != len(want) {
		return fmt.Errorf("rollback is %q and records %d pieces of evidence; the statuses it has "+
			"settled are %v", b.Status, len(b.Evidence), want)
	}

	var prev SettlementEvidence
	for i, e := range b.Evidence {
		if err := e.validate(); err != nil {
			return fmt.Errorf("rollback evidence %d: %w", i, err)
		}
		if e.Status != want[i] {
			return fmt.Errorf("rollback evidence %d is for %q; the status settled at that point was %q",
				i, e.Status, want[i])
		}
		if e.Revision >= b.Revision {
			return fmt.Errorf("rollback evidence %d was taken at revision %d; the record is at %d, so "+
				"it cannot have been taken against a state that already included it",
				i, e.Revision, b.Revision)
		}
		if i > 0 {
			switch {
			case e.Revision <= prev.Revision:
				return fmt.Errorf("rollback evidence %d was taken at revision %d, not after %d",
					i, e.Revision, prev.Revision)
			case e.TakenAt.Before(prev.TakenAt):
				return fmt.Errorf("rollback evidence %d was taken at %s, before the evidence before it "+
					"at %s", i, e.TakenAt.Format(time.RFC3339Nano), prev.TakenAt.Format(time.RFC3339Nano))
			case e.RecordedAt.Before(prev.RecordedAt):
				return fmt.Errorf("rollback evidence %d was recorded at %s, before the evidence before "+
					"it at %s", i, e.RecordedAt.Format(time.RFC3339Nano),
					prev.RecordedAt.Format(time.RFC3339Nano))
			}
		}

		// The merge is the boundary everything after it is measured from.
		switch e.Status {
		case RollbackMerged:
			if !e.TakenAt.Equal(b.MergedAt) {
				return fmt.Errorf("the merge evidence was taken at %s but the record says the revert "+
					"was observed merged at %s", e.TakenAt.Format(time.RFC3339Nano),
					b.MergedAt.Format(time.RFC3339Nano))
			}
		case RollbackRestored, RollbackComplete:
			if !e.TakenAt.After(b.MergedAt) {
				return fmt.Errorf("the %s evidence was taken at %s, which is not after the revert was "+
					"observed merged at %s, so it observed the workload before the restoration could "+
					"have reached it", e.Status, e.TakenAt.Format(time.RFC3339Nano),
					b.MergedAt.Format(time.RFC3339Nano))
			}
		}
		prev = e
	}
	return nil
}

func (b *RollbackRecord) validate() error {
	if b == nil {
		return nil
	}
	if err := b.validateProgress(rollbackStatusOrder(), "rollback"); err != nil {
		return err
	}

	// Everything from merged onwards rests on a merge observed at a moment,
	// and the record has to carry that moment.
	switch b.Status {
	case RollbackMerged, RollbackRestored, RollbackComplete:
		if b.MergedAt.IsZero() {
			return fmt.Errorf("rollback is %q and records no time the revert was observed merged", b.Status)
		}
	default:
		if !b.MergedAt.IsZero() {
			return fmt.Errorf("rollback is %q and records a merge at %s", b.Status,
				b.MergedAt.Format(time.RFC3339))
		}
	}
	if err := b.validateEvidence(); err != nil {
		return err
	}

	hasPR := b.PRURL != "" || b.PRNumber != 0
	switch b.Status {
	case RollbackClaimed:
		if hasPR {
			return fmt.Errorf("rollback is %q and records pull request %d %q; "+
				"a claim is the state before a request is confirmed", b.Status, b.PRNumber, b.PRURL)
		}
	default:
		if b.PRURL == "" || b.PRNumber <= 0 {
			return fmt.Errorf("rollback is %q with no revert request recorded", b.Status)
		}
		if !b.Did(StepPullRequest) {
			return fmt.Errorf("rollback is %q but does not record the pull request step as completed", b.Status)
		}
	}
	return b.Authorized.validate()
}

// NewRun records a validated plan. The run's id is the plan's own hash, which
// makes a second attempt at the same plan a duplicate rather than a new run.
func NewRun(p *plan.Plan, target TargetRef, pre []ContainerState, now time.Time) (*Run, error) {
	if p == nil {
		return nil, fmt.Errorf("a run needs a validated plan")
	}
	if err := target.Validate(); err != nil {
		return nil, err
	}
	hash, err := p.Hash()
	if err != nil {
		return nil, fmt.Errorf("hash plan: %w", err)
	}
	if p.Target.Kind != target.Kind || p.Target.Namespace != target.Namespace || p.Target.Name != target.Name {
		return nil, fmt.Errorf("the plan targets %s %s/%s but the run was given %s",
			p.Target.Kind, p.Target.Namespace, p.Target.Name, target)
	}

	return &Run{
		SchemaVersion: SchemaVersion,
		ID:            hash,
		Phase:         PhaseRecorded,
		CreatedAt:     now.UTC(),
		UpdatedAt:     now.UTC(),
		Plan:          p,
		PlanHash:      hash,
		Target:        target,
		PreState:      pre,
		History:       []Transition{},
	}, nil
}

// To moves the run to a phase, refusing anything the machine does not allow.
func (r *Run) To(next Phase, at time.Time, note string) error {
	if !known(next) {
		return fmt.Errorf("unknown phase %q", next)
	}
	if !CanTransition(r.Phase, next) {
		return fmt.Errorf("%s cannot become %s", r.Phase, next)
	}
	// Approval is a record, not a phase to be moved into: it has to be there
	// and still cover this exact plan and object before the phase can follow.
	if next == PhaseApproved {
		if err := r.Approval.Covers(r.Plan, r.Target.UID, at); err != nil {
			return fmt.Errorf("cannot approve run %s: %w", r.ID, err)
		}
	}
	r.History = append(r.History, Transition{From: r.Phase, To: next, At: at.UTC(), Note: note})
	r.Phase = next
	r.UpdatedAt = at.UTC()
	return nil
}

// validate is what a record must satisfy to be written, or trusted after
// being read back.
func (r *Run) validate() error {
	switch {
	case r.SchemaVersion != SchemaVersion:
		return fmt.Errorf("state schema version %d is not %d", r.SchemaVersion, SchemaVersion)
	case r.ID == "":
		return fmt.Errorf("run id required")
	case r.Plan == nil:
		return fmt.Errorf("run %s carries no plan", r.ID)
	case !known(r.Phase):
		return fmt.Errorf("run %s is in unknown phase %q", r.ID, r.Phase)
	}
	if err := r.Target.Validate(); err != nil {
		return fmt.Errorf("run %s: %w", r.ID, err)
	}
	if r.Phase != PhaseRecorded && r.Phase != PhaseAbandoned && r.Approval == nil {
		return fmt.Errorf("run %s is in phase %q with no approval", r.ID, r.Phase)
	}

	// The plan must still hash to the id it was filed under, so a record whose
	// plan was edited after the fact is refused.
	hash, err := r.Plan.Hash()
	if err != nil {
		return fmt.Errorf("run %s: hash plan: %w", r.ID, err)
	}
	if hash != r.PlanHash || hash != r.ID {
		return fmt.Errorf("run %s does not match its plan: the plan changed after it was recorded", r.ID)
	}
	if err := r.validateOperation(); err != nil {
		return err
	}
	return r.validateRollback()
}

// validateOperation is where the operation stops being a structure that
// merely decodes and becomes one the rest of Burn may rely on.
//
// Immutability is not validity: the store refuses to alter an authorization,
// which says nothing about whether it was coherent when written or still
// agrees with the run around it. Both are asked here, on every write and
// every read back.
//
// Nothing here looks at a clock. An expired approval still explains what was
// authorized, and reconciling an abandoned operation must not need live
// permission.
func (r *Run) validateOperation() error {
	o := r.Operation
	if o == nil {
		return nil
	}
	if err := o.validate(); err != nil {
		return fmt.Errorf("run %s: %w", r.ID, err)
	}
	auth := o.Authorized

	switch {
	case auth.PlanHash != r.PlanHash:
		return fmt.Errorf("run %s: the operation was authorized for plan %s, not %s",
			r.ID, auth.PlanHash, r.PlanHash)
	case auth.Target != r.Target:
		return fmt.Errorf("run %s: the operation was authorized for %s (uid %s, version %s) "+
			"but the run is about %s (uid %s, version %s)",
			r.ID, auth.Target, auth.Target.UID, auth.Target.ResourceVersion,
			r.Target, r.Target.UID, r.Target.ResourceVersion)
	case r.Approval == nil:
		return fmt.Errorf("run %s holds an operation with no approval", r.ID)
	case r.Approval.OperationDigest == "":
		return fmt.Errorf("run %s holds an operation but the approval is bound to none", r.ID)
	case r.Approval.OperationDigest != auth.Digest:
		return fmt.Errorf("run %s: the approval authorises operation %s but the record holds %s",
			r.ID, r.Approval.OperationDigest, auth.Digest)
	case r.Approval.PlanHash != r.PlanHash:
		return fmt.Errorf("run %s: the approval is for plan %s, not %s",
			r.ID, r.Approval.PlanHash, r.PlanHash)
	case r.Approval.TargetUID != r.Target.UID:
		return fmt.Errorf("run %s: the approval is for object %s, not %s",
			r.ID, r.Approval.TargetUID, r.Target.UID)
	}

	// The container the operation names has to be the one whose pre-change
	// state the run recorded, or a revert would read one container's values
	// while the forward change was written to another.
	switch {
	case len(r.PreState) != 1:
		return fmt.Errorf("run %s holds an operation but recorded %d containers; "+
			"execution is single-container only", r.ID, len(r.PreState))
	case r.PreState[0].Name != auth.Container:
		return fmt.Errorf("run %s: the operation names container %q but the run recorded %q",
			r.ID, auth.Container, r.PreState[0].Name)
	}

	// An operation exists only after approval, and a confirmed dispatch
	// cannot sit at a phase that has not reached the pull request.
	if r.Phase == PhaseRecorded {
		return fmt.Errorf("run %s is %q and holds an operation", r.ID, r.Phase)
	}
	if o.Status != OperationClaimed && (r.Phase == PhaseApproved || r.Phase == PhaseRecorded) {
		return fmt.Errorf("run %s is %q with a %q operation; a confirmed dispatch has moved past approval",
			r.ID, r.Phase, o.Status)
	}
	return nil
}

// validateRollback asks the same questions of the rollback, plus those that
// exist only because it undoes something: that it names the operation it
// reverses, that its approval is not the one that authorised the forward
// change, and that what it puts back is exactly what that operation recorded
// taking away. It looks at no clock either.
func (r *Run) validateRollback() error {
	b := r.Rollback

	// A run reaches rolled_back only through a completed rollback.
	if r.Phase == PhaseRolledBack {
		switch {
		case b == nil:
			return fmt.Errorf("run %s is %q with no rollback record", r.ID, r.Phase)
		case b.Status != RollbackComplete:
			return fmt.Errorf("run %s is %q with a %q rollback; only a completed rollback justifies it",
				r.ID, r.Phase, b.Status)
		}
	}
	if b == nil {
		if r.Phase == PhaseRollingBack {
			return fmt.Errorf("run %s is %q with no rollback record", r.ID, r.Phase)
		}
		return nil
	}
	if err := b.validate(); err != nil {
		return fmt.Errorf("run %s: %w", r.ID, err)
	}

	o := r.Operation
	if o == nil {
		return fmt.Errorf("run %s holds a rollback with no forward operation to undo", r.ID)
	}
	auth, fwd := b.Authorized, o.Authorized

	switch {
	case auth.Forward != fwd.Digest:
		return fmt.Errorf("run %s: the rollback undoes operation %s but the run holds %s",
			r.ID, auth.Forward, fwd.Digest)
	case auth.ForwardClaimID != fwd.ClaimID:
		return fmt.Errorf("run %s: the rollback names forward claim %s but the run holds %s",
			r.ID, auth.ForwardClaimID, fwd.ClaimID)
	case auth.PlanHash != r.PlanHash:
		return fmt.Errorf("run %s: the rollback was authorized for plan %s, not %s",
			r.ID, auth.PlanHash, r.PlanHash)
	case auth.Target != r.Target:
		return fmt.Errorf("run %s: the rollback targets %s (uid %s) but the run is about %s (uid %s)",
			r.ID, auth.Target, auth.Target.UID, r.Target, r.Target.UID)
	case auth.Container != fwd.Container:
		return fmt.Errorf("run %s: the rollback names container %q but the operation changed %q",
			r.ID, auth.Container, fwd.Container)
	case auth.RepoURL != fwd.RepoURL || auth.Base != fwd.Base || auth.Path != fwd.Path:
		return fmt.Errorf("run %s: the rollback writes %s on %s in %s but the operation wrote %s on %s in %s",
			r.ID, auth.Path, auth.Base, auth.RepoURL, fwd.Path, fwd.Base, fwd.RepoURL)
	case auth.Head == fwd.Head:
		return fmt.Errorf("run %s: the rollback proposes from the forward operation's own branch %q",
			r.ID, auth.Head)
	}

	// The second approval, and the fact that it is a second one.
	switch {
	case r.RollbackApproval == nil:
		return fmt.Errorf("run %s holds a rollback with no rollback approval", r.ID)
	case r.RollbackApproval.OperationDigest == "":
		return fmt.Errorf("run %s holds a rollback but its approval is bound to no operation", r.ID)
	case r.RollbackApproval.OperationDigest == fwd.Digest:
		return fmt.Errorf("run %s: the rollback approval is bound to the FORWARD operation; "+
			"an approval to make a change is not an approval to undo it", r.ID)
	case r.RollbackApproval.OperationDigest != auth.Digest:
		return fmt.Errorf("run %s: the rollback approval authorises operation %s but the record holds %s",
			r.ID, r.RollbackApproval.OperationDigest, auth.Digest)
	case r.RollbackApproval.PlanHash != r.PlanHash:
		return fmt.Errorf("run %s: the rollback approval is for plan %s, not %s",
			r.ID, r.RollbackApproval.PlanHash, r.PlanHash)
	case r.RollbackApproval.TargetUID != r.Target.UID:
		return fmt.Errorf("run %s: the rollback approval is for object %s, not %s",
			r.ID, r.RollbackApproval.TargetUID, r.Target.UID)
	}

	// same presence.
	if err := restores(auth.Restore, fwd.Expected); err != nil {
		return fmt.Errorf("run %s: %w", r.ID, err)
	}

	if r.Phase != PhaseRollingBack && r.Phase != PhaseRolledBack && r.Phase != PhaseAbandoned {
		return fmt.Errorf("run %s is %q and holds a rollback; a run carrying one is rolling back, "+
			"rolled back or abandoned", r.ID, r.Phase)
	}
	return nil
}

// restores checks that a rollback's delta is the forward delta reversed: the
// same membership, writing back what the operation recorded was there.
func restores(back, fwd ResourceDelta) error {
	if len(back.Changed) != len(fwd.Changed) {
		return fmt.Errorf("the rollback changes %v but the operation changed %v", back.Changed, fwd.Changed)
	}
	for i := range fwd.Changed {
		if back.Changed[i] != fwd.Changed[i] {
			return fmt.Errorf("the rollback changes %v but the operation changed %v", back.Changed, fwd.Changed)
		}
	}
	for _, f := range []struct {
		name             string
		backFrom, backTo ResourceValue
		fwdFrom, fwdTo   ResourceValue
	}{
		{"cpu", back.CPUFrom, back.CPUTo, fwd.CPUFrom, fwd.CPUTo},
		{"memory", back.MemFrom, back.MemTo, fwd.MemFrom, fwd.MemTo},
	} {
		if !back.Changes(f.name) {
			continue
		}
		if f.backTo != f.fwdFrom {
			return fmt.Errorf("the rollback would write %s for %s but the operation recorded %s there before it",
				f.backTo, f.name, f.fwdFrom)
		}
		if f.backFrom != f.fwdTo {
			return fmt.Errorf("the rollback expects to find %s for %s but the operation wrote %s",
				f.backFrom, f.name, f.fwdTo)
		}
	}
	return nil
}
