// Package github implements execute.Provider over the REST API directly, in
// eight calls.
//
// Four documented behaviours it guards against: a blob sha is not a
// branch-level compare-and-swap; content over 1 MB returns empty with encoding
// "none" rather than an error; a changed-file list is capped at 3000 entries
// silently; and a request that times out after the server accepted it still
// changed the world.
//
// Verified against docs.github.com (REST API version 2022-11-28) on 2026-12-14;
// citations are at each call.
package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
)

const apiVersion = "2022-11-28"

// maxPullRequestFiles is GitHub's documented cap: "Responses include a
// maximum of 3000 files." At the cap the list may be truncated.
const maxPullRequestFiles = 3000

// perPage is the documented maximum page size.
const perPage = 100

// maxManifestBytes bounds what Burn will decode. GitHub returns content
// inline only up to 1 MB; above that the content field is empty and the
// encoding is "none".
const maxManifestBytes = 1 << 20

var (
	// ErrConfig is a mistake in how the provider was constructed, found before
	// any request is made.
	ErrConfig = errors.New("github provider configuration")
	// ErrDestination means a source does not name a repository this provider may
	// talk to. Nothing was sent.
	ErrDestination = errors.New("destination is not permitted")
	// errNotSent marks the failures inside call that happen before the request is
	// dispatched. The GraphQL write needs that distinction: a dispatched mutation
	// can never be reported as "nothing changed".
	errNotSent = errors.New("the request was not dispatched")
)

// apiHost and repoHost are fixed: github.com only. A configurable API base
// would let the repository a mapping names and the installation receiving the
// credential drift apart. Tests reach the host by replacing the transport.
const (
	apiHost  = "api.github.com"
	apiBase  = "https://" + apiHost
	repoHost = "github.com"
)

// Secret holds a credential and refuses to render it. String, GoString and
// MarshalJSON cover %v, %+v, %#v and JSON encoding, which would otherwise print
// a plain string.
type Secret struct{ v string }

func NewSecret(v string) Secret { return Secret{v: v} }

// Expose is the only way out.
func (s Secret) Expose() string { return s.v }

func (s Secret) Empty() bool { return strings.TrimSpace(s.v) == "" }

// String, GoString and MarshalJSON are the three renderings Go performs.
// Neither a length nor a prefix is reported: both are information about a
// secret.
func (s Secret) String() string {
	if s.Empty() {
		return "(absent)"
	}
	return "(redacted)"
}

func (s Secret) GoString() string { return "github.Secret" + s.String() }

func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// Config is what an operator supplies. It is never read from a plan, a model
// or a run record.
type Config struct {
	Token Secret
	// Timeout bounds one request. Zero means thirty seconds.
	Timeout time.Duration
}

// Defined on Config as well as on Secret: %#v on a struct does not
// necessarily route through a field's GoStringer.
func (c Config) String() string {
	return fmt.Sprintf("github.Config{Token:%s, Timeout:%s}", c.Token, c.Timeout)
}

func (c Config) GoString() string { return c.String() }

func (c Config) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Token   string `json:"token"`
		Timeout string `json:"timeout"`
	}{c.Token.String(), c.Timeout.String()})
}

// Provider talks to github.com. Every field is unexported and set once in
// New, so a provider cannot be repointed after construction.
type Provider struct {
	token  Secret
	client *http.Client
}

func New(cfg Config) (*Provider, error) {
	if cfg.Token.Empty() {
		return nil, fmt.Errorf("%w: no credential", ErrConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &Provider{
		token: cfg.Token,
		client: &http.Client{
			Timeout: timeout,
			// Redirects are refused outright. Each kind moves the credential away
			// from the authorized destination, and even a same-host 301 can change
			// the resource or the method.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("%w: refusing a redirect to %s://%s%s",
					ErrDestination, req.URL.Scheme, req.URL.Host, req.URL.Path)
			},
		},
	}, nil
}

// Defined on both the value and the pointer, since either can be the operand
// of a verb that would otherwise reach the credential.
func (p Provider) String() string { return "github provider for " + apiHost }

func (p Provider) GoString() string { return p.String() }

func (p Provider) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Provider string `json:"provider"`
		Host     string `json:"host"`
	}{"github", apiHost})
}

// redact is a backstop, not the mechanism: Burn does not echo remote
// diagnostic text at all (see describeStatus), because replacing an exact
// string cannot catch a value returned base64-encoded or split across fields.
func (p *Provider) redact(text string) string {
	if p.token.Empty() {
		return text
	}
	return strings.ReplaceAll(text, p.token.Expose(), "[redacted]")
}

// errorf builds every error this package returns, so redaction is structural.
func (p *Provider) errorf(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if cleaned := p.redact(err.Error()); cleaned != err.Error() {
		// Rebuild rather than wrap, so the sentinel survives and the text does
		// not carry the secret.
		return fmt.Errorf("%w: %s", sentinelOf(err), strings.TrimPrefix(cleaned,
			sentinelOf(err).Error()+": "))
	}
	return err
}

// sentinelOf finds the classification an error carries, so errorf can rebuild
// it without losing what callers match on.
func sentinelOf(err error) error {
	for _, s := range []error{execute.ErrRemoteConflict, execute.ErrRemoteRefused,
		execute.ErrAmbiguousOutcome, ErrDestination, ErrConfig} {
		if errors.Is(err, s) {
			return s
		}
	}
	return errors.New("github")
}

