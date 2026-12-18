package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/plan"
)

// Synthetic values standing in for the shapes a cloud or cluster error can
// carry. None of them may reach the model or the run record.
const (
	synthARN      = "arn:aws:eks:eu-central-1:123456789012:cluster/synthetic"
	synthAccount  = "123456789012"
	synthBucket   = "s3://synthetic-cur-bucket/results/"
	synthEndpoint = "https://ABCDEF.gr7.eu-central-1.eks.amazonaws.com"
	synthCreds    = "https://user:hunter2@athena.example.invalid/query"
)

func synthSecrets() []string {
	return []string{synthARN, synthAccount, synthBucket, synthEndpoint, synthCreds, "hunter2"}
}

func TestCollectFaultWithholdsInfrastructureDetail(t *testing.T) {
	loaded := []error{
		fmt.Errorf("athena client: StartQueryExecution denied for %s on %s", synthARN, synthBucket),
		fmt.Errorf("collect cluster data: Get %q: dial tcp: lookup failed", synthEndpoint),
		fmt.Errorf("%w: athena config invalid for account %s", ErrUnavailable, synthAccount),
		fmt.Errorf("reconcile: %s", synthCreds),
		timeoutError{},
		context.Canceled,
		&net.OpError{Op: "dial", Err: errors.New(synthEndpoint)},
	}

	for _, err := range loaded {
		got := collectFault(toolReconcile, err)
		for _, secret := range synthSecrets() {
			if strings.Contains(got, secret) {
				t.Errorf("collectFault leaked %q\n  from: %v\n  got:  %s", secret, err, got)
			}
		}
		if !strings.HasPrefix(got, toolReconcile+" ") {
			t.Errorf("fault does not name the tool: %s", got)
		}
	}
}

func TestCollectFaultUsesAnAllowlistedCategory(t *testing.T) {
	allowed := map[string]bool{
		toolReconcile + " is not configured for this cluster": true,
		toolReconcile + " was cancelled":                      true,
		toolReconcile + " timed out":                          true,
		toolReconcile + " could not collect evidence":         true,
	}
	cases := []error{
		fmt.Errorf("%w: anything at all", ErrUnavailable),
		context.Canceled,
		context.DeadlineExceeded,
		timeoutError{},
		errors.New("some provider text"),
		fmt.Errorf("wrapped: %w", errors.New(synthARN)),
	}
	for _, err := range cases {
		if got := collectFault(toolReconcile, err); !allowed[got] {
			t.Errorf("collectFault produced an unlisted message %q for %v", got, err)
		}
	}
}

func TestFailedCollectionLeavesNoSecretInHistoryOrRecord(t *testing.T) {
	raw := fmt.Errorf("athena client: %s %s %s", synthARN, synthBucket, synthCreds)
	tools := &fakeTools{
		reconcile: func(context.Context, ReconcileInput) ([]plan.Evidence, error) { return nil, raw },
	}
	model := &fakeModel{
		estimate: 1,
		steps: []func(Request) (Response, error){
			callsTool(toolReconcile, `{"provider":"aws","days":7}`),
			declines("cannot collect"),
		},
	}

	res, err := NewRunner(model, tools, DefaultBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedDeclined)
	}

	for _, step := range res.Steps {
		for _, secret := range synthSecrets() {
			if strings.Contains(step.Error, secret) {
				t.Errorf("StepRecord leaked %q: %s", secret, step.Error)
			}
		}
	}

	// The second request carries the history the first turn produced, including
	// the tool result the model was shown.
	if len(model.reqs) < 2 {
		t.Fatalf("model saw %d requests, want at least 2", len(model.reqs))
	}
	var results int
	for _, msg := range model.reqs[len(model.reqs)-1].Messages {
		for _, b := range msg.Blocks {
			if b.Kind != BlockToolResult {
				continue
			}
			results++
			for _, secret := range synthSecrets() {
				if strings.Contains(b.Result.Content, secret) {
					t.Errorf("tool result shown to the model leaked %q: %s", secret, b.Result.Content)
				}
			}
			if !b.Result.IsError {
				t.Errorf("failed collection was not marked as an error")
			}
		}
	}
	if results == 0 {
		t.Fatal("no tool result reached the model")
	}
}

func TestVerboseDebugLogWithholdsProviderText(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	raw := fmt.Errorf("athena: %s %s %s %s", synthARN, synthBucket, synthCreds, synthEndpoint)
	tools := &fakeTools{
		reconcile: func(context.Context, ReconcileInput) ([]plan.Evidence, error) { return nil, raw },
	}
	model := &fakeModel{
		estimate: 1,
		steps: []func(Request) (Response, error){
			callsTool(toolReconcile, `{"provider":"aws","days":7}`),
			declines("cannot collect"),
		},
	}
	if _, err := NewRunner(model, tools, DefaultBudget()).Run(context.Background(), "cut cost"); err != nil {
		t.Fatalf("Run error = %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "tool collection failed") {
		t.Fatalf("the debug path produced no diagnostic at all:\n%s", logged)
	}
	for _, secret := range synthSecrets() {
		if strings.Contains(logged, secret) {
			t.Errorf("debug log leaked %q:\n%s", secret, logged)
		}
	}
	// Useful metadata must survive: the tool, the category and the error type.
	for _, want := range []string{"tool=" + toolReconcile, "fault=", "kind="} {
		if !strings.Contains(logged, want) {
			t.Errorf("debug log dropped %q:\n%s", want, logged)
		}
	}
}

func TestSerializedResultCarriesNoProviderText(t *testing.T) {
	raw := fmt.Errorf("athena: %s %s %s", synthARN, synthBucket, synthCreds)
	tools := &fakeTools{
		reconcile: func(context.Context, ReconcileInput) ([]plan.Evidence, error) { return nil, raw },
	}
	model := &fakeModel{
		estimate: 1,
		steps: []func(Request) (Response, error){
			callsTool(toolReconcile, `{"provider":"aws","days":7}`),
			declines("cannot collect"),
		},
	}
	res, err := NewRunner(model, tools, DefaultBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}

	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal error = %v", err)
	}
	for _, secret := range synthSecrets() {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("serialized Result leaked %q", secret)
		}
	}
}
