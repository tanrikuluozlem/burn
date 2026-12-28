package state

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Store is where runs live between processes: a plan is written in one
// invocation and read in another.
type Store interface {
	// Create records a new run. A run whose id already exists is a
	// duplicate, not an update, and is refused.
	Create(r *Run) error
	Load(id string) (*Run, error)
	// Update reads, applies change, and writes back under a lock, so two
	// processes cannot both move the same run.
	Update(id string, change func(*Run) error) (*Run, error)
	// Claim chooses one execution owner and persists the intent before
	// returning, so a caller may mutate remotely only afterwards.
	Claim(id string, build func(*Run) (AuthorizedOperation, error)) (*Run, error)
	UpdateOwned(id, claimID string, change func(*Run) error) (*Run, error)
	// Observe records a read-only reconciliation's finding without claiming
	// ownership and without touching anything an owner wrote.
	Observe(id string, seen OperationSeen, obs Observation) (*Run, error)

	// ClaimRollback, UpdateRollbackOwned and ObserveRollback are the same three
	// paths for the rollback's record. Separate methods, not a parameter, so a
	// forward claim cannot reach it by passing a flag.
	ClaimRollback(id string, build func(*Run) (AuthorizedRollback, error)) (*Run, error)
	UpdateRollbackOwned(id, claimID string, change func(*Run) error) (*Run, error)
	ObserveRollback(id string, seen OperationSeen, obs Observation) (*Run, error)
	// SettleRollback records one lifecycle fact from read-only evidence. Not an
	// owner write: seen names the record the evidence was taken against, and a
	// record that has moved refuses it.
	SettleRollback(id string, seen OperationSeen, change func(*Run) error) (*Run, error)
	List() ([]string, error)
}

var (
	ErrNotFound = errors.New("run not found")
	// ErrExists is returned when a plan has already been recorded. The id is
	// the plan's hash, so this stops the same change being filed twice.
	ErrExists  = errors.New("run already exists")
	ErrLocked  = errors.New("run is held by another process")
	ErrClaimed = errors.New("operation already claimed")
	// ErrNotOwner is returned when a write is attempted without proving the
	// claim that owns the operation.
	ErrNotOwner = errors.New("not the owner of this operation")
	// ErrImmutable is returned when a write would alter an authorization that
	// has already been recorded.
	ErrImmutable = errors.New("authorized operation is immutable")
	// ErrInvalidTransition is returned when a write moves a run's phase
	// without a legal, recorded transition.
	ErrInvalidTransition = errors.New("illegal lifecycle change")
	// ErrStaleObservation is returned when a reconciliation reports on a
	// record that has since moved on.
	ErrStaleObservation = errors.New("observation is stale")
)

const (
	dirPerm  = 0o700
	filePerm = 0o600
	runFile  = "run.json"
	lockFile = "run.lock"
)

// DirStore keeps one directory per run under a root. Execution safety rests on:
//   - the state root is on a POSIX filesystem where O_EXCL create and rename
//     within one directory are atomic. True of local disks and most network
//     filesystems, not reliably true of some NFS configurations;
//   - all processes that execute runs share one state root. Two roots are two
//     independent sets of claims and neither can see the other;
//   - the root is private to the operator account. Approval authenticity rests
//     on filesystem permissions, not on the record.
type DirStore struct{ root string }

// DefaultRoot is ~/.burn/runs, overridable by the caller.
func DefaultRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return filepath.Join(home, ".burn", "runs"), nil
}

// NewDirStore prepares the root. Permissions are owner-only: a run holds a
// plan and the identity of a production workload.
func NewDirStore(root string) (*DirStore, error) {
	if root == "" {
		return nil, fmt.Errorf("state root required")
	}
	if err := os.MkdirAll(root, dirPerm); err != nil {
		return nil, fmt.Errorf("create state root: %w", err)
	}
	if err := os.Chmod(root, dirPerm); err != nil {
		return nil, fmt.Errorf("secure state root: %w", err)
	}
	return &DirStore{root: root}, nil
}

// runID keeps a caller-supplied id from escaping the root. The id is a hex
// hash in every path Burn takes, but the check does not depend on that.
func (s *DirStore) dir(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("run id required")
	}
	if id != filepath.Base(id) || id == "." || id == ".." {
		return "", fmt.Errorf("run id %q is not a single path element", id)
	}
	return filepath.Join(s.root, id), nil
}