type repo struct {
	owner string
	name  string
	host  string
}

func (r repo) path() string { return "/repos/" + r.owner + "/" + r.name }

// htmlURL is the repository this provider addressed, rebuilt from the parsed
// owner and name rather than from any response.
func (r repo) htmlURL() string { return "https://" + r.host + "/" + r.owner + "/" + r.name }

// parseRepo turns a mapping's repository URL into an owner and a name. It runs
// before every call and stands between an operator-controlled mapping and the
// credential reaching another host, so it refuses rather than canonicalises: a
// host other than github.com, a scheme other than https, userinfo, a port, a
// query, a fragment, or a path that is not two non-empty segments.
//
// Only lower-casing the host and dropping one trailing ".git" are safe; neither
// changes which repository is meant.
func (p *Provider) parseRepo(raw string) (repo, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		// Neither the value nor url.Error is quoted: a URL can carry a credential in
		// userinfo and url.Error embeds the whole input. The length identifies the
		// setting without reproducing it.
		return repo{}, p.errorf("%w: the configured repository url (%d characters) could not be "+
			"parsed, and an unparseable value cannot be shown to be free of an embedded "+
			"credential, so it is not quoted back", ErrDestination, len(trimmed))
	}
	switch {
	case u.Scheme != "https":
		return repo{}, p.errorf("%w: %q is not https", ErrDestination, describeURL(raw))
	case u.User != nil:
		return repo{}, p.errorf("%w: %q carries credentials in the url", ErrDestination, describeURL(raw))
	case u.Port() != "":
		return repo{}, p.errorf("%w: %q names a port; %s is reached on the default one",
			ErrDestination, describeURL(raw), repoHost)
	case u.RawQuery != "" || u.ForceQuery:
		return repo{}, p.errorf("%w: %q carries a query string", ErrDestination, describeURL(raw))
	case u.Fragment != "" || u.RawFragment != "":
		return repo{}, p.errorf("%w: %q carries a fragment", ErrDestination, describeURL(raw))
	case u.Opaque != "":
		return repo{}, p.errorf("%w: %q is not a hierarchical url", ErrDestination, describeURL(raw))
	}
	host := strings.ToLower(u.Hostname())
	if host != repoHost {
		// describeURL, not raw: every refusal here goes through the redacting
		// form.
		return repo{}, p.errorf("%w: %q is on %q; this provider reaches %s only",
			ErrDestination, describeURL(raw), sanitize(host), repoHost)
	}

	path := strings.TrimSuffix(strings.Trim(u.EscapedPath(), "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return repo{}, p.errorf("%w: %q does not name one owner and one repository",
			ErrDestination, describeURL(raw))
	}
	owner, name := parts[0], parts[1]
	if err := segment(owner, "owner"); err != nil {
		return repo{}, p.errorf("%w: %q: %v", ErrDestination, describeURL(raw), err)
	}
	if err := segment(name, "repository"); err != nil {
		return repo{}, p.errorf("%w: %q: %v", ErrDestination, describeURL(raw), err)
	}
	return repo{owner: owner, name: name, host: host}, nil
}

// objectID checks an immutable Git object identifier: 40 lower-case hex
// characters for SHA-1 or 64 for SHA-256. Abbreviations, branches and tags are
// mutable, and every use here must mean exactly one commit.
func objectID(id, what string) error {
	if len(id) != 40 && len(id) != 64 {
		return fmt.Errorf("the %s %q is not a git object id (40 or 64 hexadecimal characters)",
			what, sanitize(id))
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("the %s %q is not lower-case hexadecimal", what, sanitize(id))
		}
	}
	return nil
}

// checkPath is applied to every read and write of repository content. A path
// that climbs out of the repository, is absolute, or is empty is refused
// before a server can interpret it differently.
func checkPath(path string) error {
	switch {
	case strings.TrimSpace(path) == "":
		return fmt.Errorf("no manifest path")
	case strings.HasPrefix(path, "/"):
		return fmt.Errorf("the path %q is absolute", sanitize(path))
	case len(path) > 1024:
		return fmt.Errorf("the path is %d characters long", len(path))
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return fmt.Errorf("the path %q contains %q", sanitize(path), seg)
		}
	}
	return nil
}

// describeURL is how a repository URL appears in an error. Userinfo is
// removed before anything is printed, since https://user:token@host/owner/repo
// is a form people paste.
func describeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		// A value that does not parse is not shown at all: the parse failing
		// is what makes it impossible to show the value carries no credential.
		return "[unparseable url]"
	}
	if u.User == nil {
		return sanitizeURL(raw)
	}
	u.User = url.User("[redacted]")
	return sanitizeURL(u.String())
}

