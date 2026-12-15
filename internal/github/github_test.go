package github

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
)

// The fixtures answer with GitHub's documented wire shapes — the field names,
// the base64 wrapping, the separate merged flag, the paginated file list —
// rather than a flattened convenience shape. They establish that this code
// reads those shapes and classifies documented statuses correctly, and
// nothing about real GitHub: no request in this package's tests leaves the
// machine.

const token = "synthetic-token-not-a-real-credential"

// No test in this package can reach a network, and that does not depend on
// any production guard being correct.
//
// offlineTransport replaces the provider's RoundTripper entirely: it answers
// requests to https://api.github.com from an in-process handler without ever
// dialling, and fails the test for anything addressed elsewhere.

type offlineTransport struct {
	t       *testing.T
	handler http.Handler
	// escaped records anything addressed off-fixture, so a test can assert
	// the mechanism works rather than assume it.
	escaped []string
	delay   time.Duration
}

// delay makes the transport take time, so a client deadline is exercised
// without a socket. The wait is interruptible, so the deadline wins.
func (o *offlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if o.delay > 0 {
		select {
		case <-time.After(o.delay):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	if r.URL.Scheme != "https" || r.URL.Host != apiHost {
		o.escaped = append(o.escaped, r.URL.Scheme+"://"+r.URL.Host+r.URL.Path)
		if o.t != nil {
			o.t.Errorf("offline isolation: a request was addressed to %s://%s%s",
				r.URL.Scheme, r.URL.Host, r.URL.Path)
		}
		return nil, fmt.Errorf("offline test isolation: refusing %s://%s", r.URL.Scheme, r.URL.Host)
	}
	rec := httptest.NewRecorder()
	o.handler.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

type fixture struct {
	t     *testing.T
	mux   *http.ServeMux
	tr    *offlineTransport
	seen  []string
	auths []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, mux: http.NewServeMux()}
	f.tr = &offlineTransport{t: t, handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = append(f.seen, r.Method+" "+r.URL.Path)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		if got := r.Header.Get("X-GitHub-Api-Version"); got != apiVersion {
			t.Errorf("api version header = %q", got)
		}
		f.mux.ServeHTTP(w, r)
	})}
	return f
}

func (f *fixture) handle(pattern string, h http.HandlerFunc) { f.mux.HandleFunc(pattern, h) }

func (f *fixture) json(pattern string, status int, body any) {
	f.handle(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	})
}

// provider builds a real Provider and then takes its transport away, so every
// request it makes is served in process.
func (f *fixture) provider() *Provider {
	f.t.Helper()
	p, err := New(Config{Token: NewSecret(token)})
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	p.client.Transport = f.tr
	return p
}

// src names a real github.com repository. The transport decides where the
// request actually goes, which is nowhere.
func (f *fixture) src(path string) gitops.Source {
	return gitops.Source{RepoURL: "https://github.com/org/infra", Branch: "main", Path: path}
}

func TestOfflineIsolationRefusesAnythingOffFixture(t *testing.T) {
	// A bare handler: this test is about the transport, not about headers.
	tr := &offlineTransport{t: nil, handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })}
	req, _ := http.NewRequest(http.MethodGet, "https://evil.invalid/x", nil)
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("the transport allowed a request off-fixture")
	}
	req, _ = http.NewRequest(http.MethodGet, "http://"+apiHost+"/x", nil)
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("the transport allowed plain http")
	}
	if len(tr.escaped) != 2 {
		t.Fatalf("escaped = %v", tr.escaped)
	}
	// And a request to the fixture host is served in process.
	req, _ = http.NewRequest(http.MethodGet, apiBase+"/repos/org/infra/pulls", nil)
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatalf("the transport refused the fixture host: %v", err)
	}
}

// wrapped is how GitHub returns base64: wrapped at 60 columns.
func wrapped(s string) string {
	raw := base64.StdEncoding.EncodeToString([]byte(s))
	var b strings.Builder
	for i := 0; i < len(raw); i += 60 {
		end := i + 60
		if end > len(raw) {
			end = len(raw)
		}
		b.WriteString(raw[i:end])
		b.WriteString("\n")
	}
	return b.String()
}

// Real-shaped object ids: 40 lower-case hexadecimal characters, which is what
// github.com stores and what the provider now requires wherever a commit must
// be immutable.
func oid(seed byte) string {
	b := make([]byte, 20)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return hex.EncodeToString(b)
}

var (
	headCommit  = oid(0x10)
	baseCommit  = oid(0x20)
	otherCommit = oid(0x30)
	blobSHA     = oid(0x40)
	newBlobSHA  = oid(0x50)
)

const manifest = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api"}}`

func TestReadFileResolvesTheHeadThenReadsAtThatCommit(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/git/ref/heads/main", 200, map[string]any{
		"ref": "refs/heads/main", "object": map[string]string{"sha": headCommit, "type": "commit"},
	})
	f.handle("/repos/org/infra/contents/apps/api.json", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("ref"); got != headCommit {
			t.Errorf("content was read at ref %q, not the resolved head", got)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"type": "file", "encoding": "base64", "size": len(manifest),
			"path": "apps/api.json", "sha": blobSHA, "content": wrapped(manifest),
		})
	})

	file, err := f.provider().ReadFile(context.Background(), f.src("apps/api.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	switch {
	case string(file.Content) != manifest:
		t.Errorf("content = %q", file.Content)
	case file.BlobSHA != blobSHA:
		t.Errorf("blob = %q", file.BlobSHA)
	case file.CommitSHA != headCommit:
		t.Errorf("commit = %q; the read must be pinned to the commit it resolved", file.CommitSHA)
	}
}

