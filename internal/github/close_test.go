package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/execute"
)

// pullBody is GitHub's documented shape, with merged kept apart from state.
func pullBody(number int, state, headSHA string, merged bool) map[string]any {
	return map[string]any{
		"number":   number,
		"html_url": "https://github.com/org/infra/pull/" + strconv.Itoa(number),
		"state":    state,
		"merged":   merged,
		"head":     map[string]any{"ref": "burn/run-1", "sha": headSHA},
		"base": map[string]any{"ref": "main",
			"repo": map[string]any{"html_url": "https://github.com/org/infra"}},
	}
}

const headSHA = "1111111111111111111111111111111111111111"

// want is the identity the record would supply.
func want(number int) execute.PullRequestIdentity {
	return execute.PullRequestIdentity{
		Number:  number,
		URL:     "https://github.com/org/infra/pull/" + strconv.Itoa(number),
		Head:    "burn/run-1",
		HeadSHA: headSHA,
	}
}

func TestClosePullRequestClosesAnOpenRequest(t *testing.T) {
	f := newFixture(t)
	var patched map[string]string
	f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			json.NewDecoder(r.Body).Decode(&patched)
			json.NewEncoder(w).Encode(pullBody(42, "closed", headSHA, false))
			return
		}
		json.NewEncoder(w).Encode(pullBody(42, "open", headSHA, false))
	})

	got, sent, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if !got.Closed || got.Merged || got.Number != 42 {
		t.Errorf("request = %+v", got)
	}
	if !sent {
		t.Error("a close was issued but not reported as sent")
	}
	if got.RepoURL != "https://github.com/org/infra" {
		t.Errorf("repository = %q", got.RepoURL)
	}
	if patched["state"] != "closed" {
		t.Errorf("patched %v; the only field a close may set is state=closed", patched)
	}
	if len(patched) != 1 {
		t.Errorf("a close sent %d fields: %v", len(patched), patched)
	}
}

// A merged request is the rollback's, and is refused before any mutation.
func TestClosePullRequestRefusesAMergedRequest(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/pulls/42", http.StatusOK, pullBody(42, "closed", headSHA, true))

	_, _, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	for _, s := range f.seen {
		if strings.HasPrefix(s, http.MethodPatch) {
			t.Errorf("a merged request was sent %s", s)
		}
	}
}

// A request that moved since the authorization is not closed on its number.
func TestClosePullRequestRefusesAMovedHead(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/pulls/42", http.StatusOK,
		pullBody(42, "open", "2222222222222222222222222222222222222222", false))

	_, _, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	for _, s := range f.seen {
		if strings.HasPrefix(s, http.MethodPatch) {
			t.Error("a moved request was sent a close")
		}
	}
}

// Already closed: reported as it stands, with nothing sent.
func TestClosePullRequestReportsAnAlreadyClosedRequest(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/pulls/42", http.StatusOK, pullBody(42, "closed", headSHA, false))

	got, sent, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Closed || got.Merged {
		t.Errorf("request = %+v", got)
	}
	if sent {
		t.Error("nothing was sent, yet the provider reported a close")
	}
	for _, s := range f.seen {
		if strings.HasPrefix(s, http.MethodPatch) {
			t.Error("an already closed request was closed again")
		}
	}
}

// A response that does not describe the request asked about is ambiguous.
func TestClosePullRequestRefusesAnAmbiguousResponse(t *testing.T) {
	for name, after := range map[string]map[string]any{
		"another request": pullBody(77, "closed", headSHA, false),
		"still open":      pullBody(42, "open", headSHA, false),
		"reports merged":  pullBody(42, "closed", headSHA, true),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPatch {
					json.NewEncoder(w).Encode(after)
					return
				}
				json.NewEncoder(w).Encode(pullBody(42, "open", headSHA, false))
			})
			_, _, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
			if !errors.Is(err, execute.ErrAmbiguousOutcome) {
				t.Fatalf("err = %v, want %v", err, execute.ErrAmbiguousOutcome)
			}
		})
	}
}

// Without a number or the authorized head there is nothing to identify.
func TestClosePullRequestNeedsTheAuthorizedIdentity(t *testing.T) {
	f := newFixture(t)
	p := f.provider()
	if _, _, err := p.ClosePullRequest(context.Background(), f.src("apps/api.json"), want(0)); !errors.Is(err, execute.ErrNotEligible) {
		t.Errorf("no number: %v", err)
	}
	if _, _, err := p.ClosePullRequest(context.Background(), f.src("apps/api.json"), execute.PullRequestIdentity{Number: 42}); !errors.Is(err, execute.ErrNotEligible) {
		t.Errorf("no head: %v", err)
	}
	if len(f.seen) != 0 {
		t.Errorf("a request was made without an identity to check: %v", f.seen)
	}
}