func sanitizeURL(raw string) string {
	const limit = 200
	var b strings.Builder
	for _, r := range raw {
		if b.Len() >= limit {
			b.WriteString("...")
			break
		}
		if r == ' ' || (r > 0x20 && r < 0x7f) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

// segment checks one path component against what GitHub permits in an owner
// or repository name. An escape, a dot segment or a surviving slash is
// refused rather than passed to a server to interpret.
func segment(s, what string) error {
	switch {
	case s == "":
		return fmt.Errorf("the %s is empty", what)
	case s == "." || s == "..":
		return fmt.Errorf("the %s is %q", what, s)
	case len(s) > 100:
		return fmt.Errorf("the %s is %d characters long", what, len(s))
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("the %s contains %q, which GitHub does not permit", what, string(c))
		}
	}
	return nil
}

// call makes one request and returns the decoded body. The error it returns
// is already classified, and the credential appears only in the header.
func (p *Provider) call(ctx context.Context, method, path string, body, out any) (int, error) {
	status, _, err := p.callLinked(ctx, method, path, body, out)
	return status, err
}

// callLinked is call plus the response's link header, whose documented
// completeness signal the ruleset enumeration needs. call delegates here, so
// there is one request path.
//
// The header is read and never dereferenced: following a URL from it would send
// the credential to a destination the server chose.
func (p *Provider) callLinked(ctx context.Context, method, path string, body, out any) (int, string, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, "", p.errorf("%w: encode request: %v", errNotSent, err)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, reader)
	if err != nil {
		return 0, "", p.errorf("%w: build request: %v", errNotSent, err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token.Expose())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, "", p.transportError(method, path, err)
	}
	defer resp.Body.Close()
	link := resp.Header.Get("Link")

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, link, p.errorf("%w: %s %s: reading the response failed after the "+
			"server answered, so what it did is unknown: %v",
			execute.ErrAmbiguousOutcome, method, safe(path), err)
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, link, p.statusError(method, path, resp.StatusCode, payload)
	}
	if out != nil && len(payload) > 0 {
		if err := json.Unmarshal(payload, out); err != nil {
			return resp.StatusCode, link, p.errorf("%w: %s %s: the response could not be read as "+
				"the documented shape: %v", execute.ErrAmbiguousOutcome, method, safe(path), err)
		}
	}
	return resp.StatusCode, link, nil
}

// transportError classifies a request that never got an answer. A mutation
// that timed out may have happened; reads are classified the same way rather
// than as clean failures.
func (p *Provider) transportError(method, path string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return p.errorf("%w: %s %s did not complete; if the server had already accepted it, it "+
			"happened: %v", execute.ErrAmbiguousOutcome, method, safe(path), err)
	case errors.Is(err, ErrDestination):
		// A refused redirect. The url it names is the server's, so it is
		// redacted like any other remote text.
		return p.errorf("%w", err)
	}
	return p.errorf("%w: %s %s: %v", execute.ErrAmbiguousOutcome, method, safe(path), err)
}

// statusError maps a documented status onto Burn's three outcomes.
//
//	401, 403, 404, 422  the server decided; this request changed nothing
//	409                 a documented conflict; this request changed nothing
//	5xx, anything else  unknown — the server may have acted before failing
func (p *Provider) statusError(method, path string, status int, _ []byte) error {
	kind := execute.ErrAmbiguousOutcome
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden,
		status == http.StatusNotFound, status == http.StatusConflict:
		kind = execute.ErrRemoteConflict
	case status == http.StatusUnprocessableEntity:
		kind = execute.ErrRemoteRefused
	}
	return p.errorf("%w: %s %s: %s", kind, method, safe(path), describeStatus(status))
}

// describeStatus is Burn's own description of a documented status. The
// server's text is not quoted: echoing it means accepting arbitrary remote
// input into Burn's errors and then trying to make it safe.
func describeStatus(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "the credential was rejected (401)"
	case http.StatusForbidden:
		return "forbidden (403) — the credential lacks the required permission, or a rate or " +
			"secret-scanning limit applies"
	case http.StatusNotFound:
		return "not found (404) — the repository, path or reference does not exist, or the " +
			"credential cannot see it"
	case http.StatusConflict:
		return "conflict (409)"
	case http.StatusUnprocessableEntity:
		return "rejected (422)"
	case http.StatusTooManyRequests:
		// Documented rate limiting. Described here, but statusError does not
		// list it among the statuses that mean the request changed nothing.
		return "rate limited (429)"
	}
	if status >= 500 {
		return fmt.Sprintf("the server failed (%d); whether it acted first is unknown", status)
	}
	return fmt.Sprintf("unexpected status %d", status)
}

// sanitize bounds and flattens a remote field value before it appears in an
// error. Burn names the occasional remote-controlled field — a type, a
// status, a path — and this keeps one short and enum-shaped.
func sanitize(value string) string {
	const limit = 64
	var b strings.Builder
	for _, r := range value {
		if b.Len() >= limit {
			b.WriteString("...")
			break
		}
		if r == ' ' || (r > 0x20 && r < 0x7f) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

// safe is what a path looks like in an error. Query strings can carry a
// caller-supplied branch name; the path alone says which call failed.
func safe(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}

func escape(s string) string { return url.PathEscape(s) }

// ReadFile returns the manifest at the branch head, pinned to the commit it was
// read at. Two calls: the contents endpoint returns a blob sha rather than the
// branch's commit, so the head is resolved first.
func (p *Provider) ReadFile(ctx context.Context, src gitops.Source) (*execute.File, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, err
	}
	commit, found, err := p.ref(ctx, r, src.Branch)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, p.errorf("%w: %s has no branch %q", execute.ErrRemoteConflict, src.RepoURL, src.Branch)
	}
	return p.contentsAt(ctx, r, src.Path, commit)
}