func TestOversizeContentIsRefusedRatherThanDecodedEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		says string
	}{
		{"encoding none", map[string]any{"type": "file", "encoding": "none", "size": 2 << 20,
			"path": "apps/api.json", "sha": blobSHA, "content": ""}, "no inline content above 1 MB"},
		{"an encoding Burn does not decode", map[string]any{"type": "file", "encoding": "utf-8",
			"size": 10, "path": "apps/api.json", "sha": blobSHA, "content": "x"}, "encoding \"utf-8\""},
		{"a directory", map[string]any{"type": "dir", "encoding": "base64",
			"path": "apps/api.json", "sha": blobSHA}, "is a \"dir\""},
		{"no blob identity", map[string]any{"type": "file", "encoding": "base64", "size": 1,
			"path": "apps/api.json", "content": wrapped("x")}, "no blob identity"},
		{"a response about another path", map[string]any{"type": "file", "encoding": "base64",
			"size": 1, "path": "apps/other.json", "sha": blobSHA,
			"content": wrapped("x")}, "is about"},
		{"a response with no path at all", map[string]any{"type": "file", "encoding": "base64",
			"size": 1, "sha": blobSHA, "content": wrapped("x")}, "is about"},
		{"size above what Burn rewrites", map[string]any{"type": "file", "encoding": "base64",
			"size": (1 << 20) + 1, "path": "apps/api.json", "sha": blobSHA,
			"content": wrapped("x")}, "above the"},
		{"content that is not base64", map[string]any{"type": "file", "encoding": "base64",
			"size": 4, "path": "apps/api.json", "sha": blobSHA,
			"content": "!!!!not base64!!!!"}, "did not decode as base64"},
	} {
		f := newFixture(t)
		f.json("/repos/org/infra/contents/apps/api.json", 200, tc.body)

		_, err := f.provider().ReadFileAt(context.Background(), f.src("apps/api.json"), headCommit)
		if err == nil {
			t.Errorf("%s: the content was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestGetRefDistinguishesAbsentFromUnanswered(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra", 200, map[string]any{"full_name": "org/infra"})
	f.json("/repos/org/infra/git/ref/heads/present", 200, map[string]any{
		"ref": "refs/heads/present", "object": map[string]string{"sha": headCommit, "type": "commit"}})
	f.json("/repos/org/infra/git/ref/heads/absent", 404, map[string]string{"message": "Not Found"})
	f.json("/repos/org/infra/git/ref/heads/broken", 500, map[string]string{"message": "oops"})
	p := f.provider()

	sha, found, err := p.GetRef(context.Background(), f.src("x"), "present")
	if err != nil || !found || sha != headCommit {
		t.Errorf("present = %q %v %v", sha, found, err)
	}
	// A 404 from get-a-reference is the documented way a branch says it does
	// not exist. It is an answer, not a failure.
	if _, found, err = p.GetRef(context.Background(), f.src("x"), "absent"); err != nil || found {
		t.Errorf("absent = %v %v", found, err)
	}
	if _, _, err = p.GetRef(context.Background(), f.src("x"), "broken"); !errors.Is(err, execute.ErrAmbiguousOutcome) {
		t.Errorf("a server failure = %v, want an ambiguous outcome", err)
	}
}

func TestCreateBranchPinsTheCommitAndSurfacesConflict(t *testing.T) {
	f := newFixture(t)
	var body map[string]string
	f.handle("/repos/org/infra/git/refs", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		if body["ref"] == "refs/heads/taken" {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]string{"message": "Reference already exists"})
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"ref": body["ref"],
			"object": map[string]string{"sha": body["sha"], "type": "commit"}})
	})
	p := f.provider()

	if err := p.CreateBranch(context.Background(), f.src("x"), "burn/new", baseCommit); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	if body["sha"] != baseCommit || body["ref"] != "refs/heads/burn/new" {
		t.Errorf("request body = %v", body)
	}
	// Documented 409 when the reference exists. Existence is not success,
	// and Burn names the status rather than quoting the server's prose.
	err := p.CreateBranch(context.Background(), f.src("x"), "taken", baseCommit)
	if !errors.Is(err, execute.ErrRemoteConflict) || !strings.Contains(err.Error(), "conflict (409)") {
		t.Errorf("an existing branch = %v", err)
	}
	// Create-a-reference requires the sha; refusing before the request is
	// what keeps an unpinned branch from ever being asked for.
	if err := p.CreateBranch(context.Background(), f.src("x"), "burn/x", ""); err == nil ||
		!strings.Contains(err.Error(), "not a git object id") {
		t.Errorf("an unpinned branch = %v", err)
	}
}

// Every case is served from the in-process transport, so this establishes how
// Burn reads the documented GraphQL shapes, not how GitHub behaves.