func (s *DirStore) Create(r *Run) error {
	if r == nil {
		return fmt.Errorf("nothing to record")
	}
	if err := r.validate(); err != nil {
		return err
	}
	dir, err := s.dir(r.ID)
	if err != nil {
		return err
	}

	// MkdirAll would succeed on an existing run; Mkdir refuses, which is the
	// duplicate check.
	if err := os.Mkdir(dir, dirPerm); err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("create run directory: %w", err)
		}
		// The directory alone is not a run: an interrupted Create would otherwise be
		// unreachable, duplicate to Create and missing to Load.
		switch _, err := s.read(dir, r.ID); {
		case err == nil:
			return fmt.Errorf("%w: %s", ErrExists, r.ID)
		case !errors.Is(err, ErrNotFound):
			return fmt.Errorf("%w: %s holds an unreadable record: %v", ErrExists, r.ID, err)
		}
	}
	return s.write(dir, r)
}

func (s *DirStore) Load(id string) (*Run, error) {
	dir, err := s.dir(id)
	if err != nil {
		return nil, err
	}
	return s.read(dir, id)
}

// mode is what a change may do; slot is which of a run's two external
// operations it may do it to. A forward owner is not a rollback owner.
type mode int

const (
	modeGeneric mode = iota
	modeClaim
	modeOwner
	modeObserver
	// modeSettle may move the status forward along the rollback order and record
	// the evidence behind it; it may not touch a commit, pull request, completed
	// step or observation.
	modeSettle
)

type slot int

const (
	slotForward slot = iota
	slotRollback
)

type writer struct {
	mode mode
	slot slot
}

func (w writer) String() string {
	what := "the operation"
	if w.slot == slotRollback {
		what = "the rollback"
	}
	switch w.mode {
	case modeClaim:
		return "a claim of " + what
	case modeOwner:
		return "an owner write to " + what
	case modeObserver:
		return "an observation of " + what
	case modeSettle:
		return "a settlement of " + what
	}
	return "a generic update"
}

// Update is the generic write. A callback may change a run's mutable parts; it
// may not create or alter an operation or rollback, touch progress or an
// observation, rewrite history, or assign the phase. Checked here, not trusted
// to callers.
func (s *DirStore) Update(id string, change func(*Run) error) (*Run, error) {
	return s.apply(id, writer{modeGeneric, slotForward}, change)
}

// recordSnap is one external operation as it stood when the callback was
// handed the run.
type recordSnap struct {
	present  bool
	auth     string
	progress string
	observed string
	was      Progress
}

func snapRecord(auth string, p *Progress) recordSnap {
	if p == nil {
		return recordSnap{}
	}
	snap := recordSnap{present: true, auth: auth, progress: p.ProgressFingerprint(),
		observed: p.ObservedFingerprint(), was: *p}
	snap.was.Completed = append([]string(nil), p.Completed...)
	return snap
}

// before is the record as handed to the callback; the comparisons afterwards
// make the invariants properties of the store, not of the caller.
type before struct {
	phase    Phase
	history  []Transition
	target   TargetRef
	id       string
	planHash string

	// The discovery evidence forward execution is gated on. It is fixed when
	// the run is recorded, for the same reason the target is: a later caller
	// must not be able to make a run dispatchable by rewriting what the
	// investigation saw.
	ownership string
	preState  string

	approval         string
	rollbackApproval string

	fwd  recordSnap
	back recordSnap
	// settlement covers the rollback's lifecycle evidence, which neither
	// fingerprint does. evidence and mergedAt are kept whole so the chain can be
	// checked as append-only, not merely as changed.
	settlement string
	evidence   []SettlementEvidence
	mergedAt   time.Time
}

func snapshot(r *Run) before {
	b := before{
		phase:            r.Phase,
		history:          append([]Transition(nil), r.History...),
		target:           r.Target,
		id:               r.ID,
		planHash:         r.PlanHash,
		ownership:        fingerprintOf(r.Ownership),
		preState:         fingerprintOf(r.PreState),
		approval:         fingerprintOf(r.Approval),
		rollbackApproval: fingerprintOf(r.RollbackApproval),
	}
	if r.Operation != nil {
		b.fwd = snapRecord(r.Operation.Authorized.fingerprint(), &r.Operation.Progress)
	}
	if r.Rollback != nil {
		b.back = snapRecord(r.Rollback.Authorized.fingerprint(), &r.Rollback.Progress)
		b.settlement = r.Rollback.SettlementFingerprint()
		b.evidence = append([]SettlementEvidence(nil), r.Rollback.Evidence...)
		b.mergedAt = r.Rollback.MergedAt
	}
	return b
}