func (p *Provider) ReadFileAt(ctx context.Context, src gitops.Source, commit string) (*execute.File, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, err
	}
	if err := objectID(commit, "commit"); err != nil {
		// Reading "at a ref" would read at whatever that ref means now.
		return nil, p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}
	return p.contentsAt(ctx, r, src.Path, commit)
}

// contentsResponse is the documented file shape of GET
// /repos/{owner}/{repo}/contents/{path}.
type contentsResponse struct {
	Type     string `json:"type"`
	Encoding string `json:"encoding"`
	Size     int64  `json:"size"`
	Path     string `json:"path"`
	SHA      string `json:"sha"`
	Content  string `json:"content"`
}

func (p *Provider) contentsAt(ctx context.Context, r repo, path, ref string) (*execute.File, error) {
	if err := checkPath(path); err != nil {
		return nil, p.errorf("%w: %v", ErrDestination, err)
	}
	var out contentsResponse
	status, err := p.call(ctx, http.MethodGet,
		r.path()+"/contents/"+escapePath(path)+"?ref="+url.QueryEscape(ref), nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, p.errorf("%w: reading %s at %s answered %d, not 200",
			execute.ErrAmbiguousOutcome, path, ref, status)
	}

	// The response has to be about the path asked for, and path is a
	// required field of the documented shape, so an omission is refused as
	// firmly as a mismatch.
	if out.Path != path {
		return nil, p.errorf("%w: the response for %s at %s is about %q",
			execute.ErrAmbiguousOutcome, path, ref, sanitize(out.Path))
	}
	switch {
	case out.Type != "file":
		return nil, p.errorf("%w: %s at %s is a %q, not a file",
			execute.ErrRemoteConflict, path, ref, out.Type)
	case out.SHA == "":
		return nil, p.errorf("%w: %s at %s came back with no blob identity",
			execute.ErrAmbiguousOutcome, path, ref)
	case out.Encoding == "none":
		// Documented: between 1 MB and 100 MB the content field is empty and
		// the encoding is "none". Decoding that would produce an empty manifest.
		return nil, p.errorf("%w: %s at %s is %d bytes; GitHub returns no inline content above 1 MB, "+
			"so Burn cannot read it", execute.ErrRemoteConflict, path, ref, out.Size)
	case out.Encoding != "base64":
		return nil, p.errorf("%w: %s at %s came back with encoding %q, which Burn does not decode",
			execute.ErrRemoteConflict, path, ref, out.Encoding)
	case out.Size > maxManifestBytes:
		return nil, p.errorf("%w: %s at %s is %d bytes, above the %d Burn will rewrite",
			execute.ErrRemoteConflict, path, ref, out.Size, maxManifestBytes)
	}

	// GitHub wraps base64 at 60 columns and StdEncoding is strict about
	// newlines.
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, p.errorf("%w: %s at %s did not decode as base64: %v",
			execute.ErrAmbiguousOutcome, path, ref, err)
	}
	// The documented size and what arrived are two statements about the
	// same file; a disagreement means one of them is about something else.
	if int64(len(decoded)) != out.Size {
		return nil, p.errorf("%w: %s at %s reports %d bytes and decoded to %d",
			execute.ErrAmbiguousOutcome, path, ref, out.Size, len(decoded))
	}
	return &execute.File{Content: decoded, BlobSHA: out.SHA, CommitSHA: ref}, nil
}

// escapePath escapes each segment but keeps the separators, so a path reaches
// the API as a path rather than one escaped blob.
func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = escape(part)
	}
	return strings.Join(parts, "/")
}

func (p *Provider) GetRef(ctx context.Context, src gitops.Source, branch string) (string, bool, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return "", false, err
	}
	return p.ref(ctx, r, branch)
}

type refResponse struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA  string `json:"sha"`
		Type string `json:"type"`
	} `json:"object"`
}

// ref reads one branch. A 404 is "no such branch" per the documented
// get-a-reference behaviour; every other error is a failure to answer.
func (p *Provider) ref(ctx context.Context, r repo, branch string) (string, bool, error) {
	if strings.TrimSpace(branch) == "" {
		return "", false, p.errorf("%w: no branch to resolve", execute.ErrRemoteConflict)
	}
	want := "refs/heads/" + branch
	var out refResponse
	status, err := p.call(ctx, http.MethodGet,
		r.path()+"/git/ref/heads/"+escapePath(branch), nil, &out)
	if status == http.StatusNotFound {
		// A 404 means either that the reference is not there or that this
		// credential cannot see it, and GitHub does not distinguish them.
		// Absence is established only if the repository itself is visible.
		visible, verr := p.repositoryVisible(ctx, r)
		switch {
		case verr != nil:
			return "", false, verr
		case visible:
			return "", false, nil
		}
		return "", false, p.errorf("%w: %s/%s answered 404 for %q and the repository itself answers "+
			"404 for this credential, so whether the reference exists is unknown",
			execute.ErrAmbiguousOutcome, r.owner, r.name, sanitize(branch))
	}
	if err != nil {
		return "", false, err
	}
	if status != http.StatusOK {
		return "", false, p.errorf("%w: reading %q answered %d, not 200",
			execute.ErrAmbiguousOutcome, sanitize(branch), status)
	}
	switch {
	case out.Ref != want:
		// Get-a-reference is an exact match; another ref answers a different
		// question.
		return "", false, p.errorf("%w: asked for %q and the response names %q",
			execute.ErrAmbiguousOutcome, want, sanitize(out.Ref))
	case out.Object.Type != "commit":
		// An absent type is refused as firmly as a wrong one: a branch resolves
		// to a commit.
		return "", false, p.errorf("%w: %q points at %q, not a commit",
			execute.ErrAmbiguousOutcome, sanitize(branch), sanitize(out.Object.Type))
	}
	if err := objectID(out.Object.SHA, "commit"); err != nil {
		return "", false, p.errorf("%w: %q: %v", execute.ErrAmbiguousOutcome, sanitize(branch), err)
	}
	return out.Object.SHA, true, nil
}