// graphqlFixture serves /graphql from a function of the decoded input, so a
// test can assert on what Burn sent as well as what it did with the answer.
func graphqlFixture(t *testing.T, reply func(input map[string]any) any) (*fixture, *Provider, *map[string]any) {
	t.Helper()
	f := newFixture(t)
	seen := map[string]any{}
	f.handle("/graphql", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		seen["query"] = req.Query
		if in, ok := req.Variables["input"].(map[string]any); ok {
			for k, v := range in {
				seen[k] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(reply(seen))
	})
	return f, f.provider(), &seen
}

// accepted is the documented success payload.
func accepted(branch, commit string) map[string]any {
	return map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{
		"commit": map[string]any{"oid": commit},
		"ref":    map[string]any{"name": branch, "target": map[string]any{"oid": commit}},
	}}}
}

func TestWriteFileSendsTheExpectedHeadCondition(t *testing.T) {
	_, p, seen := graphqlFixture(t, func(map[string]any) any {
		return accepted("burn/x", otherCommit)
	})

	sha, err := p.WriteFile(context.Background(), (&fixture{}).src("apps/api.json"), "burn/x", "msg",
		[]byte(manifest), blobSHA, headCommit)
	if err != nil || sha != otherCommit {
		t.Fatalf("WriteFile = %q %v", sha, err)
	}
	// The condition is on the branch head, which is why the write is a
	// GraphQL mutation rather than a contents PUT.
	if (*seen)["expectedHeadOid"] != headCommit {
		t.Errorf("expectedHeadOid = %v, want the authorized base commit", (*seen)["expectedHeadOid"])
	}
	if !strings.Contains((*seen)["query"].(string), "createCommitOnBranch") {
		t.Errorf("query = %v", (*seen)["query"])
	}
	branch, _ := (*seen)["branch"].(map[string]any)
	if branch["branchName"] != "burn/x" || branch["repositoryNameWithOwner"] != "org/infra" {
		t.Errorf("branch = %v", branch)
	}
	changes, _ := (*seen)["fileChanges"].(map[string]any)
	adds, _ := changes["additions"].([]any)
	if len(adds) != 1 {
		t.Fatalf("additions = %v", adds)
	}
	add := adds[0].(map[string]any)
	if add["path"] != "apps/api.json" {
		t.Errorf("path = %v", add["path"])
	}
	if got, _ := base64.StdEncoding.DecodeString(add["contents"].(string)); string(got) != manifest {
		t.Errorf("content round-trip = %q", got)
	}
	// Nothing is deleted and no author is set: the schema says the commit is
	// authored by the credential, and Burn does not pretend otherwise.
	if _, ok := changes["deletions"]; ok {
		t.Errorf("the mutation carried deletions: %v", changes)
	}
}

func TestWriteFileRefusesAnExpectedHeadThatIsNotACommit(t *testing.T) {
	f, p, _ := graphqlFixture(t, func(map[string]any) any { return accepted("burn/x", otherCommit) })

	for _, head := range []string{"", "main", "burn/x", headCommit[:8], strings.ToUpper(headCommit)} {
		_, err := p.WriteFile(context.Background(), f.src("apps/api.json"), "burn/x", "m",
			[]byte(manifest), blobSHA, head)
		if !errors.Is(err, execute.ErrRemoteConflict) ||
			!strings.Contains(err.Error(), "expected head commit") {
			t.Errorf("expected head %q = %v", head, err)
		}
	}
	if len(f.seen) != 0 {
		t.Errorf("a refused write still sent %v", f.seen)
	}
}

func TestWriteFileTreatsEveryUnvalidatedAnswerAsAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply any
		says  string
	}{
		{"errors alone", map[string]any{"errors": []any{map[string]any{"type": "FORBIDDEN"}}},
			"error(s) of type FORBIDDEN"},
		{"errors beside data", map[string]any{
			"data":   map[string]any{"createCommitOnBranch": map[string]any{"commit": map[string]any{"oid": otherCommit}}},
			"errors": []any{map[string]any{"type": "SERVICE_UNAVAILABLE"}}}, "error(s) of type"},
		{"untyped error", map[string]any{"errors": []any{map[string]any{"message": "boom"}}}, "(untyped)"},
		{"no payload", map[string]any{"data": map[string]any{"createCommitOnBranch": nil}}, "no payload"},
		{"no data", map[string]any{}, "no payload"},
		{"no commit", map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{}}},
			"named no commit"},
		{"commit is not an oid", map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{
			"commit": map[string]any{"oid": "HEAD"}}}}, "not a git object id"},
		{"no ref", map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{
			"commit": map[string]any{"oid": otherCommit}}}}, "named no updated reference"},
		{"another branch", map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{
			"commit": map[string]any{"oid": otherCommit},
			"ref":    map[string]any{"name": "main", "target": map[string]any{"oid": otherCommit}}}}},
			`updated "main"`},
		{"ref left elsewhere", map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{
			"commit": map[string]any{"oid": otherCommit},
			"ref":    map[string]any{"name": "burn/x", "target": map[string]any{"oid": baseCommit}}}}},
			"left the branch at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.reply
			f, p, _ := graphqlFixture(t, func(map[string]any) any { return reply })
			_, err := p.WriteFile(context.Background(), f.src("apps/api.json"), "burn/x", "m",
				[]byte(manifest), blobSHA, headCommit)
			if !errors.Is(err, execute.ErrAmbiguousOutcome) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("%s = %v", tc.name, err)
			}
			// One attempt. An ambiguous mutation is never repeated.
			if n := len(f.seen); n != 1 {
				t.Fatalf("%s made %d requests: %v", tc.name, n, f.seen)
			}
			// And never followed by the unconditional contents write.
			for _, call := range f.seen {
				if strings.Contains(call, "/contents/") {
					t.Fatalf("%s fell back to the REST contents write: %v", tc.name, f.seen)
				}
			}
		})
	}
}