func fingerprintOf(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unmarshalable"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// check refuses the changes a callback is not allowed to make.
func (b before) check(r *Run, id string, w writer) error {
	switch {
	case r.ID != b.id:
		return fmt.Errorf("%w: run %s: a run's identity cannot be changed", ErrImmutable, id)
	case r.PlanHash != b.planHash:
		return fmt.Errorf("%w: run %s: a run's plan hash cannot be changed", ErrImmutable, id)
	case r.Target != b.target:
		return fmt.Errorf("%w: run %s: the target is fixed when the run is recorded", ErrImmutable, id)
	case fingerprintOf(r.Ownership) != b.ownership:
		return fmt.Errorf("%w: run %s: what the cluster said managed the workload is fixed when the "+
			"run is recorded", ErrImmutable, id)
	case fingerprintOf(r.PreState) != b.preState:
		return fmt.Errorf("%w: run %s: the pre-change state is fixed when the run is recorded",
			ErrImmutable, id)
	}

	// Execution identity is an approval plus its bound operation: letting the
	// approval move would let a second approval adopt the first one's work.
	if b.fwd.present && fingerprintOf(r.Approval) != b.approval {
		return fmt.Errorf("%w: run %s: the approval is fixed once an operation is claimed", ErrImmutable, id)
	}
	if b.back.present && fingerprintOf(r.RollbackApproval) != b.rollbackApproval {
		return fmt.Errorf("%w: run %s: the rollback approval is fixed once a rollback is claimed",
			ErrImmutable, id)
	}

	var fwdNow, backNow *Progress
	var fwdAuth, backAuth string
	if r.Operation != nil {
		fwdNow, fwdAuth = &r.Operation.Progress, r.Operation.Authorized.fingerprint()
	}
	if r.Rollback != nil {
		backNow, backAuth = &r.Rollback.Progress, r.Rollback.Authorized.fingerprint()
	}

	if err := b.checkRecord(id, w, slotForward, b.fwd, fwdNow, fwdAuth,
		"the authorized operation", "operation", operationStatusOrder()); err != nil {
		return err
	}
	if err := b.checkRecord(id, w, slotRollback, b.back, backNow, backAuth,
		"the authorized rollback", "rollback", rollbackStatusOrder()); err != nil {
		return err
	}
	if b.back.present && r.Rollback.SettlementFingerprint() != b.settlement {
		if w.mode != modeSettle || w.slot != slotRollback {
			return fmt.Errorf("%w: run %s: %s cannot change what the rollback's lifecycle rests on",
				ErrNotOwner, id, w)
		}
		if err := b.checkSettlement(r.Rollback, id); err != nil {
			return err
		}
	}
	return b.checkProgress(r, id)
}

// checkRecord is the permission boundary for one of the two records. The
// authorization fingerprint protects what was authorized and says nothing about
// what happened, so the mutable half is protected too: a record saying a pull
// request was opened is acted on whether or not one was.
func (b before) checkRecord(id string, w writer, this slot, was recordSnap,
	now *Progress, auth, authWhat, what string, order []string) error {

	switch {
	case was.present && now == nil:
		return fmt.Errorf("%w: run %s: %s cannot be removed", ErrImmutable, id, authWhat)
	case was.present && auth != was.auth:
		return fmt.Errorf("%w: run %s: %s cannot be altered once claimed", ErrImmutable, id, authWhat)
	case !was.present && now != nil && !(w.mode == modeClaim && w.slot == this):
		return fmt.Errorf("%w: run %s: %s is created only by its own claim path, "+
			"which checks eligibility and persists ownership atomically", ErrImmutable, id, authWhat)
	}
	if !was.present || now == nil {
		return nil
	}

	progressMoved := now.ProgressFingerprint() != was.progress
	observedMoved := now.ObservedFingerprint() != was.observed
	mine := w.slot == this

	switch {
	case w.mode == modeClaim && mine:
		// A record already existed, so this is not a claim. Claim refuses that
		// case before the callback runs; this is the backstop.
		return fmt.Errorf("%w: run %s already holds a %s", ErrClaimed, id, what)

	case !mine || w.mode == modeGeneric:
		// Either a generic update, which has no business with an external operation, or
		// one record's owner reaching into the other's — indistinguishable on disk
		// afterwards.
		if progressMoved {
			return fmt.Errorf("%w: run %s: %s cannot change the %s's progress; "+
				"only its own owner records what it did", ErrNotOwner, id, w, what)
		}
		if observedMoved {
			return fmt.Errorf("%w: run %s: %s cannot change the %s's observation",
				ErrNotOwner, id, w, what)
		}
		return nil

	case w.mode == modeObserver:
		if progressMoved {
			return fmt.Errorf("%w: run %s: %s cannot change the %s's progress",
				ErrNotOwner, id, w, what)
		}
		return nil

	case w.mode == modeSettle:
		if observedMoved {
			return fmt.Errorf("%w: run %s: %s cannot change the %s's observation",
				ErrNotOwner, id, w, what)
		}
		return settledProgress(was.was, now, order, id, what)

	case w.mode == modeOwner:
		if observedMoved {
			return fmt.Errorf("%w: run %s: %s cannot change the %s's observation; "+
				"what a reconciliation saw is not the owner's to edit", ErrNotOwner, id, w, what)
		}
		return ownerProgress(was.was, now, order, id, what)
	}
	return nil
}

// checkSettlement keeps the evidence chain append-only and the merge moment
// written once. RollbackRecord.validate checks the chain is coherent; this
// checks how it got that way. A settlement that rewrote, dropped or moved an
// entry could leave a chain that validates and describes what never happened.
func (b before) checkSettlement(now *RollbackRecord, id string) error {
	prior := b.evidence
	switch {
	case len(now.Evidence) != len(prior)+1:
		return fmt.Errorf("%w: run %s: a settlement records exactly one piece of evidence; this one "+
			"took the record from %d to %d", ErrInvalidTransition, id, len(prior), len(now.Evidence))
	case now.Evidence[len(prior)].Status != now.Status:
		return fmt.Errorf("%w: run %s: the settlement reached %q and recorded evidence for %q",
			ErrInvalidTransition, id, now.Status, now.Evidence[len(prior)].Status)
	case now.Evidence[len(prior)].Revision != b.back.was.Revision:
		return fmt.Errorf("%w: run %s: the evidence says it was taken at revision %d; the record it "+
			"was taken against was at %d", ErrStaleObservation, id,
			now.Evidence[len(prior)].Revision, b.back.was.Revision)
	}
	for i := range prior {
		if now.Evidence[i] != prior[i] {
			return fmt.Errorf("%w: run %s: settlement evidence %d was rewritten; the chain is "+
				"append-only", ErrImmutable, id, i)
		}
	}

	// The merge moment is established once, from the observation that saw it.
	switch {
	case b.mergedAt.IsZero() && now.Status != RollbackMerged && !now.MergedAt.IsZero():
		return fmt.Errorf("%w: run %s: the merge moment is set by settling the merge, not by settling "+
			"%q", ErrImmutable, id, now.Status)
	case !b.mergedAt.IsZero() && !now.MergedAt.Equal(b.mergedAt):
		return fmt.Errorf("%w: run %s: the revert was observed merged at %s and that cannot be "+
			"rewritten to %s", ErrImmutable, id, b.mergedAt.Format(time.RFC3339Nano),
			now.MergedAt.Format(time.RFC3339Nano))
	}
	return nil
}

// settledProgress is what a settlement may change: the status, forwards only.
// What an owner wrote about its remote work is untouchable.
func settledProgress(was Progress, now *Progress, order []string, id, what string) error {
	switch {
	case !now.StartedAt.Equal(was.StartedAt):
		return fmt.Errorf("%w: run %s: a %s's start time is fixed when it is claimed",
			ErrImmutable, id, what)
	case rank(order, now.Status) <= rank(order, was.Status):
		return fmt.Errorf("%w: run %s: settling moves a %s forward; %q does not follow %q",
			ErrInvalidTransition, id, what, now.Status, was.Status)
	case rank(order, now.Status) > rank(order, was.Status)+1:
		return fmt.Errorf("%w: run %s: settling a %s advances one status at a time; %q does not "+
			"immediately follow %q", ErrInvalidTransition, id, what, now.Status, was.Status)
	}

	frozen := was
	frozen.Status = now.Status
	frozen.Revision = now.Revision
	if frozen.ProgressFingerprint() != now.ProgressFingerprint() {
		return fmt.Errorf("%w: run %s: %s may change the status and nothing else about what the owner "+
			"did", ErrNotOwner, id, "a settlement of "+what)
	}
	return nil
}

// ownerProgress keeps an owner's record monotonic: a completed step cannot be
// unrecorded or reordered, a status cannot move backwards, and a remote-given
// identity cannot be replaced. Recovery reads this record as fact.
func ownerProgress(was Progress, now *Progress, order []string, id, what string) error {
	if !now.StartedAt.Equal(was.StartedAt) {
		return fmt.Errorf("%w: run %s: a %s's start time is fixed when it is claimed",
			ErrImmutable, id, what)
	}
	if rank(order, now.Status) < rank(order, was.Status) {
		return fmt.Errorf("%w: run %s: a %s cannot go from %q back to %q",
			ErrInvalidTransition, id, what, was.Status, now.Status)
	}
	if len(now.Completed) < len(was.Completed) {
		return fmt.Errorf("%w: run %s: a completed remote step cannot be unrecorded (%v -> %v)",
			ErrInvalidTransition, id, was.Completed, now.Completed)
	}
	for i, step := range was.Completed {
		if now.Completed[i] != step {
			return fmt.Errorf("%w: run %s: completed step %d was %q and is now %q",
				ErrInvalidTransition, id, i, step, now.Completed[i])
		}
	}
	if was.CommitSHA != "" && now.CommitSHA != was.CommitSHA {
		return fmt.Errorf("%w: run %s: the commit is already %s and cannot be replaced by %q",
			ErrImmutable, id, was.CommitSHA, now.CommitSHA)
	}
	if was.PRURL != "" && now.PRURL != was.PRURL {
		return fmt.Errorf("%w: run %s: the pull request is already %s and cannot be replaced by %q",
			ErrImmutable, id, was.PRURL, now.PRURL)
	}
	if was.PRNumber != 0 && now.PRNumber != was.PRNumber {
		return fmt.Errorf("%w: run %s: the pull request number is already %d and cannot be replaced by %d",
			ErrImmutable, id, was.PRNumber, now.PRNumber)
	}
	return nil
}

// checkProgress keeps the phase and history consistent. Assigning r.Phase or
// editing History directly is refused; Run.To is the only way forward.
func (b before) checkProgress(r *Run, id string) error {
	if len(r.History) < len(b.history) {
		return fmt.Errorf("%w: run %s: history cannot be shortened", ErrInvalidTransition, id)
	}
	for i, was := range b.history {
		if r.History[i] != was {
			return fmt.Errorf("%w: run %s: transition %d was rewritten", ErrInvalidTransition, id, i)
		}
	}
	added := r.History[len(b.history):]
	if len(added) == 0 && r.Phase == b.phase {
		return nil
	}
	if len(added) == 0 {
		return fmt.Errorf("%w: run %s moved from %q to %q with no transition recorded; "+
			"a phase is changed by Run.To, not by assignment", ErrInvalidTransition, id, b.phase, r.Phase)
	}
	cur := b.phase
	for _, t := range added {
		if t.From != cur {
			return fmt.Errorf("%w: run %s: a transition from %q was recorded while the run was %q",
				ErrInvalidTransition, id, t.From, cur)
		}
		if !CanTransition(t.From, t.To) {
			return fmt.Errorf("%w: run %s: %s cannot become %s", ErrInvalidTransition, id, t.From, t.To)
		}
		cur = t.To
	}
	if cur != r.Phase {
		return fmt.Errorf("%w: run %s is %q but its transitions end at %q",
			ErrInvalidTransition, id, r.Phase, cur)
	}
	return nil
}

func (s *DirStore) apply(id string, w writer, change func(*Run) error) (*Run, error) {
	dir, err := s.dir(id)
	if err != nil {
		return nil, err
	}

	release, err := s.lock(dir, id)
	if err != nil {
		return nil, err
	}
	defer release()

	r, err := s.read(dir, id)
	if err != nil {
		return nil, err
	}
	was := snapshot(r)

	if err := change(r); err != nil {
		return nil, err
	}
	if err := was.check(r, id, w); err != nil {
		return nil, err
	}
	// Only the store sets the revision: a caller that bumped it could make a stale
	// observation look current.
	if w.mode == modeOwner || w.mode == modeSettle {
		var snap recordSnap
		var now *Progress
		switch {
		case w.slot == slotForward && r.Operation != nil:
			snap, now = was.fwd, &r.Operation.Progress
		case w.slot == slotRollback && r.Rollback != nil:
			snap, now = was.back, &r.Rollback.Progress
		}
		if now != nil && now.ProgressFingerprint() != snap.progress {
			now.Revision = snap.was.Revision + 1
		}
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	if err := s.write(dir, r); err != nil {
		return nil, err
	}
	return r, nil
}

// Claim chooses one execution owner and persists the intent before returning.
// It is the only way an operation comes into existence.
//
// Check-and-claim runs under the same O_EXCL lock Update uses, so two processes
// cannot both win and the record is on disk before Claim returns. The caller
// mutates remotely only afterwards, and proves ownership on every later write.
//
// Ownership is never transferred on a timer: a run whose owner died stays
// claimed until an operator reconciles it.
func (s *DirStore) Claim(id string, build func(*Run) (AuthorizedOperation, error)) (*Run, error) {
	return s.apply(id, writer{modeClaim, slotForward}, func(r *Run) error {
		if r.Operation != nil {
			return fmt.Errorf("%w: run %s was already claimed by %s at %s (status %q)",
				ErrClaimed, id, r.Operation.Authorized.ClaimID,
				r.Operation.Authorized.ClaimedAt.Format(time.RFC3339), r.Operation.Status)
		}
		authorized, err := build(r)
		if err != nil {
			return err
		}
		if authorized.ClaimID == "" {
			return fmt.Errorf("a claim needs an identity")
		}
		r.Operation = &OperationRecord{
			Authorized: authorized,
			Status:     OperationClaimed,
			StartedAt:  authorized.ClaimedAt,
			Revision:   1,
		}
		return nil
	})
}

// Observe records what a read-only reconciliation established.
//
// It is not UpdateOwned with the claim read back off disk: a persisted ClaimID
// is an identifier, not a secret, so using it as ownership would let an observer
// write as the owner.
//
// What it may change is fixed here, not passed as a callback: the finding and
// nothing else. An observation of a record that has moved is refused.
func (s *DirStore) Observe(id string, seen OperationSeen, obs Observation) (*Run, error) {
	return s.observe(id, writer{modeObserver, slotForward}, seen, obs, "operation",
		func(r *Run) (*Progress, string) {
			if r.Operation == nil {
				return nil, ""
			}
			return &r.Operation.Progress, r.Operation.Authorized.ClaimID
		})
}

// observe is the one implementation both observation paths use. Which record
// it reaches is fixed by the caller, not by anything the observer passes.
func (s *DirStore) observe(id string, w writer, seen OperationSeen, obs Observation, what string,
	find func(*Run) (*Progress, string)) (*Run, error) {

	if err := obs.validate(); err != nil {
		return nil, err
	}
	if seen.ClaimID == "" {
		return nil, fmt.Errorf("%w: an observation must name the %s it observed", ErrStaleObservation, what)
	}
	if seen.Revision < 1 {
		return nil, fmt.Errorf("%w: an observation must name the revision it was taken against",
			ErrStaleObservation)
	}
	return s.apply(id, w, func(r *Run) error {
		p, claimID := find(r)
		switch {
		case p == nil:
			return fmt.Errorf("%w: run %s holds no %s to observe", ErrNotFound, id, what)
		case claimID != seen.ClaimID:
			return fmt.Errorf("%w: run %s holds %s %s; the observation is of %s",
				ErrStaleObservation, id, what, claimID, seen.ClaimID)
		case p.Status != seen.Status:
			return fmt.Errorf("%w: the %s was %q when it was observed and is %q now",
				ErrStaleObservation, what, seen.Status, p.Status)
		case p.Revision != seen.Revision:
			// Progress moves within a status, so a branch or commit recorded between the
			// observation and its write is invisible to the status alone.
			return fmt.Errorf("%w: the %s was at revision %d when it was observed and is at %d now",
				ErrStaleObservation, what, seen.Revision, p.Revision)
		case p.Observed != nil && !obs.TakenAt.After(p.Observed.TakenAt):
			return fmt.Errorf("%w: run %s already holds an observation taken at %s, which is not older "+
				"than this one, taken at %s", ErrStaleObservation, id,
				p.Observed.TakenAt.Format(time.RFC3339Nano), obs.TakenAt.Format(time.RFC3339Nano))
		}
		recorded := obs
		recorded.TakenAt = obs.TakenAt.UTC()
		recorded.At = obs.At.UTC()
		p.Observed = &recorded
		return nil
	})
}

// UpdateOwned applies a change only for the proven owner, so a stalled owner
// cannot overwrite a record that has moved on.
func (s *DirStore) UpdateOwned(id, claimID string, change func(*Run) error) (*Run, error) {
	return s.apply(id, writer{modeOwner, slotForward}, func(r *Run) error {
		if r.Operation == nil {
			return fmt.Errorf("%w: run %s holds no operation to own", ErrNotOwner, id)
		}
		if !r.Operation.OwnedBy(claimID) {
			return fmt.Errorf("%w: run %s is held by claim %s", ErrNotOwner, id, r.Operation.Authorized.ClaimID)
		}
		return change(r)
	})
}

// ClaimRollback chooses one owner for a run's rollback, as Claim does for the
// forward operation. A rollback is attempted once, and the forward claim
// confers nothing here.
func (s *DirStore) ClaimRollback(id string, build func(*Run) (AuthorizedRollback, error)) (*Run, error) {
	return s.apply(id, writer{modeClaim, slotRollback}, func(r *Run) error {
		if r.Operation == nil {
			return fmt.Errorf("%w: run %s has no operation to roll back", ErrNotFound, id)
		}
		if r.Rollback != nil {
			return fmt.Errorf("%w: run %s was already rolled back by %s at %s (status %q)",
				ErrClaimed, id, r.Rollback.Authorized.ClaimID,
				r.Rollback.Authorized.ClaimedAt.Format(time.RFC3339), r.Rollback.Status)
		}
		authorized, err := build(r)
		if err != nil {
			return err
		}
		if authorized.ClaimID == "" {
			return fmt.Errorf("a claim needs an identity")
		}
		r.Rollback = &RollbackRecord{
			Authorized: authorized,
			Progress: Progress{
				Status:    RollbackClaimed,
				StartedAt: authorized.ClaimedAt,
				Revision:  1,
			},
		}
		// A run is rolling back from the claim, not from the request: the claim is when
		// a remote mutation may be in flight.
		return r.To(PhaseRollingBack, authorized.ClaimedAt, "rollback claimed by "+authorized.ClaimID)
	})
}

// UpdateRollbackOwned applies a change only for the proven owner of the
// rollback. The forward operation's claim does not satisfy it.
func (s *DirStore) UpdateRollbackOwned(id, claimID string, change func(*Run) error) (*Run, error) {
	return s.apply(id, writer{modeOwner, slotRollback}, func(r *Run) error {
		if r.Rollback == nil {
			return fmt.Errorf("%w: run %s holds no rollback to own", ErrNotOwner, id)
		}
		if !r.Rollback.OwnedBy(claimID) {
			return fmt.Errorf("%w: run %s's rollback is held by claim %s",
				ErrNotOwner, id, r.Rollback.Authorized.ClaimID)
		}
		return change(r)
	})
}

// ObserveRollback is Observe's counterpart for the rollback, with the same
// rules.
func (s *DirStore) ObserveRollback(id string, seen OperationSeen, obs Observation) (*Run, error) {
	return s.observe(id, writer{modeObserver, slotRollback}, seen, obs, "rollback",
		func(r *Run) (*Progress, string) {
			if r.Rollback == nil {
				return nil, ""
			}
			return &r.Rollback.Progress, r.Rollback.Authorized.ClaimID
		})
}

// SettleRollback records one lifecycle fact about a rollback.
//
// It is not an owner write: settling happens after the owning attempt, so
// treating it as one would mean reading the claim off the record and presenting
// it as authority.
//
// seen carries the claim, status and revision the evidence was read at; all
// three are re-checked inside the lock.
func (s *DirStore) SettleRollback(id string, seen OperationSeen, change func(*Run) error) (*Run, error) {
	if seen.ClaimID == "" {
		return nil, fmt.Errorf("%w: a settlement must name the rollback it was taken against",
			ErrStaleObservation)
	}
	if seen.Revision < 1 {
		return nil, fmt.Errorf("%w: a settlement must name the revision it was taken against",
			ErrStaleObservation)
	}
	return s.apply(id, writer{modeSettle, slotRollback}, func(r *Run) error {
		b := r.Rollback
		switch {
		case b == nil:
			return fmt.Errorf("%w: run %s holds no rollback to settle", ErrNotFound, id)
		case b.Authorized.ClaimID != seen.ClaimID:
			return fmt.Errorf("%w: run %s holds rollback %s; the settlement is of %s",
				ErrStaleObservation, id, b.Authorized.ClaimID, seen.ClaimID)
		case b.Status != seen.Status:
			return fmt.Errorf("%w: the rollback was %q when the evidence was read and is %q now",
				ErrStaleObservation, seen.Status, b.Status)
		case b.Revision != seen.Revision:
			return fmt.Errorf("%w: the rollback was at revision %d when the evidence was read and is "+
				"at %d now", ErrStaleObservation, seen.Revision, b.Revision)
		}
		return change(r)
	})
}

// NewClaimID identifies one execution attempt. It is not a fence: the fence is
// the lock plus the compare-and-set in Claim and UpdateOwned.
func NewClaimID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate claim id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *DirStore) List() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read state root: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}