// repositoryVisible is what makes a 404 inside the repository meaningful. Only
// a 404 establishes invisibility; 401 and 403, which can mean rate limiting,
// are returned as the failures they are.
func (p *Provider) repositoryVisible(ctx context.Context, r repo) (bool, error) {
	status, err := p.call(ctx, http.MethodGet, r.path(), nil, nil)
	switch {
	case status == http.StatusOK:
		return true, nil
	case status == http.StatusNotFound:
		return false, nil
	case err != nil:
		return false, err
	}
	return false, p.errorf("%w: %s/%s answered %d", execute.ErrAmbiguousOutcome,
		r.owner, r.name, status)
}

func (p *Provider) CreateBranch(ctx context.Context, src gitops.Source, head, baseCommit string) error {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(head) == "":
		return p.errorf("%w: no branch to create", execute.ErrRemoteConflict)
	}
	// Documented: create-a-reference requires both ref and sha, and pinning
	// the sha stops the branch being cut from a tip that moved.
	if err := objectID(baseCommit, "base commit"); err != nil {
		return p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}

	want := "refs/heads/" + head
	var out refResponse
	status, err := p.call(ctx, http.MethodPost, r.path()+"/git/refs", map[string]string{
		"ref": want,
		"sha": baseCommit,
	}, &out)
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return p.errorf("%w: creating %q answered %d, not 201", execute.ErrAmbiguousOutcome, head, status)
	}
	// The response is checked, not assumed: a reference created elsewhere or
	// at another commit is a mutation that happened and was not authorized.
	switch {
	case out.Ref != want:
		return p.errorf("%w: asked to create %q and the response names %q",
			execute.ErrAmbiguousOutcome, want, sanitize(out.Ref))
	case out.Object.SHA != baseCommit:
		return p.errorf("%w: %q was created at %q, not at the authorized base commit %s",
			execute.ErrAmbiguousOutcome, head, sanitize(out.Object.SHA), baseCommit)
	}
	return nil
}

// WriteFile replaces a manifest on head, conditional on the branch head.
//
// The REST contents endpoint conditions on the blob replaced, so it permits a
// commit on top of someone else's change to a different file. GraphQL's
// createCommitOnBranch takes a non-null expectedHeadOid — "The git commit oid
// expected at the head of the branch prior to the commit" — which is strictly
// stronger: an unchanged head means nothing on the branch changed.
//
// baseBlobSHA is validated but is not what the write is conditioned on.
// expectedHead comes from the persisted authorization and nowhere else.
func (p *Provider) WriteFile(ctx context.Context, src gitops.Source, head, message string,
	content []byte, baseBlobSHA, expectedHead string) (string, error) {

	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return "", err
	}
	switch {
	case strings.TrimSpace(head) == "":
		return "", p.errorf("%w: no branch to write to", execute.ErrRemoteConflict)
	case strings.TrimSpace(baseBlobSHA) == "":
		return "", p.errorf("%w: replacing a file requires the blob being replaced",
			execute.ErrRemoteConflict)
	case len(content) == 0:
		return "", p.errorf("%w: refusing to write an empty manifest", execute.ErrRemoteConflict)
	case len(content) > maxManifestBytes:
		return "", p.errorf("%w: the manifest is %d bytes, above the %d Burn will write",
			execute.ErrRemoteConflict, len(content), maxManifestBytes)
	}
	if err := checkPath(src.Path); err != nil {
		return "", p.errorf("%w: %v", ErrDestination, err)
	}
	if err := objectID(expectedHead, "expected head commit"); err != nil {
		return "", p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}

	return p.commitOnBranch(ctx, r, head, expectedHead, src.Path, content, message)
}

// IsAncestor uses the compare endpoint, whose documented status is one of
// identical, ahead, behind or diverged. base is an ancestor of head exactly
// when head is ahead of it or the two are the same commit.
func (p *Provider) IsAncestor(ctx context.Context, src gitops.Source, ancestor, descendant string) (bool, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(ancestor) == "" || strings.TrimSpace(descendant) == "" {
		return false, p.errorf("%w: ancestry needs two commits", execute.ErrRemoteConflict)
	}
	if ancestor == descendant {
		return true, nil
	}
	var out struct {
		Status string `json:"status"`
	}
	// per_page=1 because only the status is read; the commit and changed-file
	// lists of a comparison are both capped and neither is used here.
	_, err = p.call(ctx, http.MethodGet,
		r.path()+"/compare/"+escape(ancestor)+"..."+escape(descendant)+"?per_page=1", nil, &out)
	if err != nil {
		return false, err
	}
	switch out.Status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	case "":
		return false, p.errorf("%w: the comparison of %s and %s returned no status",
			execute.ErrAmbiguousOutcome, ancestor, descendant)
	}
	return false, p.errorf("%w: the comparison of %s and %s returned status %q, which is not one of "+
		"the documented values", execute.ErrAmbiguousOutcome, ancestor, descendant, out.Status)
}

