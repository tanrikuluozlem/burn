package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newStore(t *testing.T) *DirStore {
	t.Helper()
	s, err := NewDirStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewDirStore: %v", err)
	}
	return s
}

func TestStoreRoundTrip(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := s.Load(r.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.ID != r.ID || got.Phase != PhaseRecorded {
		t.Errorf("loaded %s in phase %q", got.ID, got.Phase)
	}
	if !got.Target.SameObject(r.Target) || got.Target.ResourceVersion != r.Target.ResourceVersion {
		t.Errorf("identity did not survive the round trip: %+v", got.Target)
	}
	if len(got.PreState) != 1 || got.PreState[0].CPURequest != 2000 {
		t.Errorf("pre-change state did not survive: %+v", got.PreState)
	}

	ids, err := s.List()
	if err != nil || len(ids) != 1 || ids[0] != r.ID {
		t.Errorf("List() = %v, %v", ids, err)
	}
}

func TestStoreRefusesDuplicateRuns(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	again, err := NewRun(syntheticPlan(), syntheticTarget(), syntheticPreState(), at())
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != r.ID {
		t.Fatalf("the same plan produced a different id: %s vs %s", again.ID, r.ID)
	}
	err = s.Create(again)
	if !errors.Is(err, ErrExists) {
		t.Errorf("Create of a duplicate = %v, want ErrExists", err)
	}

	// The first record is untouched by the refused second attempt.
	loaded, err := s.Load(r.ID)
	if err != nil || loaded.Phase != PhaseRecorded {
		t.Errorf("the original record changed: %+v, %v", loaded, err)
	}
}

func TestStoreUpdateAppliesUnderALock(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	updated, err := s.Update(r.ID, func(run *Run) error {
		grantApproval(t, run)
		return run.To(PhaseApproved, at(), "by hand")
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Phase != PhaseApproved {
		t.Errorf("phase = %q", updated.Phase)
	}

	reloaded, err := s.Load(r.ID)
	if err != nil || reloaded.Phase != PhaseApproved || len(reloaded.History) != 1 {
		t.Errorf("the move was not persisted: %+v, %v", reloaded, err)
	}

	// A change that returns an error leaves the record alone.
	if _, err := s.Update(r.ID, func(run *Run) error {
		run.Phase = PhaseDeployed
		return errors.New("changed my mind")
	}); err == nil {
		t.Error("a failing change was committed")
	}
	after, _ := s.Load(r.ID)
	if after.Phase != PhaseApproved {
		t.Errorf("a failed update changed the record to %q", after.Phase)
	}

	// An illegal move is refused and persists nothing.
	if _, err := s.Update(r.ID, func(run *Run) error {
		return run.To(PhaseEstimated, at(), "")
	}); err == nil {
		t.Error("an illegal move was committed")
	}
	final, _ := s.Load(r.ID)
	if final.Phase != PhaseApproved {
		t.Errorf("an illegal move changed the record to %q", final.Phase)
	}
}

func TestStoreBlocksConcurrentUpdatesOfOneRun(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var inner error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, inner = s.Update(r.ID, func(run *Run) error {
			close(entered)
			<-release
			grantApproval(t, run)
			return run.To(PhaseApproved, at(), "")
		})
	}()

	<-entered
	if _, err := s.Update(r.ID, func(*Run) error { return nil }); !errors.Is(err, ErrLocked) {
		t.Errorf("the second update = %v, want ErrLocked", err)
	}
	close(release)
	wg.Wait()
	if inner != nil {
		t.Fatalf("the holding update failed: %v", inner)
	}

	// The lock is released, so a later update succeeds.
	if _, err := s.Update(r.ID, func(*Run) error { return nil }); err != nil {
		t.Errorf("the lock was not released: %v", err)
	}
}

func TestInterruptedWriteLeavesThePreviousRecordReadable(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.root, r.ID)

	// A crash between creating the temporary file and renaming it leaves that
	// file behind. The record itself must be untouched.
	tmp, err := os.CreateTemp(dir, runFile+".*")
	if err != nil {
		t.Fatal(err)
	}
	tmp.WriteString("{ truncated")
	tmp.Close()

	loaded, err := s.Load(r.ID)
	if err != nil {
		t.Fatalf("the record became unreadable after an abandoned write: %v", err)
	}
	if loaded.Phase != PhaseRecorded {
		t.Errorf("phase = %q", loaded.Phase)
	}
}

func TestStoreRefusesAnUnknownSchemaVersion(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.root, r.ID, runFile)

	var doc map[string]json.RawMessage
	raw, _ := os.ReadFile(path)
	json.Unmarshal(raw, &doc)
	doc["schema_version"] = json.RawMessage("99")
	rewritten, _ := json.Marshal(doc)
	os.WriteFile(path, rewritten, filePerm)

	_, err := s.Load(r.ID)
	if err == nil || !strings.Contains(err.Error(), "schema") {
		t.Errorf("Load of a future record = %v, want a schema refusal", err)
	}
}

func TestStoreRefusesACorruptRecord(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.root, r.ID, runFile), []byte("{ truncated"), filePerm)
	if _, err := s.Load(r.ID); err == nil {
		t.Error("a corrupt record was accepted")
	}
}