func TestWriteFileRefusesBeforeSendingWhatItWillNotWrite(t *testing.T) {
	for _, tc := range []struct {
		name, blob string
		content    []byte
		says       string
	}{
		{"no blob", "", []byte(manifest), "requires the blob being replaced"},
		{"empty content", blobSHA, nil, "refusing to write an empty manifest"},
		{"oversize", blobSHA, make([]byte, (1<<20)+1), "above the"},
	} {
		f, p, _ := graphqlFixture(t, func(map[string]any) any { return accepted("burn/x", otherCommit) })
		if _, err := p.WriteFile(context.Background(), f.src("apps/api.json"), "burn/x", "m",
			tc.content, tc.blob, headCommit); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if len(f.seen) != 0 {
			t.Errorf("%s still sent %v", tc.name, f.seen)
		}
	}
}

func TestAncestryUsesTheDocumentedCompareStatuses(t *testing.T) {
	f := newFixture(t)
	f.handle("/repos/org/infra/compare/", func(w http.ResponseWriter, r *http.Request) {
		spec := strings.TrimPrefix(r.URL.Path, "/repos/org/infra/compare/")
		status := map[string]string{
			"base...ahead": "ahead", "base...same": "identical",
			"base...behind": "behind", "base...other": "diverged",
			"base...weird": "sideways", "base...empty": "",
		}[spec]
		json.NewEncoder(w).Encode(map[string]string{"status": status})
	})
	p := f.provider()

	for _, tc := range []struct {
		head string
		want bool
	}{{"ahead", true}, {"same", true}, {"behind", false}, {"other", false}} {
		got, err := p.IsAncestor(context.Background(), f.src("x"), "base", tc.head)
		if err != nil || got != tc.want {
			t.Errorf("base...%s = %v %v, want %v", tc.head, got, err, tc.want)
		}
	}
	// An undocumented status is not interpreted.
	if _, err := p.IsAncestor(context.Background(), f.src("x"), "base", "weird"); err == nil ||
		!strings.Contains(err.Error(), "not one of the documented values") {
		t.Errorf("an unknown status = %v", err)
	}
	if _, err := p.IsAncestor(context.Background(), f.src("x"), "base", "empty"); err == nil {
		t.Error("an empty status was accepted")
	}
	// The same commit needs no call at all.
	if got, err := p.IsAncestor(context.Background(), f.src("x"), "c1", "c1"); err != nil || !got {
		t.Errorf("identical commits = %v %v", got, err)
	}
}

func pullFixture(t *testing.T, full map[string]any, files int) *fixture {
	t.Helper()
	f := newFixture(t)
	// The request reports its own count of changed files, which is what the
	// paged list is checked against.
	if _, set := full["changed_files"]; !set {
		full["changed_files"] = files
	}
	f.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
	f.json("/repos/org/infra/pulls/42", 200, full)
	f.handle("/repos/org/infra/pulls/42/files", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		var batch []map[string]string
		for i := (page - 1) * perPage; i < files && i < page*perPage; i++ {
			name := "apps/api.json"
			if i > 0 {
				name = fmt.Sprintf("other/%d.yaml", i)
			}
			batch = append(batch, map[string]string{"filename": name, "status": "modified"})
		}
		json.NewEncoder(w).Encode(batch)
	})
	return f
}

func openPull() map[string]any {
	return map[string]any{
		"number": 42, "html_url": "https://github.com/org/infra/pull/42",
		"state": "open", "merged": false,
		"head": map[string]any{"ref": "burn/run", "sha": headCommit,
			"repo": map[string]string{"html_url": "https://github.com/org/infra"}},
		"base": map[string]any{"ref": "main", "sha": baseCommit,
			"repo": map[string]string{"full_name": "org/infra",
				"html_url": "https://github.com/org/infra"}},
	}
}

func TestPullRequestIdentityIsReadWhole(t *testing.T) {
	f := pullFixture(t, openPull(), 1)
	pr, err := f.provider().FindPullRequest(context.Background(), f.src("apps/api.json"), "burn/run")
	if err != nil {
		t.Fatalf("FindPullRequest: %v", err)
	}
	switch {
	case pr.Number != 42 || pr.URL != "https://github.com/org/infra/pull/42":
		t.Errorf("identity = %+v", pr)
	case pr.Head != "burn/run" || pr.Base != "main" || pr.HeadSHA != headCommit:
		t.Errorf("refs = %+v", pr)
	case pr.RepoURL != "https://github.com/org/infra":
		t.Errorf("repo = %q", pr.RepoURL)
	case pr.Merged || pr.Closed:
		t.Errorf("an open request reported merged=%v closed=%v", pr.Merged, pr.Closed)
	case len(pr.Files) != 1 || pr.Files[0] != "apps/api.json" || !pr.FilesComplete:
		t.Errorf("files = %v complete=%v", pr.Files, pr.FilesComplete)
	}
}

