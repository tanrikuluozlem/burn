package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
)

// Burn's REST classifier maps 401, 403, 404 and 409 onto "the server decided
// and this request changed nothing", and 422 onto a definitive refusal. That
// is right for REST and wrong for a mutation already dispatched: those
// statuses say nothing about whether createCommitOnBranch was applied before
// the response was produced.
//
// Every case asserts the same three things: the outcome is ambiguous, it is
// not a clean failure, and nothing was retried or fell back.

func mutationOutcome(t *testing.T, serve http.HandlerFunc) (*fixture, error) {
	t.Helper()
	f := newFixture(t)
	f.handle("/graphql", serve)
	_, err := f.provider().WriteFile(context.Background(), f.src("apps/api.json"),
		"burn/run-1", "msg", []byte(manifest), blobSHA, headCommit)
	return f, err
}

func assertDispatchedAmbiguous(t *testing.T, name string, f *fixture, err error) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: the mutation was reported as a success", name)
		return
	case !errors.Is(err, execute.ErrAmbiguousOutcome):
		t.Errorf("%s: %v is not an ambiguous outcome", name, err)
	case errors.Is(err, execute.ErrRemoteConflict):
		t.Errorf("%s: a dispatched mutation was reported as having changed nothing: %v", name, err)
	case errors.Is(err, execute.ErrRemoteRefused):
		t.Errorf("%s: a dispatched mutation was reported as a clean refusal: %v", name, err)
	}
	// No retry: exactly one request, always.
	if n := len(f.seen); n != 1 {
		t.Errorf("%s: %d requests were made: %v", name, n, f.seen)
	}
	// No fallback: the unconditional REST contents write is never reached.
	for _, call := range f.seen {
		if strings.Contains(call, "/contents/") {
			t.Errorf("%s: fell back to the REST contents write: %v", name, f.seen)
		}
	}
}

// Every documented failure status stays ambiguous once the mutation is sent.
func TestADispatchedMutationIsNeverACleanFailure(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 422, 429, 500, 502, 503, 504} {
		code := status
		f, err := mutationOutcome(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			fmt.Fprintf(w, `{"message":"%d"}`, code)
		})
		name := fmt.Sprintf("status %d", code)
		assertDispatchedAmbiguous(t, name, f, err)
		if err != nil && !strings.Contains(err.Error(), "was dispatched") {
			t.Errorf("%s: the error does not say the mutation was dispatched: %v", name, err)
		}
	}
}

func TestTheStatusesTheRestClassifierCallsCleanAreNotCleanHere(t *testing.T) {
	for _, status := range []int{401, 403, 404, 409} {
		code := status
		_, err := mutationOutcome(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		})
		if errors.Is(err, execute.ErrRemoteConflict) {
			t.Errorf("%d: still classified as having changed nothing: %v", code, err)
		}
	}
	// 422 is the REST classifier's definitive refusal.
	_, err := mutationOutcome(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
	})
	if errors.Is(err, execute.ErrRemoteRefused) {
		t.Errorf("422: still classified as a clean refusal: %v", err)
	}
}

func TestAMutationThatTimesOutIsAmbiguous(t *testing.T) {
	f := newFixture(t)
	f.tr.delay = 2 * time.Second
	f.handle("/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{}}`))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := f.provider().WriteFile(ctx, f.src("apps/api.json"),
		"burn/run-1", "msg", []byte(manifest), blobSHA, headCommit)
	switch {
	case err == nil:
		t.Fatal("a timed-out mutation was reported as a success")
	case !errors.Is(err, execute.ErrAmbiguousOutcome):
		t.Fatalf("a timed-out mutation = %v", err)
	case errors.Is(err, execute.ErrRemoteConflict), errors.Is(err, execute.ErrRemoteRefused):
		t.Fatalf("a timed-out mutation was reported as a clean failure: %v", err)
	}
	if len(f.tr.escaped) != 0 {
		t.Fatalf("something was addressed off-fixture: %v", f.tr.escaped)
	}
}

func TestAMalformedMutationResponseIsAmbiguous(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"not json", `<html>502 Bad Gateway</html>`},
		{"truncated", `{"data":{"createCommitOnBranch":`},
		{"an array where an object belongs", `[{"data":null}]`},
		{"empty", ``},
		{"a null body", `null`},
	} {
		body := tc.body
		f, err := mutationOutcome(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(body))
		})
		assertDispatchedAmbiguous(t, tc.name, f, err)
	}
}

// A 200 that carries a documented errors array is still ambiguous, and only
// the structured type is reported — the server's prose is never read.
func TestAnErrorsArrayIsAmbiguousAndOnlyItsTypeIsReported(t *testing.T) {
	f, err := mutationOutcome(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"errors":[{"type":"FORBIDDEN",` +
			`"message":"the branch is at 0000 and you expected 1111 — secret: ghp_leak"}]}`))
	})
	assertDispatchedAmbiguous(t, "an errors array", f, err)
	if err != nil && strings.Contains(err.Error(), "ghp_leak") {
		t.Errorf("the server's prose reached the error: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "FORBIDDEN") {
		t.Errorf("the structured type was not reported: %v", err)
	}
}

func TestPreRequestRefusalsStayDefinitive(t *testing.T) {
	f := newFixture(t)
	f.handle("/graphql", func(w http.ResponseWriter, r *http.Request) {
		t.Error("a refused write reached the wire")
	})
	p := f.provider()

	for _, tc := range []struct {
		name, blob, head string
		content          []byte
	}{
		{"no expected head", blobSHA, "", []byte(manifest)},
		{"a branch name as the expected head", blobSHA, "main", []byte(manifest)},
		{"no blob", "", headCommit, []byte(manifest)},
		{"empty content", blobSHA, headCommit, nil},
	} {
		_, err := p.WriteFile(context.Background(), f.src("apps/api.json"),
			"burn/run-1", "m", tc.content, tc.blob, tc.head)
		switch {
		case err == nil:
			t.Errorf("%s was accepted", tc.name)
		case !errors.Is(err, execute.ErrRemoteConflict):
			t.Errorf("%s: %v is not a definitive local refusal", tc.name, err)
		case errors.Is(err, execute.ErrAmbiguousOutcome):
			t.Errorf("%s: a refusal that sent nothing was reported as ambiguous: %v", tc.name, err)
		}
	}
	if len(f.seen) != 0 {
		t.Errorf("a refused write still sent %v", f.seen)
	}
}