func TestStoreReportsAMissingRun(t *testing.T) {
	s := newStore(t)
	if _, err := s.Load("0123456789abcdef"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load of an absent run = %v, want ErrNotFound", err)
	}
	if _, err := s.Update("0123456789abcdef", func(*Run) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of an absent run = %v, want ErrNotFound", err)
	}
}

func TestStorePermissionsAreOwnerOnly(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]os.FileMode{
		s.root:                               dirPerm,
		filepath.Join(s.root, r.ID):          dirPerm,
		filepath.Join(s.root, r.ID, runFile): filePerm,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
	}
}

func TestStoreRefusesIdsThatEscapeTheRoot(t *testing.T) {
	s := newStore(t)
	for _, id := range []string{"../escape", "a/b", ".", "..", ""} {
		if _, err := s.Load(id); err == nil || errors.Is(err, ErrNotFound) {
			if err == nil {
				t.Errorf("id %q was accepted", id)
			}
		}
		if _, err := s.dir(id); err == nil {
			t.Errorf("id %q resolved to a directory", id)
		}
	}
}

func TestCreateFinishesAnInterruptedCreate(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)

	// The crash: the directory exists, the record does not.
	if err := os.Mkdir(filepath.Join(s.root, r.ID), dirPerm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load of an unfinished run = %v, want ErrNotFound", err)
	}

	if err := s.Create(r); err != nil {
		t.Fatalf("Create did not finish the interrupted run: %v", err)
	}
	back, err := s.Load(r.ID)
	if err != nil || back.Phase != PhaseRecorded {
		t.Fatalf("the finished run does not read back: %+v, %v", back, err)
	}

	// Now it is a real record, so a second attempt is a duplicate again.
	if err := s.Create(r); !errors.Is(err, ErrExists) {
		t.Errorf("Create of a complete run = %v, want ErrExists", err)
	}
}

func TestCreateRefusesToOverwriteAnUnreadableRecord(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.root, r.ID, runFile), []byte("{ truncated"), filePerm)

	if err := s.Create(r); !errors.Is(err, ErrExists) {
		t.Errorf("Create over a corrupt record = %v, want ErrExists", err)
	}
	raw, _ := os.ReadFile(filepath.Join(s.root, r.ID, runFile))
	if string(raw) != "{ truncated" {
		t.Error("the corrupt record was overwritten")
	}
}

func TestLockErrorNamesItsHolder(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.root, r.ID)
	release, err := s.lock(dir, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, err = s.Update(r.ID, func(*Run) error { return nil })
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Update = %v, want ErrLocked", err)
	}
	for _, want := range []string{"held by", "by hand", lockFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("lock error %q does not mention %q", err, want)
		}
	}
}

// Real sha-256 values: the store validates the format of the identities it
// records.
const (
	syntheticPatchSHA   = "444c2e71f0542f2d1d932ffe45d9e1622cb7a8186c475d82b59dae240fc08d0b"
	syntheticContentSHA = "7879b91b74835447cac95069f93e67b1705052d13ccba8c6c193622d919bea29"
)

func syntheticAuthorized(r *Run, claimID string) AuthorizedOperation {
	return AuthorizedOperation{
		Digest: "digest-1", PlanHash: r.PlanHash,
		RepoURL: "https://git.synthetic.invalid/org/infra", Base: "main", Path: "apps/api.json",
		Head: "burn/" + r.ID, Target: r.Target, Container: "api",
		BaseCommit: "commit-base", BlobSHA: "blob-1",
		PatchSHA256:   syntheticPatchSHA,
		ContentSHA256: syntheticContentSHA,
		Expected: ResourceDelta{Changed: []string{"cpu"},
			CPUFrom: ResourceValue{Present: true, Quantity: "2"},
			CPUTo:   ResourceValue{Present: true, Quantity: "500m"}},
		ClaimID: claimID, ClaimedAt: at(), Attempt: 1,
	}
}