func TestMergedAndClosedUnmergedAreDistinguished(t *testing.T) {
	merged := openPull()
	merged["state"], merged["merged"] = "closed", true
	f := pullFixture(t, merged, 1)
	pr, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if err != nil {
		t.Fatal(err)
	}
	if !pr.Merged || !pr.Closed {
		t.Errorf("merged request = %+v", pr)
	}

	closed := openPull()
	closed["state"], closed["merged"] = "closed", false
	f2 := pullFixture(t, closed, 1)
	pr2, err := f2.provider().FindPullRequest(context.Background(), f2.src("x"), "burn/run")
	if err != nil {
		t.Fatal(err)
	}
	if pr2.Merged || !pr2.Closed {
		t.Errorf("closed-unmerged request = %+v", pr2)
	}

	// merged with state open contradicts the documented shape.
	bad := openPull()
	bad["merged"] = true
	f3 := pullFixture(t, bad, 1)
	if _, err := f3.provider().FindPullRequest(context.Background(), f3.src("x"), "burn/run"); err == nil ||
		!strings.Contains(err.Error(), "reports merged with state") {
		t.Errorf("a contradictory request = %v", err)
	}
}

// The changed-file list is paginated and capped at 3000. Reaching the cap
// means it may be truncated, and a truncated list cannot establish what a
// request does not change.
func TestChangedFileScopeIsPaginatedAndTruncationIsReported(t *testing.T) {
	// Two full pages and a short one: complete.
	f := pullFixture(t, openPull(), perPage*2+5)
	pr, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Files) != perPage*2+5 || !pr.FilesComplete {
		t.Fatalf("%d files, complete=%v", len(pr.Files), pr.FilesComplete)
	}

	// Exactly the documented cap: the list may be truncated and says so by
	// not being marked complete.
	big := pullFixture(t, openPull(), maxPullRequestFiles)
	pr2, err := big.provider().FindPullRequest(context.Background(), big.src("x"), "burn/run")
	if err != nil {
		t.Fatal(err)
	}
	if len(pr2.Files) != maxPullRequestFiles {
		t.Fatalf("%d files", len(pr2.Files))
	}
	if pr2.FilesComplete {
		t.Error("a list at the documented cap was reported complete")
	}
}

func TestAmbiguousAndAbsentPullRequests(t *testing.T) {
	// No request from this head.
	f := newFixture(t)
	f.json("/repos/org/infra/pulls", 200, []map[string]any{})
	pr, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if err != nil || pr != nil {
		t.Errorf("absent = %v %v", pr, err)
	}

	// Two requests from one head: Burn cannot tell which is its own.
	f2 := newFixture(t)
	f2.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 1}, {"number": 2}})
	if _, err := f2.provider().FindPullRequest(context.Background(), f2.src("x"), "burn/run"); err == nil ||
		!strings.Contains(err.Error(), "cannot tell which one") {
		t.Errorf("two requests = %v", err)
	}
}

func TestOpenPullRequestReturnsCompleteIdentity(t *testing.T) {
	f := newFixture(t)
	var body map[string]string
	f.handle("/repos/org/infra/pulls", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(openPull())
	})
	pr, err := f.provider().OpenPullRequest(context.Background(), f.src("x"), "burn/run", "t", "b")
	if err != nil {
		t.Fatalf("OpenPullRequest: %v", err)
	}
	if body["head"] != "burn/run" || body["base"] != "main" {
		t.Errorf("request = %v", body)
	}
	if pr.Number != 42 || pr.HeadSHA != headCommit || pr.RepoURL == "" {
		t.Errorf("identity = %+v", pr)
	}
	// A new request carries no file list, and saying it is complete would be
	// asserting an empty scope.
	if pr.FilesComplete {
		t.Error("a freshly opened request claimed a complete changed-file list")
	}
}

func TestDocumentedStatusesAreClassified(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
		says   string
	}{
		{401, execute.ErrRemoteConflict, "credential was rejected"},
		{403, execute.ErrRemoteConflict, "forbidden"},
		{404, execute.ErrRemoteConflict, "not found"},
		{409, execute.ErrRemoteConflict, "conflict"},
		{422, execute.ErrRemoteRefused, "rejected (422)"},
		{500, execute.ErrAmbiguousOutcome, "whether it acted first is unknown"},
		{503, execute.ErrAmbiguousOutcome, "whether it acted first is unknown"},
		{418, execute.ErrAmbiguousOutcome, "unexpected status"},
	} {
		f := newFixture(t)
		f.json("/repos/org/infra/git/refs", tc.status, map[string]string{"message": "server says so"})

		err := f.provider().CreateBranch(context.Background(), f.src("x"), "burn/run", baseCommit)
		if !errors.Is(err, tc.want) {
			t.Errorf("%d = %v, want %v", tc.status, err, tc.want)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%d: %v", tc.status, err)
		}
		// The server's own prose is not quoted; Burn's description of the
		// status is what appears.
		if strings.Contains(err.Error(), "server says so") {
			t.Errorf("%d: the server's prose was quoted: %v", tc.status, err)
		}
	}
}