// The credential never reaches an error message.
func TestClosePullRequestDoesNotLeakTheCredential(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/pulls/42", http.StatusInternalServerError, map[string]any{"message": "boom"})

	_, _, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if err == nil {
		t.Fatal("a failure was reported as success")
	}
	if strings.Contains(err.Error(), token) {
		t.Error("the error carried the credential")
	}
}

// A request in another repository is not this operation's, whatever its
// number says. The comparison happens at the final read, before any PATCH.
func TestClosePullRequestRefusesAnotherRepository(t *testing.T) {
	for name, repo := range map[string]any{
		"another repository": map[string]any{"html_url": "https://github.com/attacker/infra"},
		"another owner":      map[string]any{"html_url": "https://github.com/someone/infra"},
		"another host":       map[string]any{"html_url": "https://git.attacker.invalid/org/infra"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			elsewhere := pullBody(42, "open", headSHA, false)
			elsewhere["base"] = map[string]any{"ref": "main", "repo": repo}
			f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPatch {
					json.NewEncoder(w).Encode(pullBody(42, "closed", headSHA, false))
					return
				}
				json.NewEncoder(w).Encode(elsewhere)
			})

			_, sent, err := f.provider().ClosePullRequest(
				context.Background(), f.src("apps/api.json"), want(42))
			if !errors.Is(err, execute.ErrNotEligible) {
				t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
			}
			if sent {
				t.Error("a close was reported as sent")
			}
			if n := patchCount(f); n != 0 {
				t.Errorf("%d PATCH requests were sent to a request in another repository", n)
			}
		})
	}
}

// A response omitting the base repository falls back to the addressed one,
// and still closes.
func TestClosePullRequestAcceptsAResponseWithoutABaseRepository(t *testing.T) {
	f := newFixture(t)
	bare := pullBody(42, "open", headSHA, false)
	bare["base"] = map[string]any{"ref": "main"}
	closed := pullBody(42, "closed", headSHA, false)
	closed["base"] = map[string]any{"ref": "main"}
	f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			json.NewEncoder(w).Encode(closed)
			return
		}
		json.NewEncoder(w).Encode(bare)
	})

	got, sent, err := f.provider().ClosePullRequest(context.Background(), f.src("apps/api.json"), want(42))
	if err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if !sent || !got.Closed {
		t.Errorf("sent = %v, request = %+v", sent, got)
	}
	if got.RepoURL != "https://github.com/org/infra" {
		t.Errorf("repository = %q, want the one addressed", got.RepoURL)
	}
}

// Only an explicitly open, unmerged request may be mutated: GitHub documents
// state as open or closed, and anything else cannot be reasoned about.
func TestClosePullRequestRefusesAnUnrecognisedState(t *testing.T) {
	for name, pullState := range map[string]string{
		"missing":      "",
		"unexpected":   "locked",
		"unknown word": "draft",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPatch {
					json.NewEncoder(w).Encode(pullBody(42, "closed", headSHA, false))
					return
				}
				json.NewEncoder(w).Encode(pullBody(42, pullState, headSHA, false))
			})

			_, sent, err := f.provider().ClosePullRequest(
				context.Background(), f.src("apps/api.json"), want(42))
			if !errors.Is(err, execute.ErrAmbiguousOutcome) {
				t.Fatalf("err = %v, want %v", err, execute.ErrAmbiguousOutcome)
			}
			if sent {
				t.Error("a close was reported as sent")
			}
			if n := patchCount(f); n != 0 {
				t.Errorf("%d PATCH requests were sent on state %q", n, pullState)
			}
		})
	}
}

// A request already closed stays mutation-free.
func TestClosePullRequestLeavesAClosedRequestAlone(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/pulls/42", http.StatusOK, pullBody(42, "closed", headSHA, false))

	for i := 0; i < 3; i++ {
		got, sent, err := f.provider().ClosePullRequest(
			context.Background(), f.src("apps/api.json"), want(42))
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		if sent || !got.Closed {
			t.Errorf("attempt %d: sent = %v, closed = %v", i, sent, got.Closed)
		}
	}
	if n := patchCount(f); n != 0 {
		t.Errorf("%d PATCH requests were sent to an already closed request", n)
	}
}

func patchCount(f *fixture) int {
	n := 0
	for _, s := range f.seen {
		if strings.HasPrefix(s, http.MethodPatch) {
			n++
		}
	}
	return n
}
