package execute

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/gitops"
)

// The stub speaks a reduced shape of the GitHub REST API: repository-scoped
// paths, Base64 content, create-a-reference carrying a sha, and the documented
// statuses Burn classifies on. It establishes nothing about real GitHub.

type httpProvider struct {
	base, token string
	c           *http.Client
}

func (p *httpProvider) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader = strings.NewReader("")
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	return p.c.Do(req)
}

func (p *httpProvider) ReadFile(ctx context.Context, src gitops.Source) (*File, error) {
	resp, err := p.do(ctx, http.MethodGet, "/repos/org/infra/contents/"+src.Path+"?ref="+src.Branch, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: read %s: status %d", ErrRemoteRefused, src.Path, resp.StatusCode)
	}
	var out struct{ Content, SHA, Commit string }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Content)
	if err != nil {
		return nil, fmt.Errorf("content is not base64: %w", err)
	}
	return &File{Content: decoded, BlobSHA: out.SHA, CommitSHA: out.Commit}, nil
}

func (p *httpProvider) GetRef(ctx context.Context, src gitops.Source, branch string) (string, bool, error) {
	resp, err := p.do(ctx, http.MethodGet, "/repos/org/infra/git/ref/heads/"+branch, nil)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return "", false, nil
	case http.StatusOK:
		var out struct {
			Object struct{ SHA string } `json:"object"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out.Object.SHA, true, nil
	}
	return "", false, fmt.Errorf("get ref: status %d", resp.StatusCode)
}

// ReadFileAt reads the manifest at an exact commit. Burn asks for this only
// to compare what is there with what it was authorized to write.
func (p *httpProvider) ReadFileAt(ctx context.Context, src gitops.Source, commit string) (*File, error) {
	resp, err := p.do(ctx, http.MethodGet, "/repos/org/infra/contents/"+src.Path+"?ref="+commit, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: read %s at %s: status %d", ErrRemoteRefused, src.Path, commit, resp.StatusCode)
	}
	var out struct{ Content, SHA, Commit string }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Content)
	if err != nil {
		return nil, fmt.Errorf("content is not base64: %w", err)
	}
	return &File{Content: decoded, BlobSHA: out.SHA, CommitSHA: out.Commit}, nil
}

// IsAncestor asks the comparison endpoint. GitHub's compare answer carries a
// status of identical, ahead, behind or diverged, and base is an ancestor of
// head exactly when head is ahead of it or the two are identical. This is a
// local stub and establishes nothing about the real API; the production
// provider and its wire test live in internal/github.
func (p *httpProvider) IsAncestor(ctx context.Context, src gitops.Source, ancestor, descendant string) (bool, error) {
	resp, err := p.do(ctx, http.MethodGet,
		"/repos/org/infra/compare/"+ancestor+"..."+descendant, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("compare %s...%s: status %d", ancestor, descendant, resp.StatusCode)
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	switch out.Status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	}
	return false, fmt.Errorf("compare %s...%s: unexpected status %q", ancestor, descendant, out.Status)
}

func (p *httpProvider) FindPullRequest(ctx context.Context, src gitops.Source, head string) (*PullRequest, error) {
	resp, err := p.do(ctx, http.MethodGet, "/repos/org/infra/pulls?head="+head, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("find: status %d", resp.StatusCode)
	}
	var found []PullRequest
	json.NewDecoder(resp.Body).Decode(&found)
	if len(found) == 0 {
		return nil, nil
	}
	return &found[0], nil
}

func (p *httpProvider) CreateBranch(ctx context.Context, src gitops.Source, head, baseCommit string) error {
	if baseCommit == "" {
		return fmt.Errorf("%w: create-a-reference requires a sha", ErrRemoteRefused)
	}
	resp, err := p.do(ctx, http.MethodPost, "/repos/org/infra/git/refs",
		map[string]string{"ref": "refs/heads/" + head, "sha": baseCommit})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusConflict:
		// Documented: 409 when the reference already exists. Existence is not
		// success, so it is surfaced rather than swallowed.
		return fmt.Errorf("%w: the head branch already exists", ErrRemoteConflict)
	}
	return fmt.Errorf("%w: create branch: status %d", ErrRemoteRefused, resp.StatusCode)
}

// WriteFile is conditional on the branch head, as the production provider is:
// the stub refuses when the branch has moved, so the offline suites exercise
// the same guarantee the GraphQL mutation gives.
func (p *httpProvider) WriteFile(ctx context.Context, src gitops.Source, head, message string,
	content []byte, baseBlobSHA, expectedHead string) (string, error) {

	resp, err := p.do(ctx, http.MethodPut, "/repos/org/infra/contents/"+src.Path, map[string]any{
		"message": message, "branch": head, "sha": baseBlobSHA,
		"expected_head": expectedHead,
		"content":       base64.StdEncoding.EncodeToString(content),
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return "", fmt.Errorf("%w: the file changed since it was read", ErrRemoteConflict)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("%w: write: status %d", ErrRemoteRefused, resp.StatusCode)
	}
	var out struct {
		Commit struct{ SHA string } `json:"commit"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return out.Commit.SHA, nil
}

// Compare reads the documented comparison shape: the commits head has that
// base does not, their parents, and the files touched.
func (p *httpProvider) Compare(ctx context.Context, src gitops.Source, base, head string) (*Diff, error) {
	resp, err := p.do(ctx, http.MethodGet, "/repos/org/infra/compare/"+base+"..."+head, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: compare %s...%s: status %d",
			ErrAmbiguousOutcome, base, head, resp.StatusCode)
	}
	var out struct {
		Status   string `json:"status"`
		AheadBy  int    `json:"ahead_by"`
		BehindBy int    `json:"behind_by"`
		Commits  []struct {
			SHA     string `json:"sha"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		} `json:"commits"`
		Files []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	d := &Diff{Status: out.Status, AheadBy: out.AheadBy, BehindBy: out.BehindBy,
		Complete: len(out.Files) < 300 && len(out.Commits) < 250}
	for _, c := range out.Commits {
		e := DiffCommit{SHA: c.SHA}
		for _, parent := range c.Parents {
			e.Parents = append(e.Parents, parent.SHA)
		}
		d.Commits = append(d.Commits, e)
	}
	for _, f := range out.Files {
		d.Paths = append(d.Paths, f.Filename)
	}
	if d.Complete && out.AheadBy != len(out.Commits) {
		return nil, fmt.Errorf("%w: compare %s...%s reports %d ahead and lists %d",
			ErrAmbiguousOutcome, base, head, out.AheadBy, len(out.Commits))
	}
	return d, nil
}

// RequireWriterIsolation mirrors the production contract: active restrictions
// are not exclusive isolation, so it establishes all three facts the production
// provider establishes and refuses if any is missing. It fails closed in every
// direction — missing restrictions, an unreadable answer, a withheld bypass
// list, an unidentifiable credential and a foreign bypass actor are all
// refusals.
func (p *httpProvider) RequireWriterIsolation(ctx context.Context, src gitops.Source, branch string) error {
	var rules []struct {
		Type string `json:"type"`
	}
	if err := p.read(ctx, "/repos/org/infra/rules/branches/"+branch, &rules); err != nil {
		return fmt.Errorf("%w: the rules for %s could not be established: %v", ErrNotEligible, branch, err)
	}
	have := map[string]bool{}
	for _, rule := range rules {
		have[rule.Type] = true
	}
	for _, want := range []string{"creation", "update", "deletion", "non_fast_forward"} {
		if !have[want] {
			return fmt.Errorf("%w: %s is not isolated from other writers: no %s rule",
				ErrNotEligible, branch, want)
		}
	}

	var who struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	}
	if err := p.read(ctx, "/user", &who); err != nil || who.ID == 0 || who.Type == "" {
		return fmt.Errorf("%w: exclusive writer isolation is not established for %s: the execution "+
			"credential's own identity could not be established, so no bypass actor can be shown "+
			"to be Burn: %v", ErrNotEligible, branch, err)
	}

	var sets []rulesetEntry
	// Paged, as the production provider pages: the documented completeness
	// signal is the link header, and a collection that cannot be enumerated
	// completely establishes nothing.
	for page := 1; ; page++ {
		if page > 50 {
			return fmt.Errorf("%w: exclusive writer isolation is not established for %s: the "+
				"ruleset listing never ended", ErrNotEligible, branch)
		}
		var batch []rulesetEntry
		link, err := p.readLinked(ctx, fmt.Sprintf(
			"/repos/org/infra/rulesets?includes_parents=true&per_page=100&page=%d", page), &batch)
		if err != nil {
			return fmt.Errorf("%w: exclusive writer isolation is not established for %s: page %d "+
				"of the repository's rulesets could not be listed: %v",
				ErrNotEligible, branch, page, err)
		}
		sets = append(sets, batch...)
		if !strings.Contains(link, `rel="next"`) {
			break
		}
	}
	mine := 0
	for _, set := range sets {
		if set.Enforcement != "active" || set.Target != "branch" {
			continue
		}
		if set.Bypass == nil {
			return fmt.Errorf("%w: exclusive writer isolation is not established for %s: who may "+
				"bypass ruleset %d is not visible to this credential, and active restrictions are "+
				"not exclusive isolation", ErrNotEligible, branch, set.ID)
		}
		for _, actor := range *set.Bypass {
			switch {
			case actor.ActorID == nil || actor.ActorType != who.Type || *actor.ActorID != who.ID:
				return fmt.Errorf("%w: exclusive writer isolation is not established for %s: a "+
					"foreign bypass actor (%s) may bypass ruleset %d",
					ErrNotEligible, branch, actor.ActorType, set.ID)
			case actor.BypassMode != "always":
				return fmt.Errorf("%w: exclusive writer isolation is not established for %s: "+
					"Burn's bypass of ruleset %d is %q, which does not permit the direct push "+
					"Burn makes", ErrNotEligible, branch, set.ID, actor.BypassMode)
			default:
				mine++
			}
		}
	}
	if mine == 0 {
		return fmt.Errorf("%w: exclusive writer isolation is not established for %s: no ruleset "+
			"lists Burn as a bypass actor, so Burn may not write to the branch either",
			ErrNotEligible, branch)
	}
	return nil
}

type rulesetEntry struct {
	ID          int64  `json:"id"`
	Target      string `json:"target"`
	Enforcement string `json:"enforcement"`
	Bypass      *[]struct {
		ActorID    *int64 `json:"actor_id"`
		ActorType  string `json:"actor_type"`
		BypassMode string `json:"bypass_mode"`
	} `json:"bypass_actors"`
}

func (p *httpProvider) read(ctx context.Context, path string, out any) error {
	_, err := p.readLinked(ctx, path, out)
	return err
}

// readLinked is read plus the response's link header, which is the documented
// signal that a paginated collection is complete. The header is read and
// never dereferenced.
func (p *httpProvider) readLinked(ctx context.Context, path string, out any) (string, error) {
	resp, err := p.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %d", path, resp.StatusCode)
	}
	return resp.Header.Get("Link"), json.NewDecoder(resp.Body).Decode(out)
}

func (p *httpProvider) ClosePullRequest(ctx context.Context, src gitops.Source,
	want PullRequestIdentity) (*PullRequest, bool, error) {

	path := "/repos/org/infra/pulls/" + strconv.Itoa(want.Number)
	resp, err := p.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, false, err
	}
	var before PullRequest
	json.NewDecoder(resp.Body).Decode(&before)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("%w: read request %d: status %d",
			ErrAmbiguousOutcome, want.Number, resp.StatusCode)
	}
	if before.Merged {
		return nil, false, fmt.Errorf("%w: request %d is merged", ErrNotEligible, want.Number)
	}
	if err := sameAtClose(&before, want, src); err != nil {
		return nil, false, err
	}
	if before.Closed {
		return &before, false, nil
	}

	resp, err = p.do(ctx, http.MethodPatch, path, map[string]string{"state": "closed"})
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var out PullRequest
		json.NewDecoder(resp.Body).Decode(&out)
		if out.Merged || !out.Closed {
			return nil, true, fmt.Errorf("%w: request %d is not closed after a close",
				ErrAmbiguousOutcome, want.Number)
		}
		return &out, true, nil
	case http.StatusUnprocessableEntity:
		return nil, true, fmt.Errorf("%w: close refused", ErrRemoteRefused)
	case http.StatusConflict:
		return nil, true, fmt.Errorf("%w: the request moved", ErrRemoteConflict)
	}
	return nil, true, fmt.Errorf("%w: close: status %d", ErrAmbiguousOutcome, resp.StatusCode)
}

// sameAtClose mirrors the real provider's check at its final read.
func sameAtClose(got *PullRequest, want PullRequestIdentity, src gitops.Source) error {
	switch {
	case got.Number != want.Number:
		return fmt.Errorf("%w: read %d, got %d", ErrAmbiguousOutcome, want.Number, got.Number)
	case got.URL == "" || got.URL != want.URL:
		return fmt.Errorf("%w: request %d is at %q, not %q", ErrNotEligible, want.Number, got.URL, want.URL)
	case got.Head == "" || got.Head != want.Head:
		return fmt.Errorf("%w: request %d is from %q, not %q", ErrNotEligible, want.Number, got.Head, want.Head)
	case got.HeadSHA == "" || got.HeadSHA != want.HeadSHA:
		return fmt.Errorf("%w: request %d is at %q, not %q", ErrNotEligible, want.Number, got.HeadSHA, want.HeadSHA)
	case got.Base == "" || got.Base != src.Branch:
		return fmt.Errorf("%w: request %d targets %q, not %q", ErrNotEligible, want.Number, got.Base, src.Branch)
	case got.RepoURL == "":
		return fmt.Errorf("%w: request %d names no repository", ErrNotEligible, want.Number)
	}
	return nil
}

func (p *httpProvider) OpenPullRequest(ctx context.Context, src gitops.Source, head, title, body string) (*PullRequest, error) {
	resp, err := p.do(ctx, http.MethodPost, "/repos/org/infra/pulls",
		map[string]string{"head": head, "base": src.Branch, "title": title, "body": body})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		var out PullRequest
		json.NewDecoder(resp.Body).Decode(&out)
		return &out, nil
	case http.StatusUnprocessableEntity:
		return nil, fmt.Errorf("%w: a pull request may already exist for this head", ErrRemoteRefused)
	}
	return nil, fmt.Errorf("%w: open: status %d", ErrAmbiguousOutcome, resp.StatusCode)
}

type recorded struct{ Method, Path, Body, Auth string }

// commit is one node of the stub's history, which exists so ancestry and
// content can be asked about an exact commit rather than inferred from a name.
type commit struct {
	parent  string
	content string
}

type stub struct {
	mu       sync.Mutex
	requests []recorded

	file     string
	blobSHA  string
	baseSHA  string
	refs     map[string]string
	commits  map[string]commit
	nextSHA  int
	prs      map[string]PullRequest
	nextPR   int
	emptyPR  bool
	noCommit bool

	// changed records which paths each commit touched, so a comparison can
	// answer the scope question the way the real endpoint does.
	changed map[string][]string

	failOpenPR    bool
	refuseOpenPR  bool
	refuseClose   bool
	failClose     bool
	closes        int
	badClose      func(*PullRequest)
	closeRace     func()
	findRace      func()
	failWrite     bool
	failCreateRef bool
	refExists     bool
	moveAfterRead bool
	findPRErr     bool
	getRefErr     bool
	readAtErr     bool
	compareErr    bool
	badPR         func(*PullRequest)

	// alsoChanges makes the next write touch a second path, which is what a
	// commit carrying somebody else's edit alongside Burn's looks like.
	alsoChanges string
	// compareCapped makes the comparison report at the documented 300-file
	// cap, where nothing about scope is established.
	compareCapped        bool
	compareAheadMismatch bool
	rulesMissing         []string
	rulesErr             bool
	// bypassHidden withholds the ruleset's bypass list, which is what GitHub
	// does for a credential without write access to the ruleset. It is the
	// ordinary production case.
	bypassHidden  bool
	bypassForeign bool
	bypassMode    string
	identityErr   bool
	rulesetsErr   bool
	// rulesetsTruncated offers a further page that cannot be read, so the
	// collection is enumerable but not completely.
	rulesetsTruncated bool
	// pushAfterCreate moves the operation branch the moment it is created,
	// which is another writer pushing between the branch and the write.
	pushAfterCreate bool
	// extraCommit puts somebody else's commit between the branch head and
	// Burn's. The write still descends from the authorized base, which is
	// exactly what makes ancestry an insufficient check.
	extraCommit  bool
	corruptWrite string
}

func newStub(t *testing.T, manifest string) (*stub, *httpProvider) {
	t.Helper()
	s := &stub{file: manifest, blobSHA: "blob-1", baseSHA: "commit-base",
		refs: map[string]string{}, prs: map[string]PullRequest{}, nextPR: 41,
		commits: map[string]commit{"commit-base": {content: manifest}},
		changed: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return s, &httpProvider{base: srv.URL, token: "synthetic-token", c: srv.Client()}
}

// setContentAt rewrites what a commit holds, so a test can put something other
// than the authorized change at the right address.
// prByNumber finds a request by the number in a /pulls/{n} path. The caller
// holds the lock.
func (s *stub) prByNumber(path string) (string, PullRequest, bool) {
	n, err := strconv.Atoi(path[strings.LastIndex(path, "/")+1:])
	if err != nil {
		return "", PullRequest{}, false
	}
	for head, p := range s.prs {
		if p.Number == n {
			return head, p, true
		}
	}
	return "", PullRequest{}, false
}

func (s *stub) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

func (s *stub) setContentAt(sha, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.commits[sha]
	c.content = content
	s.commits[sha] = c
}

func (s *stub) detach(sha, parent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.commits[sha]
	c.parent = parent
	s.commits[sha] = c
	if _, ok := s.commits[parent]; !ok {
		s.commits[parent] = commit{}
	}
}

// advanceBase moves the base branch to a new commit holding what the source
// holds now, which is what merging a request does. A rollback reads the
// source after that, so its base commit is later than the forward
// operation's.
func (s *stub) advanceBase(sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits[sha] = commit{parent: s.baseSHA, content: s.file}
	s.changed[sha] = []string{"apps/api.json"}
	s.baseSHA = sha
}

func (s *stub) headOf(branch string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refs[branch]
}

func (s *stub) mutatePR(head string, f func(*PullRequest)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prs[head]
	f(&p)
	s.prs[head] = p
}

// descends walks the parent chain. The stub holds the whole graph, so this is
// an exact answer about the stub, not an approximation of a real host.
func (s *stub) descends(ancestor, descendant string) bool {
	for at := descendant; at != ""; {
		if at == ancestor {
			return true
		}
		c, ok := s.commits[at]
		if !ok {
			return false
		}
		at = c.parent
	}
	return false
}

func (s *stub) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, recorded{r.Method, r.URL.RequestURI(), string(raw), r.Header.Get("Authorization")})
	s.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
		// A ref that names a commit the stub holds is read at that commit;
		// anything else is read as the base branch, which is what Burn's
		// pre-dispatch read asks for.
		ref := r.URL.Query().Get("ref")
		s.mu.Lock()
		c, isCommit := s.commits[ref]
		s.mu.Unlock()
		if isCommit {
			if s.readAtErr {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{
				"content": base64.StdEncoding.EncodeToString([]byte(c.content)),
				"sha":     "blob@" + ref, "commit": ref,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{
			"content": base64.StdEncoding.EncodeToString([]byte(s.file)),
			"sha":     s.blobSHA, "commit": s.baseSHA,
		})
		if s.moveAfterRead {
			s.mu.Lock()
			s.blobSHA = "blob-moved"
			s.mu.Unlock()
		}

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/compare/"):
		if s.compareErr {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		spec := strings.TrimPrefix(r.URL.Path, "/repos/org/infra/compare/")
		parts := strings.SplitN(spec, "...", 2)
		if len(parts) != 2 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		status := "diverged"
		switch {
		case parts[0] == parts[1]:
			status = "identical"
		case s.descends(parts[0], parts[1]):
			status = "ahead"
		case s.descends(parts[1], parts[0]):
			status = "behind"
		}
		// The commits head has that base does not, oldest first, each with its parent,
		// and the paths they touched: the shape the documented comparison returns.
		var chain []map[string]any
		files := map[string]bool{}
		if status == "ahead" {
			var walk []string
			for at := parts[1]; at != "" && at != parts[0]; {
				walk = append(walk, at)
				at = s.commits[at].parent
			}
			for i := len(walk) - 1; i >= 0; i-- {
				sha := walk[i]
				parents := []map[string]string{}
				if psha := s.commits[sha].parent; psha != "" {
					parents = append(parents, map[string]string{"sha": psha})
				}
				chain = append(chain, map[string]any{"sha": sha, "parents": parents})
				for _, f := range s.changed[sha] {
					files[f] = true
				}
			}
		}
		capped := s.compareCapped
		mismatch := s.compareAheadMismatch
		s.mu.Unlock()

		list := []map[string]string{}
		for f := range files {
			list = append(list, map[string]string{"filename": f, "status": "modified"})
		}
		if capped {
			// At the documented cap the real endpoint simply stops. Nothing
			// says it did.
			for len(list) < 300 {
				list = append(list, map[string]string{
					"filename": fmt.Sprintf("filler-%d.yaml", len(list)), "status": "modified"})
			}
		}
		ahead := len(chain)
		if mismatch {
			ahead++
		}
		json.NewEncoder(w).Encode(map[string]any{
			"status": status, "ahead_by": ahead, "behind_by": 0,
			"total_commits": len(chain),
			"base_commit":   map[string]string{"sha": parts[0]},
			"commits":       chain, "files": list,
		})

	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
		if s.failWrite {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var in map[string]any
		json.Unmarshal(raw, &in)
		if in["sha"] != s.blobSHA {
			w.WriteHeader(http.StatusConflict)
			return
		}
		// The expected-head condition: the branch must still be where the
		// authorization says it was.
		branch, _ := in["branch"].(string)
		s.mu.Lock()
		at, created := s.refs[branch]
		s.mu.Unlock()
		if !created || at != in["expected_head"] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		content, _ := base64.StdEncoding.DecodeString(in["content"].(string))
		written := strings.TrimPrefix(r.URL.Path, "/repos/org/infra/contents/")
		s.mu.Lock()
		s.nextSHA++
		sha := fmt.Sprintf("commit-%d", s.nextSHA)
		s.file = string(content)
		s.blobSHA = "blob-2"
		parent := s.refs[branch]
		if s.extraCommit {
			between := sha + "-between"
			s.commits[between] = commit{parent: parent, content: s.commits[parent].content}
			s.changed[between] = []string{"infra/unrelated.yaml"}
			parent = between
		}
		stored := string(content)
		if s.corruptWrite != "" {
			stored = s.corruptWrite
		}
		s.commits[sha] = commit{parent: parent, content: stored}
		s.changed[sha] = []string{written}
		if s.alsoChanges != "" {
			s.changed[sha] = append(s.changed[sha], s.alsoChanges)
		}
		s.refs[branch] = sha
		s.mu.Unlock()
		if s.noCommit {
			// A provider that accepts the write and names no commit.
			json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": ""}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": sha}})

	case r.Method == http.MethodGet && r.URL.Path == "/user":
		if s.identityErr {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": 4242, "login": "burn-bot", "type": "User"})

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/rulesets"):
		if s.rulesetsErr {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if s.rulesetsTruncated && strings.HasSuffix(r.URL.Path, "/rulesets") {
			page := r.URL.Query().Get("page")
			if page != "" && page != "1" {
				// The further page the first one promised cannot be read, so
				// the collection is enumerable but not completely.
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Link",
				`<https://api.github.com/repos/org/infra/rulesets?page=2>; rel="next"`)
		}
		set := map[string]any{
			"id": 7, "name": "burn operation branches", "target": "branch",
			"source_type": "Repository", "source": "org/infra", "enforcement": "active",
			"current_user_can_bypass": "always",
		}
		if !s.bypassHidden {
			mode := s.bypassMode
			if mode == "" {
				mode = "always"
			}
			actors := []map[string]any{{"actor_id": 4242, "actor_type": "User", "bypass_mode": mode}}
			if s.bypassForeign {
				actors = append(actors,
					map[string]any{"actor_id": 99, "actor_type": "Team", "bypass_mode": "always"})
			}
			set["bypass_actors"] = actors
		}
		if strings.HasSuffix(r.URL.Path, "/rulesets") {
			json.NewEncoder(w).Encode([]map[string]any{set})
			return
		}
		json.NewEncoder(w).Encode(set)

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/rules/branches/"):
		if s.rulesErr {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		skip := map[string]bool{}
		for _, m := range s.rulesMissing {
			skip[m] = true
		}
		out := []map[string]string{}
		for _, t := range []string{"creation", "update", "deletion", "non_fast_forward"} {
			if !skip[t] {
				out = append(out, map[string]string{"type": t})
			}
		}
		json.NewEncoder(w).Encode(out)

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/"):
		if s.getRefErr {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/repos/org/infra/git/ref/heads/")
		s.mu.Lock()
		sha, ok := s.refs[name]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": sha}})

	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/git/refs"):
		if s.failCreateRef {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var in map[string]string
		json.Unmarshal(raw, &in)
		name := strings.TrimPrefix(in["ref"], "refs/heads/")
		s.mu.Lock()
		_, exists := s.refs[name]
		if !exists {
			s.refs[name] = in["sha"]
			if s.pushAfterCreate {
				// Another writer gets there first. The branch is no longer
				// where the authorization says it is.
				foreign := "commit-foreign"
				s.commits[foreign] = commit{parent: in["sha"], content: s.file}
				s.changed[foreign] = []string{"infra/unrelated.yaml"}
				s.refs[name] = foreign
			}
		}
		s.mu.Unlock()
		if exists {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusCreated)

	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/pulls/"):
		if s.refuseClose {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if s.failClose {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		s.closes++
		head, p, ok := s.prByNumber(r.URL.Path)
		if ok {
			p.Closed = true
			s.prs[head] = p
		}
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if s.badClose != nil {
			s.badClose(&p)
		}
		json.NewEncoder(w).Encode(p)

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls/"):
		if s.closeRace != nil {
			race := s.closeRace
			s.closeRace = nil
			race()
		}
		s.mu.Lock()
		_, p, ok := s.prByNumber(r.URL.Path)
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(p)

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls"):
		if s.findRace != nil {
			race := s.findRace
			s.findRace = nil
			race()
		}
		if s.findPRErr {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		head := r.URL.Query().Get("head")
		s.mu.Lock()
		p, ok := s.prs[head]
		s.mu.Unlock()
		if !ok {
			w.Write([]byte("[]"))
			return
		}
		json.NewEncoder(w).Encode([]PullRequest{p})

	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/pulls"):
		if s.refuseOpenPR {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if s.failOpenPR {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var in map[string]string
		json.Unmarshal(raw, &in)
		s.mu.Lock()
		s.nextPR++
		p := PullRequest{Number: s.nextPR, URL: fmt.Sprintf("https://pr.invalid/%d", s.nextPR),
			Head: in["head"], Base: in["base"], RepoURL: "https://git.synthetic.invalid/org/infra",
			HeadSHA: s.refs[in["head"]], Files: []string{"apps/api.json"}, FilesComplete: true}
		if s.badPR != nil {
			s.badPR(&p)
		}
		s.prs[in["head"]] = p
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		if s.emptyPR {
			w.Write([]byte("null"))
			return
		}
		json.NewEncoder(w).Encode(p)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *stub) seen(method, contains string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if r.Method == method && strings.Contains(r.Path, contains) {
			n++
		}
	}
	return n
}

func (s *stub) lastBody(method, contains string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.requests) - 1; i >= 0; i-- {
		if s.requests[i].Method == method && strings.Contains(s.requests[i].Path, contains) {
			return s.requests[i].Body
		}
	}
	return ""
}

func (s *stub) mutations() int {
	return s.seen("POST", "/git/refs") + s.seen("PUT", "/contents/") + s.seen("POST", "/pulls")
}