func TestATimeoutIsAnUnknownOutcomeNotAFailure(t *testing.T) {
	f := newFixture(t)
	// The transport takes longer than the client will wait, without a socket.
	f.tr.delay = 300 * time.Millisecond
	p, err := New(Config{Token: NewSecret(token), Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport = f.tr

	err = p.CreateBranch(context.Background(), f.src("x"), "burn/run", baseCommit)
	if !errors.Is(err, execute.ErrAmbiguousOutcome) {
		t.Fatalf("a timeout = %v, want an ambiguous outcome", err)
	}
	if !strings.Contains(err.Error(), "if the server had already accepted it, it happened") {
		t.Errorf("the error does not say the outcome is unknown: %v", err)
	}
}

// filesFixture serves a chosen file list verbatim, so a malformed one can be
// put in front of the provider.
func filesFixture(t *testing.T, changedFiles int, entries ...map[string]string) *fixture {
	t.Helper()
	f := newFixture(t)
	full := openPull()
	full["changed_files"] = changedFiles
	f.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
	f.json("/repos/org/infra/pulls/42", 200, full)
	f.handle("/repos/org/infra/pulls/42/files", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			w.Write([]byte("[]"))
			return
		}
		json.NewEncoder(w).Encode(entries)
	})
	return f
}

func file(name, status string) map[string]string {
	return map[string]string{"filename": name, "status": status}
}

func TestMalformedFileEntriesAreRefusedNotSkipped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed int
		entries []map[string]string
		says    string
	}{
		{"an entry with no name", 2,
			[]map[string]string{file("apps/api.json", "modified"), {"status": "modified"}},
			"a changed file with no name"},
		{"an undocumented status", 2,
			[]map[string]string{file("apps/api.json", "modified"), file("x.yaml", "exploded")},
			"not one of the documented values"},
		{"a rename with no previous name", 1,
			[]map[string]string{file("apps/api.json", "renamed")},
			"no previous name"},
	} {
		f := filesFixture(t, tc.changed, tc.entries...)
		_, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
		if err == nil {
			t.Errorf("%s: the list was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestRenamesAccountForBothPaths(t *testing.T) {
	f := filesFixture(t, 1, map[string]string{
		"filename": "apps/api-renamed.json", "previous_filename": "apps/api.json",
		"status": "renamed"})

	pr, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if err != nil {
		t.Fatal(err)
	}
	if !pr.FilesComplete {
		t.Fatalf("complete = false: %v", pr.Files)
	}
	want := map[string]bool{"apps/api-renamed.json": true, "apps/api.json": true}
	if len(pr.Files) != 2 {
		t.Fatalf("files = %v", pr.Files)
	}
	for _, f := range pr.Files {
		if !want[f] {
			t.Errorf("unexpected path %q", f)
		}
	}
}

// Completeness and coherence are different answers.
//
// A list truncated by the documented paging cap is incomplete: the request
// was observed and one field of the observation is bounded. A list that
// contradicts the request's own count, or that changed while it was being
// paged, is incoherent: no single state was observed at all. The first is a
// flag; the second is an ambiguous outcome.
func TestAnIncoherentListIsAmbiguousAndATruncatedOneIsMerelyIncomplete(t *testing.T) {
	// Incoherent: the two answers cannot both be right.
	for _, tc := range []struct {
		name  string
		build func(t *testing.T) *fixture
		says  string
	}{
		{"the request's own count disagrees", func(t *testing.T) *fixture {
			return filesFixture(t, 7, file("apps/api.json", "modified"))
		}, "reports 7 changed files and 1 were listed"},
		{"the request reports no count at all", func(t *testing.T) *fixture {
			return filesFixture(t, 0, file("apps/api.json", "modified"))
		}, "reports 0 changed files and 1 were listed"},
	} {
		f := tc.build(t)
		_, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
		if !errors.Is(err, execute.ErrAmbiguousOutcome) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s = %v", tc.name, err)
		}
	}

	// Incomplete: the list moved under the pagination, which pullFiles
	// reports by stopping. The observation still holds together, so it is
	// returned with FilesComplete false rather than refused.
	f := filesFixture(t, 2, file("apps/api.json", "modified"), file("apps/api.json", "modified"))
	pr, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if err != nil {
		t.Fatalf("a duplicate path across the list = %v", err)
	}
	if pr.FilesComplete {
		t.Errorf("a duplicate path across the list was reported complete: %v", pr.Files)
	}
}

func TestAMovingRequestDoesNotProduceCompleteScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(map[string]any)
	}{
		{"the head moved", func(m map[string]any) {
			m["head"] = map[string]any{"ref": "burn/run", "sha": otherCommit,
				"repo": map[string]string{"html_url": "https://github.com/org/infra"}}
		}},
		{"the base ref moved", func(m map[string]any) {
			m["base"] = map[string]any{"ref": "release", "sha": baseCommit,
				"repo": map[string]string{"full_name": "org/infra"}}
		}},
		// A base ref that still reads "main" says nothing: main moves. The
		// commit it points at is the thing that has to be stable.
		{"the base commit moved under an unchanged ref", func(m map[string]any) {
			m["base"] = map[string]any{"ref": "main", "sha": otherCommit,
				"repo": map[string]string{"full_name": "org/infra"}}
		}},
		{"the count moved", func(m map[string]any) { m["changed_files"] = 9 }},
	} {
		f := newFixture(t)
		reads := 0
		f.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
		f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
			reads++
			body := openPull()
			body["changed_files"] = 1
			if reads > 1 { // the second read sees a request that has moved
				tc.after(body)
			}
			json.NewEncoder(w).Encode(body)
		})
		f.handle("/repos/org/infra/pulls/42/files", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") != "1" {
				w.Write([]byte("[]"))
				return
			}
			json.NewEncoder(w).Encode([]map[string]string{file("apps/api.json", "modified")})
		})

		_, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
		if !errors.Is(err, execute.ErrAmbiguousOutcome) ||
			!strings.Contains(err.Error(), "while Burn was reading it") {
			t.Errorf("%s = %v", tc.name, err)
		}
	}
}