// approvedRun records a run an operator has approved and bound to the
// synthetic operation digest. A claim needs both: the store refuses an
// operation on a run with no approval, and one whose approval authorizes a
// different operation than the record holds.
func approvedRun(t *testing.T, s *DirStore) *Run {
	t.Helper()
	r := newSyntheticRun(t)
	grantApproval(t, r)
	if err := r.Approval.Bind("digest-1"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := r.To(PhaseApproved, at(), "approved"); err != nil {
		t.Fatalf("To(approved): %v", err)
	}
	if err := s.Create(r); err != nil {
		t.Fatalf("Create: %v", err)
	}
	return r
}

func claimed(t *testing.T, s *DirStore, r *Run) (string, *Run) {
	t.Helper()
	id, err := NewClaimID()
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Claim(r.ID, func(run *Run) (AuthorizedOperation, error) {
		return syntheticAuthorized(run, id), nil
	})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return id, out
}

func TestClaimIsDurableWhenItReturns(t *testing.T) {
	root := t.TempDir()
	s := newStoreAtRoot(t, root)
	r := approvedRun(t, s)
	id, _ := claimed(t, s, r)

	// A second store over the same root, as another process would see it.
	other := newStoreAtRoot(t, root)
	back, err := other.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Operation.Claimed() || !back.Operation.OwnedBy(id) {
		t.Fatalf("the claim is not visible to another store: %+v", back.Operation)
	}
}

func TestASecondClaimIsRefused(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	first, _ := claimed(t, s, r)

	_, err := s.Claim(r.ID, func(run *Run) (AuthorizedOperation, error) {
		return syntheticAuthorized(run, "second"), nil
	})
	if !errors.Is(err, ErrClaimed) {
		t.Fatalf("second Claim = %v, want ErrClaimed", err)
	}
	back, _ := s.Load(r.ID)
	if !back.Operation.OwnedBy(first) {
		t.Error("the original owner lost the claim")
	}
}

func TestOnlyTheOwnerMayWrite(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	if _, err := s.UpdateOwned(r.ID, "someone-else", func(run *Run) error {
		run.Operation.Status = OperationDispatched
		return nil
	}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("UpdateOwned with a foreign claim = %v", err)
	}
	if _, err := s.UpdateOwned(r.ID, "", func(*Run) error { return nil }); !errors.Is(err, ErrNotOwner) {
		t.Errorf("UpdateOwned with no claim = %v", err)
	}

	if _, err := s.UpdateOwned(r.ID, owner, func(run *Run) error {
		run.Operation.CommitSHA = "commit-1"
		run.Operation.Completed = []string{StepBranch, StepCommit, StepPullRequest}
		run.Operation.Status = OperationDispatched
		run.Operation.PRNumber = 42
		run.Operation.PRURL = "https://pr.invalid/42"
		return run.To(PhasePRCreated, at(), "pull request")
	}); err != nil {
		t.Fatalf("the owner could not write: %v", err)
	}
	back, _ := s.Load(r.ID)
	if back.Operation.Status != OperationDispatched {
		t.Errorf("status = %q", back.Operation.Status)
	}

	// A run with no operation has no owner.
	fresh := newSyntheticRun(t)
	fresh.Plan.ID = "run-other"
	fresh.ID, _ = fresh.Plan.Hash()
	fresh.PlanHash = fresh.ID
	if err := s.Create(fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateOwned(fresh.ID, owner, func(*Run) error { return nil }); !errors.Is(err, ErrNotOwner) {
		t.Errorf("UpdateOwned on an unclaimed run = %v", err)
	}
}

func TestAuthorizedOperationIsImmutable(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	for _, tc := range []struct {
		name   string
		mutate func(*AuthorizedOperation)
	}{
		{"repository", func(a *AuthorizedOperation) { a.RepoURL = "https://git.attacker.invalid/evil" }},
		{"base branch", func(a *AuthorizedOperation) { a.Base = "release" }},
		{"path", func(a *AuthorizedOperation) { a.Path = "secrets/prod.json" }},
		{"head", func(a *AuthorizedOperation) { a.Head = "burn/other" }},
		{"container", func(a *AuthorizedOperation) { a.Container = "sidecar" }},
		{"base commit", func(a *AuthorizedOperation) { a.BaseCommit = "commit-other" }},
		{"patch identity", func(a *AuthorizedOperation) { a.PatchSHA256 = "patch-2" }},
		{"expected change", func(a *AuthorizedOperation) { a.Expected.CPUTo.Quantity = "1m" }},
		{"claim", func(a *AuthorizedOperation) { a.ClaimID = "stolen" }},
		{"digest", func(a *AuthorizedOperation) { a.Digest = "digest-2" }},
	} {
		if _, err := s.UpdateOwned(r.ID, owner, func(run *Run) error {
			tc.mutate(&run.Operation.Authorized)
			return nil
		}); !errors.Is(err, ErrImmutable) {
			t.Errorf("altering the %s = %v, want ErrImmutable", tc.name, err)
		}
	}

	// Removing it entirely is refused too.
	if _, err := s.UpdateOwned(r.ID, owner, func(run *Run) error {
		run.Operation = nil
		return nil
	}); !errors.Is(err, ErrImmutable) {
		t.Errorf("removing the operation = %v, want ErrImmutable", err)
	}

	back, _ := s.Load(r.ID)
	if back.Operation.Authorized.RepoURL != "https://git.synthetic.invalid/org/infra" {
		t.Error("an immutable field changed on disk")
	}
}

func TestSchemaOneRecordIsRefused(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.root, r.ID, runFile)
	var doc map[string]json.RawMessage
	raw, _ := os.ReadFile(path)
	json.Unmarshal(raw, &doc)
	doc["schema_version"] = json.RawMessage("1")
	rewritten, _ := json.Marshal(doc)
	os.WriteFile(path, rewritten, filePerm)

	_, err := s.Load(r.ID)
	if err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("Load of a schema 1 record = %v", err)
	}
	// Refused, not rewritten.
	after, _ := os.ReadFile(path)
	if !strings.Contains(string(after), `"schema_version":1`) {
		t.Error("the old record was altered rather than refused")
	}
}

func newStoreAtRoot(t *testing.T, root string) *DirStore {
	t.Helper()
	s, err := NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