// lock takes exclusive ownership of one run. O_EXCL is the whole mechanism:
// atomic on every filesystem Burn runs on, and needing no daemon.
func (s *DirStore) lock(dir, id string) (func(), error) {
	path := filepath.Join(dir, lockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
	if err != nil {
		if os.IsExist(err) {
			// Burn has no liveness signal for the holder, so a lock left by a killed
			// process must be removed by hand.
			held, _ := os.ReadFile(path)
			return nil, fmt.Errorf("%w: %s (held by %s; remove %s by hand if that process is gone)",
				ErrLocked, id, strings.TrimSpace(string(held)), path)
		}
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("lock run: %w", err)
	}
	fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	f.Close()

	return func() { os.Remove(path) }, nil
}

// write replaces the record atomically. The temporary file is created in the
// run's own directory so the rename stays on one filesystem, which is what
// leaves the previous record intact after a crash mid-write.
func (s *DirStore) write(dir string, r *Run) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode run: %w", err)
	}

	tmp, err := os.CreateTemp(dir, runFile+".*")
	if err != nil {
		return fmt.Errorf("create temporary record: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)

	if err := tmp.Chmod(filePerm); err != nil {
		tmp.Close()
		return fmt.Errorf("secure temporary record: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary record: %w", err)
	}
	// Durability before visibility: a rename that outran the data would make
	// a crash look like a complete record.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("flush temporary record: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary record: %w", err)
	}
	if err := os.Rename(name, filepath.Join(dir, runFile)); err != nil {
		return fmt.Errorf("replace record: %w", err)
	}

	// Rename is atomic for a reader but not durable, so the directory is flushed
	// too. The guarantee is old record or new, not that the new one survives: if
	// the device does not honour the flush, a crash can leave the previous record.
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open run directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("flush run directory: %w", err)
	}
	return nil
}

func (s *DirStore) read(dir, id string) (*Run, error) {
	data, err := os.ReadFile(filepath.Join(dir, runFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("read run: %w", err)
	}

	// The schema version is read first, so a record written by a newer Burn
	// is refused rather than decoded into a shape that happens to fit.
	var probe struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("run %s is not readable: %w", id, err)
	}
	if probe.SchemaVersion != SchemaVersion {
		// Refused and left in place. Burn never migrates, reinterprets or deletes an
		// execution record: filling in what an older one omits would invent evidence
		// about a production change.
		return nil, fmt.Errorf("run %s was written at state schema %d and this build reads %d; "+
			"the record is left unchanged on disk, not migrated",
			id, probe.SchemaVersion, SchemaVersion)
	}

	var r Run
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode run %s: %w", id, err)
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	if r.Baseline != nil {
		if err := r.Baseline.validate(); err != nil {
			return nil, fmt.Errorf("run %s: %w", id, err)
		}
	}
	return &r, nil
}