func TestARequestWhoseOutcomeMovesIsAmbiguous(t *testing.T) {
	f := newFixture(t)
	reads := 0
	f.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
	f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		reads++
		body := openPull()
		body["changed_files"] = 1
		if reads > 1 {
			body["state"], body["merged"] = "closed", true
		}
		json.NewEncoder(w).Encode(body)
	})
	f.handle("/repos/org/infra/pulls/42/files", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			w.Write([]byte("[]"))
			return
		}
		json.NewEncoder(w).Encode([]map[string]string{file("apps/api.json", "modified")})
	})
	_, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
	if !errors.Is(err, execute.ErrAmbiguousOutcome) ||
		!strings.Contains(err.Error(), "its outcome changed while Burn was reading it") {
		t.Errorf("a moving outcome = %v", err)
	}
}

func TestARequestThatIsNotTheOneAskedAboutIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, says string
		mutate     func(map[string]any)
	}{
		{"another head branch", "was listed as coming from", func(m map[string]any) {
			m["head"] = map[string]any{"ref": "someone-elses-branch", "sha": headCommit,
				"repo": map[string]string{"html_url": "https://github.com/org/infra"}}
		}},
	} {
		f := newFixture(t)
		f.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
		f.handle("/repos/org/infra/pulls/42", func(w http.ResponseWriter, r *http.Request) {
			body := openPull()
			body["changed_files"] = 1
			tc.mutate(body)
			json.NewEncoder(w).Encode(body)
		})
		_, err := f.provider().FindPullRequest(context.Background(), f.src("x"), "burn/run")
		if !errors.Is(err, execute.ErrAmbiguousOutcome) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s = %v", tc.name, err)
		}
	}
}

func TestResponseIdentityIsValidated(t *testing.T) {
	// The contents response must be about the path that was asked for, and
	// its decoded length must match the size it reports.
	f := newFixture(t)
	f.json("/repos/org/infra/contents/apps/api.json", 200, map[string]any{
		"type": "file", "encoding": "base64", "size": len(manifest),
		"path": "apps/OTHER.json", "sha": "blob-1", "content": wrapped(manifest)})
	if _, err := f.provider().ReadFileAt(context.Background(), f.src("apps/api.json"), headCommit); err == nil ||
		!strings.Contains(err.Error(), "is about") {
		t.Errorf("a response about another path = %v", err)
	}

	f2 := newFixture(t)
	f2.json("/repos/org/infra/contents/apps/api.json", 200, map[string]any{
		"type": "file", "encoding": "base64", "size": 999,
		"path": "apps/api.json", "sha": blobSHA, "content": wrapped(manifest)})
	if _, err := f2.provider().ReadFileAt(context.Background(), f2.src("apps/api.json"), headCommit); err == nil ||
		!strings.Contains(err.Error(), "decoded to") {
		t.Errorf("a size that disagrees with the content = %v", err)
	}

	// A reference must name itself, point at a commit, and carry a real
	// object id. An absent type is refused as firmly as a wrong one.
	for _, tc := range []struct {
		name string
		body map[string]any
		says string
	}{
		{"another ref", map[string]any{"ref": "refs/heads/other",
			"object": map[string]string{"sha": baseCommit, "type": "commit"}}, "the response names"},
		{"a tag object", map[string]any{"ref": "refs/heads/main",
			"object": map[string]string{"sha": baseCommit, "type": "tag"}}, `points at "tag"`},
		{"no object type at all", map[string]any{"ref": "refs/heads/main",
			"object": map[string]string{"sha": baseCommit}}, `points at ""`},
		{"an abbreviated object id", map[string]any{"ref": "refs/heads/main",
			"object": map[string]string{"sha": "abc1234", "type": "commit"}}, "not a git object id"},
	} {
		f3 := newFixture(t)
		f3.json("/repos/org/infra/git/ref/heads/main", 200, tc.body)
		if _, _, err := f3.provider().GetRef(context.Background(), f3.src("x"), "main"); err == nil ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s = %v", tc.name, err)
		}
	}

	// A pull request response that is about another request is not an answer.
	f4 := newFixture(t)
	f4.json("/repos/org/infra/pulls", 200, []map[string]any{{"number": 42}})
	f4.json("/repos/org/infra/pulls/42", 200, map[string]any{"number": 99, "state": "open"})
	if _, err := f4.provider().FindPullRequest(context.Background(), f4.src("x"), "burn/run"); err == nil ||
		!strings.Contains(err.Error(), "asked for request 42 and got 99") {
		t.Errorf("a mismatched request = %v", err)
	}
}