type pullResponse struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	Head    struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			HTMLURL string `json:"html_url"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			HTMLURL  string `json:"html_url"`
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	ChangedFiles int `json:"changed_files"`
}

// FindPullRequest looks for a request from head, open or closed. List entries
// do not carry merged, so a candidate is read back individually.
func (p *Provider) FindPullRequest(ctx context.Context, src gitops.Source, head string) (*execute.PullRequest, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(head) == "" {
		return nil, p.errorf("%w: no head branch to look for", execute.ErrRemoteConflict)
	}

	var list []pullResponse
	_, err = p.call(ctx, http.MethodGet,
		r.path()+"/pulls?state=all&per_page="+strconv.Itoa(perPage)+
			"&head="+url.QueryEscape(r.owner+":"+head), nil, &list)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	// More than one request from one head is a repository Burn cannot act on.
	// Picking the first would be choosing.
	if len(list) > 1 {
		return nil, p.errorf("%w: %d requests come from %q; Burn cannot tell which one is this "+
			"operation's", execute.ErrAmbiguousOutcome, len(list), head)
	}

	full, err := p.pull(ctx, r, list[0].Number)
	if err != nil {
		return nil, err
	}
	// Identity before observation: the list was filtered by the server and the
	// request read back by number, so both are verified. Without that, every field
	// below describes some request with nothing establishing which.
	switch {
	case full.Number != list[0].Number:
		return nil, p.errorf("%w: request %d was read back and the response names request %d",
			execute.ErrAmbiguousOutcome, list[0].Number, full.Number)
	case full.Head.Ref != head:
		return nil, p.errorf("%w: request %d was listed as coming from %q and reports %q",
			execute.ErrAmbiguousOutcome, full.Number, head, sanitize(full.Head.Ref))
	}

	paths, entries, complete, err := p.pullFiles(ctx, r, full.Number)
	if err != nil {
		return nil, err
	}

	// A change detector, not a snapshot: a difference proves the paged list
	// describes no single state, equality does not prove the converse. Compared on
	// commit identities, because a base ref still reading "main" says nothing.
	after, err := p.pull(ctx, r, full.Number)
	if err != nil {
		return nil, err
	}
	// A difference between the two reads is an incoherent observation, not
	// an incomplete one, so completeness has one source — the cap inside
	// pullFiles — and every disagreement is ambiguous.
	switch {
	case after.Number != full.Number:
		return nil, p.errorf("%w: request %d was read twice and the second response names request %d",
			execute.ErrAmbiguousOutcome, full.Number, after.Number)
	case full.Base.SHA == "":
		return nil, p.errorf("%w: request %d does not name the commit it is against, so what it "+
			"proposes cannot be established", execute.ErrAmbiguousOutcome, full.Number)
	case after.Head.SHA != full.Head.SHA:
		return nil, p.errorf("%w: request %d was at commit %q and then at %q, so it changed while "+
			"Burn was reading it and no single state was observed",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(full.Head.SHA), sanitize(after.Head.SHA))
	case after.Base.SHA != full.Base.SHA:
		return nil, p.errorf("%w: request %d was against commit %q and then against %q, so it "+
			"changed while Burn was reading it",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(full.Base.SHA), sanitize(after.Base.SHA))
	case after.Base.Ref != full.Base.Ref:
		return nil, p.errorf("%w: request %d targeted %q and then %q, so it changed while Burn was "+
			"reading it", execute.ErrAmbiguousOutcome, full.Number,
			sanitize(full.Base.Ref), sanitize(after.Base.Ref))
	case after.State != full.State || after.Merged != full.Merged:
		// Reporting either reading as the outcome would be choosing one.
		return nil, p.errorf("%w: request %d reported state %q (merged=%t) and then %q (merged=%t), "+
			"so its outcome changed while Burn was reading it",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(full.State), full.Merged,
			sanitize(after.State), after.Merged)
	case after.ChangedFiles != full.ChangedFiles:
		return nil, p.errorf("%w: request %d reported %d changed files and then %d, so its content "+
			"changed while Burn was reading it",
			execute.ErrAmbiguousOutcome, full.Number, full.ChangedFiles, after.ChangedFiles)
	case complete && full.ChangedFiles != entries:
		// The request's own count disagrees with what was paged: one of them is
		// wrong and a file list that cannot be reconciled with it has no scope.
		return nil, p.errorf("%w: request %d reports %d changed files and %d were listed, so its "+
			"scope cannot be established", execute.ErrAmbiguousOutcome,
			full.Number, full.ChangedFiles, entries)
	}

	out := &execute.PullRequest{
		Number:        full.Number,
		URL:           full.HTMLURL,
		Head:          full.Head.Ref,
		Base:          full.Base.Ref,
		HeadSHA:       full.Head.SHA,
		Merged:        full.Merged,
		Closed:        full.State == "closed",
		Files:         paths,
		FilesComplete: complete,
	}
	if full.Head.Repo != nil {
		out.RepoURL = full.Head.Repo.HTMLURL
	}
	// A request from a fork carries a different head repository, and
	// adopting one would attribute someone else's branch to this operation.
	if full.Base.Repo == nil || !strings.EqualFold(full.Base.Repo.FullName, r.owner+"/"+r.name) {
		name := ""
		if full.Base.Repo != nil {
			name = full.Base.Repo.FullName
		}
		return nil, p.errorf("%w: request %d is against %q, not %s/%s",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(name), r.owner, r.name)
	}
	// Documented: state is an enum of open|closed and merged is a separate
	// field. Closed is derived from state, so an unknown value would
	// silently become "not closed".
	switch {
	case full.State != "open" && full.State != "closed":
		return nil, p.errorf("%w: request %d reports state %q, which is not open or closed",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(full.State))
	case full.Merged && full.State != "closed":
		return nil, p.errorf("%w: request %d reports merged with state %q",
			execute.ErrAmbiguousOutcome, full.Number, sanitize(full.State))
	}
	return out, nil
}

type fileEntry struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	SHA              string `json:"sha"`
}

// fileStatuses is the documented enum for a changed file. A scope Burn does
// not understand is not a scope it can attribute.
func knownFileStatus(status string) bool {
	switch status {
	case "added", "removed", "modified", "renamed", "copied", "changed", "unchanged":
		return true
	}
	return false
}

// ClosePullRequest re-reads the request and verifies its whole identity before
// closing it. sent reports whether a close was attempted.
//
// GitHub has no conditional close: the read and the PATCH are two requests,
// and the state can move between them. Checking the identity before the write
// and again after narrows that window without closing it.
func (p *Provider) ClosePullRequest(ctx context.Context, src gitops.Source,
	want execute.PullRequestIdentity) (*execute.PullRequest, bool, error) {

	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, false, err
	}
	switch {
	case want.Number <= 0:
		return nil, false, p.errorf("%w: a pull request number is required", execute.ErrNotEligible)
	case want.URL == "" || want.Head == "" || want.HeadSHA == "":
		return nil, false, p.errorf("%w: closing needs the request's url, head branch and head commit",
			execute.ErrNotEligible)
	}

	before, err := p.pull(ctx, r, want.Number)
	if err != nil {
		return nil, false, err
	}
	got := asPullRequest(before, r)
	if before.Merged {
		return nil, false, p.errorf("%w: request %d is merged; a merged change is undone by a "+
			"rollback, not by closing", execute.ErrNotEligible, want.Number)
	}
	// The whole identity is re-checked here, immediately before the write. An
	// earlier reconciliation establishes eligibility; this establishes that the
	// request about to be mutated is still the same one.
	if err := p.sameAt(got, want, r, src.Branch); err != nil {
		return nil, false, err
	}
	switch before.State {
	case "closed":
		return got, false, nil // nothing to send
	case "open":
	default:
		// GitHub documents state as open or closed. Anything else, an empty
		// value included, is a request this code cannot reason about, and a
		// mutation is not issued on an unrecognised state.
		return nil, false, p.errorf("%w: request %d reports state %q, which is neither open nor closed",
			execute.ErrAmbiguousOutcome, want.Number, sanitize(before.State))
	}

	var out pullResponse
	if _, err := p.call(ctx, http.MethodPatch, r.path()+"/pulls/"+strconv.Itoa(want.Number),
		map[string]string{"state": "closed"}, &out); err != nil {
		return nil, true, err
	}
	after := asPullRequest(out, r)
	switch {
	case out.Merged:
		return nil, true, p.errorf("%w: request %d reports merged after a close was requested",
			execute.ErrAmbiguousOutcome, want.Number)
	case out.State != "closed":
		return nil, true, p.errorf("%w: request %d is %q after a close was requested",
			execute.ErrAmbiguousOutcome, want.Number, out.State)
	}
	if err := p.sameAt(after, want, r, src.Branch); err != nil {
		return nil, true, fmt.Errorf("%w: %v", execute.ErrAmbiguousOutcome, err)
	}
	return after, true, nil
}

// sameAt refuses a request that is not the one the caller named.
func (p *Provider) sameAt(got *execute.PullRequest, want execute.PullRequestIdentity,
	r repo, base string) error {

	switch {
	case got.Number != want.Number:
		return p.errorf("%w: read request %d and got %d", execute.ErrAmbiguousOutcome,
			want.Number, got.Number)
	case got.URL == "" || got.URL != want.URL:
		return p.errorf("%w: request %d is at %q, not %q", execute.ErrNotEligible,
			want.Number, sanitize(got.URL), sanitize(want.URL))
	case got.Head == "" || got.Head != want.Head:
		return p.errorf("%w: request %d is from %q, not %q", execute.ErrNotEligible,
			want.Number, sanitize(got.Head), sanitize(want.Head))
	case got.HeadSHA == "" || got.HeadSHA != want.HeadSHA:
		return p.errorf("%w: request %d is at %s, not the authorized %s", execute.ErrNotEligible,
			want.Number, sanitize(got.HeadSHA), want.HeadSHA)
	case got.Base == "" || got.Base != base:
		return p.errorf("%w: request %d targets %q, not %q", execute.ErrNotEligible,
			want.Number, sanitize(got.Base), base)
	case got.RepoURL == "":
		return p.errorf("%w: request %d names no repository", execute.ErrNotEligible, want.Number)
	// Compared against the repository this call was addressed to, rebuilt from
	// the parsed owner and name, so the two sides are canonical alike.
	case got.RepoURL != r.htmlURL():
		return p.errorf("%w: request %d is in %q, not %q", execute.ErrNotEligible,
			want.Number, sanitize(got.RepoURL), r.htmlURL())
	}
	return nil
}

// asPullRequest reads the wire shape. The repository is base.repo, where the
// change lands: head.repo names the originating fork and is absent once that
// fork is deleted. When the response omits it the addressed repository stands
// in, which is this provider's context rather than a response assertion.
func asPullRequest(out pullResponse, r repo) *execute.PullRequest {
	pr := &execute.PullRequest{
		Number:  out.Number,
		URL:     out.HTMLURL,
		Head:    out.Head.Ref,
		Base:    out.Base.Ref,
		HeadSHA: out.Head.SHA,
		Merged:  out.Merged,
		Closed:  out.State == "closed",
	}
	switch {
	case out.Base.Repo != nil && out.Base.Repo.HTMLURL != "":
		pr.RepoURL = out.Base.Repo.HTMLURL
	default:
		pr.RepoURL = r.htmlURL()
	}
	return pr
}

// pull reads one request whole: the list entries carry neither merged nor
// changed_files.
func (p *Provider) pull(ctx context.Context, r repo, number int) (pullResponse, error) {
	var out pullResponse
	if _, err := p.call(ctx, http.MethodGet,
		r.path()+"/pulls/"+strconv.Itoa(number), nil, &out); err != nil {
		return pullResponse{}, err
	}
	if out.Number != number {
		return pullResponse{}, p.errorf("%w: asked for request %d and got %d",
			execute.ErrAmbiguousOutcome, number, out.Number)
	}
	return out, nil
}

// pullFiles pages through a request's changed files and reports whether the
// result is coherent and complete.
//
// Four things leave a list that looks whole and is not, each refused: the
// documented 3000-entry cap, applied silently; an entry with no filename; a
// status outside the documented enum; and a duplicate path across pages,
// meaning the list moved while it was read.
//
// A rename touches two paths, so previous_filename is counted too. entries is
// comparable against the request's own changed_files count.
func (p *Provider) pullFiles(ctx context.Context, r repo, number int) (paths []string, entries int, complete bool, err error) {
	seen := map[string]bool{}
	add := func(path string) bool {
		if seen[path] {
			return false
		}
		seen[path] = true
		paths = append(paths, path)
		return true
	}

	for page := 1; ; page++ {
		var batch []fileEntry
		if _, err := p.call(ctx, http.MethodGet,
			fmt.Sprintf("%s/pulls/%d/files?per_page=%d&page=%d", r.path(), number, perPage, page),
			nil, &batch); err != nil {
			return nil, 0, false, err
		}

		for _, f := range batch {
			entries++
			if f.Filename == "" {
				return nil, 0, false, p.errorf("%w: request %d lists a changed file with no name; "+
					"a path that cannot be read cannot be excluded from the authorized scope either",
					execute.ErrAmbiguousOutcome, number)
			}
			if !knownFileStatus(f.Status) {
				return nil, 0, false, p.errorf("%w: request %d lists %q with status %q, which is not "+
					"one of the documented values", execute.ErrAmbiguousOutcome, number,
					f.Filename, sanitize(f.Status))
			}
			if !add(f.Filename) {
				// The same path twice means the list changed under the pagination.
				return paths, entries, false, nil
			}
			if f.Status == "renamed" || f.Status == "copied" {
				if f.PreviousFilename == "" {
					return nil, 0, false, p.errorf("%w: request %d lists %q as %q with no previous "+
						"name, so the other path it touches is unknown",
						execute.ErrAmbiguousOutcome, number, f.Filename, f.Status)
				}
				add(f.PreviousFilename)
			}
		}

		switch {
		case entries >= maxPullRequestFiles:
			// At the documented cap the list may be truncated, and GitHub says so
			// with nothing but a shorter page.
			return paths, entries, false, nil
		case len(batch) < perPage:
			return paths, entries, true, nil
		}
	}
}

// OpenPullRequest proposes head into the source branch. It never merges.
func (p *Provider) OpenPullRequest(ctx context.Context, src gitops.Source,
	head, title, body string) (*execute.PullRequest, error) {

	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, err
	}
	var out pullResponse
	_, err = p.call(ctx, http.MethodPost, r.path()+"/pulls", map[string]string{
		"head":  head,
		"base":  src.Branch,
		"title": title,
		"body":  body,
	}, &out)
	if err != nil {
		return nil, err
	}
	pr := &execute.PullRequest{
		Number:  out.Number,
		URL:     out.HTMLURL,
		Head:    out.Head.Ref,
		Base:    out.Base.Ref,
		HeadSHA: out.Head.SHA,
		Merged:  out.Merged,
		Closed:  out.State == "closed",
	}
	if out.Head.Repo != nil {
		pr.RepoURL = out.Head.Repo.HTMLURL
	}
	// A freshly created request carries no changed-file list, and leaving
	// FilesComplete false keeps a later reader from mistaking the absence for
	// an established scope.
	return pr, nil
}

// Compile-time check that this satisfies the execute.Provider contract.
var _ execute.Provider = (*Provider)(nil)