func TestMutableIdentifiersAreRefusedWhereCommitsAreRequired(t *testing.T) {
	f := newFixture(t)
	p := f.provider()

	for _, id := range []string{"main", "v1.2.3", "HEAD", "abc1234", strings.ToUpper(baseCommit), ""} {
		if _, err := p.ReadFileAt(context.Background(), f.src("apps/api.json"), id); err == nil ||
			!strings.Contains(err.Error(), "not a git object id") &&
				!strings.Contains(err.Error(), "not lower-case hexadecimal") {
			t.Errorf("ReadFileAt at %q = %v", id, err)
		}
		if err := p.CreateBranch(context.Background(), f.src("x"), "burn/run", id); err == nil ||
			!strings.Contains(err.Error(), "not a git object id") &&
				!strings.Contains(err.Error(), "not lower-case hexadecimal") {
			t.Errorf("CreateBranch from %q = %v", id, err)
		}
	}
	// Nothing reached the fixture: all of these are refused before a request.
	if len(f.seen) != 0 {
		t.Errorf("requests were made: %v", f.seen)
	}
}

func TestACreatedBranchMustBeTheAuthorizedOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		says string
	}{
		{"another ref", map[string]any{"ref": "refs/heads/somewhere-else",
			"object": map[string]string{"sha": baseCommit, "type": "commit"}}, "the response names"},
		{"another commit", map[string]any{"ref": "refs/heads/burn/run",
			"object": map[string]string{"sha": otherCommit, "type": "commit"}},
			"not at the authorized base commit"},
		{"no ref at all", map[string]any{
			"object": map[string]string{"sha": baseCommit, "type": "commit"}}, "the response names"},
	} {
		f := newFixture(t)
		f.json("/repos/org/infra/git/refs", 201, tc.body)

		err := f.provider().CreateBranch(context.Background(), f.src("x"), "burn/run", baseCommit)
		if err == nil {
			t.Errorf("%s: the response was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		// The branch may well exist, so this is never a clean failure.
		if !errors.Is(err, execute.ErrAmbiguousOutcome) {
			t.Errorf("%s: %v is not an ambiguous outcome", tc.name, err)
		}
	}

	// A 200 where the documented success is 201 is not a success either.
	f := newFixture(t)
	f.json("/repos/org/infra/git/refs", 200, map[string]any{"ref": "refs/heads/burn/run",
		"object": map[string]string{"sha": baseCommit, "type": "commit"}})
	if err := f.provider().CreateBranch(context.Background(), f.src("x"), "burn/run", baseCommit); err == nil ||
		!strings.Contains(err.Error(), "not 201") {
		t.Errorf("an unexpected success status = %v", err)
	}
}

func TestInvisibilityIsNotEstablishedAbsence(t *testing.T) {
	// The repository is visible: a 404 on the ref is real absence.
	visible := newFixture(t)
	visible.json("/repos/org/infra", 200, map[string]any{"full_name": "org/infra"})
	visible.json("/repos/org/infra/git/ref/heads/gone", 404, map[string]string{"message": "Not Found"})
	if _, found, err := visible.provider().GetRef(context.Background(), visible.src("x"), "gone"); err != nil || found {
		t.Errorf("a visible repository = %v %v", found, err)
	}

	// The repository answers 404 as well: that is invisibility, and nothing
	// about the reference is established.
	hidden := newFixture(t)
	hidden.json("/repos/org/infra", 404, map[string]string{"message": "Not Found"})
	hidden.json("/repos/org/infra/git/ref/heads/gone", 404, map[string]string{"message": "Not Found"})
	_, found, err := hidden.provider().GetRef(context.Background(), hidden.src("x"), "gone")
	switch {
	case found:
		t.Error("an invisible repository reported found")
	case err == nil:
		t.Error("invisibility was reported as established absence")
	case !strings.Contains(err.Error(), "the repository itself answers 404"):
		t.Errorf("an invisible repository = %v", err)
	case !errors.Is(err, execute.ErrAmbiguousOutcome):
		t.Errorf("%v is not an ambiguous outcome", err)
	}

	// 401 and 403 are not invisibility. A rejected credential and a forbidden
	// or merely rate-limited request say nothing about the repository, so the
	// probe's own failure is surfaced instead.
	for _, tc := range []struct {
		status int
		says   string
	}{
		{401, "the credential was rejected (401)"},
		{403, "forbidden (403)"},
	} {
		refused := newFixture(t)
		refused.json("/repos/org/infra", tc.status, map[string]string{"message": "Bad credentials"})
		refused.json("/repos/org/infra/git/ref/heads/gone", 404, map[string]string{"message": "Not Found"})

		_, found, err := refused.provider().GetRef(context.Background(), refused.src("x"), "gone")
		switch {
		case found:
			t.Errorf("repo %d: reported found", tc.status)
		case err == nil:
			t.Errorf("repo %d: a refused probe was reported as established absence", tc.status)
		case strings.Contains(err.Error(), "answers 404 for this credential"):
			t.Errorf("repo %d: a refused probe was reported as invisibility: %v", tc.status, err)
		case !strings.Contains(err.Error(), tc.says):
			t.Errorf("repo %d: %v", tc.status, err)
		}
	}
}
