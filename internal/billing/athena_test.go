package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/athena"

	"github.com/tanrikuluozlem/burn/internal/analyzer"
	"github.com/tanrikuluozlem/burn/internal/collector"
)

type fakeAthena struct {
	mu     sync.Mutex
	starts []string // ClientRequestToken per StartQueryExecution attempt
	stops  []string // execution id per StopQueryExecution attempt
	execs  int

	sqlByID map[string]string

	stateFor   func(id string) string          // default RUNNING
	execResult func(attempt int) (int, string) // http status, error code; "" succeeds
	stopResult func(attempt int) (int, string) // http status, error code; "" succeeds
	stopGate   chan struct{}                   // when set, the stop handler waits on it
	onResults  func()                          // called before GetQueryResults replies
	rowsFor    func(sql string) [][]string     // default: two single-column rows

	polled chan string

	// afterResponse runs once a response has been fully received, before the
	// SDK deserializes it, so a test can cancel at a point where the call
	// still succeeds.
	afterResponse func(op string)
}

func newFake() *fakeAthena {
	return &fakeAthena{polled: make(chan string, 256), sqlByID: map[string]string{}}
}

func (f *fakeAthena) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op := opName(r.Header.Get("X-Amz-Target"))

	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	id, _ := body["QueryExecutionId"].(string)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")

	switch op {
	case "StartQueryExecution":
		token, _ := body["ClientRequestToken"].(string)
		sql, _ := body["QueryString"].(string)
		f.mu.Lock()
		f.starts = append(f.starts, token)
		id := fmt.Sprintf("qid-%03d", len(f.starts))
		f.sqlByID[id] = sql
		f.mu.Unlock()
		writeJSON(w, map[string]any{"QueryExecutionId": id})

	case "GetQueryExecution":
		f.mu.Lock()
		f.execs++
		attempt := f.execs
		f.mu.Unlock()
		if f.execResult != nil {
			if code, errCode := f.execResult(attempt); errCode != "" {
				w.WriteHeader(code)
				writeJSON(w, map[string]any{"__type": errCode})
				return
			}
		}

		state := "RUNNING"
		if f.stateFor != nil {
			state = f.stateFor(id)
		}
		writeJSON(w, map[string]any{"QueryExecution": map[string]any{
			"QueryExecutionId": id,
			"Status":           map[string]any{"State": state},
			"Statistics":       map[string]any{"DataScannedInBytes": 4096},
		}})
		select {
		case f.polled <- id:
		default:
		}

	case "GetQueryResults":
		if f.onResults != nil {
			f.onResults()
		}
		rows := [][]string{{"value-1"}, {"value-2"}}
		if f.rowsFor != nil {
			f.mu.Lock()
			sql := f.sqlByID[id]
			f.mu.Unlock()
			rows = f.rowsFor(sql)
		}
		out := []any{row("header")} // the client drops the first row
		for _, r := range rows {
			out = append(out, row(r...))
		}
		writeJSON(w, map[string]any{"ResultSet": map[string]any{"Rows": out}})

	case "StopQueryExecution":
		f.mu.Lock()
		f.stops = append(f.stops, id)
		n := len(f.stops)
		f.mu.Unlock()
		if f.stopGate != nil {
			select {
			case <-f.stopGate:
			case <-r.Context().Done():
				return
			}
		}
		if f.stopResult != nil {
			if code, errCode := f.stopResult(n); errCode != "" {
				w.WriteHeader(code)
				writeJSON(w, map[string]any{"__type": errCode})
				return
			}
		}
		writeJSON(w, map[string]any{})

	default:
		writeJSON(w, map[string]any{})
	}
}

func (f *fakeAthena) stopped() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stops...)
}

func (f *fakeAthena) startTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.starts...)
}

func opName(target string) string {
	return target[strings.LastIndex(target, ".")+1:]
}

// completedResponse hands the SDK a response that has already been received in
// full, so cancelling in afterResponse cannot abort the call in flight.
type completedResponse struct {
	inner *http.Client
	f     *fakeAthena
}

func (c *completedResponse) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.inner.Do(req)
	if err != nil || c.f.afterResponse == nil {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	c.f.afterResponse(opName(req.Header.Get("X-Amz-Target")))
	return resp, nil
}

func row(values ...string) map[string]any {
	data := make([]any, 0, len(values))
	for _, v := range values {
		data = append(data, map[string]any{"VarCharValue": v})
	}
	return map[string]any{"Data": data}
}

func writeJSON(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

func newTestClient(t *testing.T, f *fakeAthena) *AthenaClient {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return &AthenaClient{
		client: athena.New(athena.Options{
			Region:       "us-east-1",
			BaseEndpoint: aws.String(srv.URL),
			Credentials:  aws.AnonymousCredentials{},
			HTTPClient:   &completedResponse{inner: srv.Client(), f: f},
		}),
		config: AthenaConfig{
			Database:       "db",
			Table:          "tbl",
			OutputLocation: "s3://bucket/results/",
			WorkGroup:      "wg",
		},
	}
}

func awaitPoll(t *testing.T, f *fakeAthena) string {
	t.Helper()
	select {
	case id := <-f.polled:
		return id
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the client to poll")
		return ""
	}
}

func succeedsImmediately(string) string { return "SUCCEEDED" }

func alwaysRunning(string) string { return "RUNNING" }

func cancelDuringPoll(t *testing.T, f *fakeAthena, c *AthenaClient) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := c.executeQuery(ctx, "SELECT 1")
		done <- err
	}()

	id := awaitPoll(t, f)
	cancel()
	return id, <-done
}

func TestAthenaSuccessfulQueryIssuesNoStop(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	rows, scanned, err := c.executeQuery(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("executeQuery() error = %v", err)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 on the success path", n)
	}
	if len(rows) != 2 || rows[0][0] != "value-1" || rows[1][0] != "value-2" {
		t.Errorf("rows = %v, want the two data rows with the header skipped", rows)
	}
	if scanned != 4096 {
		t.Errorf("scanned = %d, want 4096", scanned)
	}
}

func TestAthenaFailedQueryIssuesNoStop(t *testing.T) {
	f := newFake()
	f.stateFor = func(string) string { return "FAILED" }
	c := newTestClient(t, f)

	_, _, err := c.executeQuery(context.Background(), "SELECT 1")
	if err == nil || !strings.Contains(err.Error(), "athena query failed") {
		t.Fatalf("error = %v, want the failed-query error", err)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 for a query that already ended", n)
	}
}

func TestAthenaUserCancellationStopsQuery(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	c := newTestClient(t, f)

	id, _ := cancelDuringPoll(t, f, c)

	stops := f.stopped()
	if len(stops) != 1 {
		t.Fatalf("stop calls = %v, want exactly one", stops)
	}
	if stops[0] != id {
		t.Errorf("stopped %q, want the running query %q", stops[0], id)
	}
}

func TestAthenaDeadlineExpiryStopsQuery(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	c := newTestClient(t, f)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	_, _, err := c.executeQuery(ctx, "SELECT 1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if n := len(f.stopped()); n != 1 {
		t.Errorf("stop calls = %d, want exactly one", n)
	}
}

func TestAthenaCancelBeforeExecutionIDIssuesNoStop(t *testing.T) {
	f := newFake()
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := c.executeQuery(ctx, "SELECT 1")
	if err == nil {
		t.Fatal("expected an error when the context is already done")
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 when no execution id was received", n)
	}
}

func TestAthenaCancelPreservesOriginalError(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	c := newTestClient(t, f)

	if _, err := cancelDuringPoll(t, f, c); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to still unwrap to context.Canceled", err)
	}
}

func TestAthenaCancelDuringResultRetrievalIssuesNoStop(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	f.onResults = cancel

	_, _, err := c.executeQuery(ctx, "SELECT 1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 once the query has succeeded", n)
	}
}

// Establishes the property the cancellation tests below depend on: an SDK call
// whose response has already been received still succeeds under a cancelled
// context.
func TestFakeCompletesSDKCallAfterCancellation(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.afterResponse = func(string) { cancel() }

	out, err := c.client.GetQueryExecution(ctx, &athena.GetQueryExecutionInput{
		QueryExecutionId: aws.String("qid-001"),
	})
	if err != nil {
		t.Fatalf("GetQueryExecution() error = %v, want the received response to be delivered", err)
	}
	if out.QueryExecution.Statistics == nil {
		t.Fatal("statistics missing, want the response deserialized in full")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
}

func TestAthenaCancelAfterResultRetrievalFails(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.afterResponse = func(op string) {
		if op == "GetQueryResults" {
			cancel()
		}
	}

	rows, scanned, err := c.executeQuery(ctx, "SELECT 1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if rows != nil || scanned != 0 {
		t.Errorf("rows = %v, scanned = %d, want no partial data to reach reconciliation", rows, scanned)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 once the query has succeeded", n)
	}
}

func TestAthenaCancelAfterStatisticsLookupFails(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var execs int
	f.afterResponse = func(op string) {
		if op != "GetQueryExecution" {
			return
		}
		execs++
		// The second lookup is the statistics read that follows result retrieval.
		if execs == 2 {
			cancel()
		}
	}

	rows, scanned, err := c.executeQuery(ctx, "SELECT 1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled even though the lookup succeeded", err)
	}
	if rows != nil || scanned != 0 {
		t.Errorf("rows = %v, scanned = %d, want no partial data to reach reconciliation", rows, scanned)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 once the query has succeeded", n)
	}
}

func TestAthenaDeadlineExpiryAfterResultRetrievalFails(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	c := newTestClient(t, f)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var retrieved bool
	f.afterResponse = func(op string) {
		if op == "GetQueryResults" {
			retrieved = true
			<-ctx.Done()
		}
	}

	rows, scanned, err := c.executeQuery(ctx, "SELECT 1")
	if !retrieved {
		t.Fatal("the deadline expired before result retrieval, so the guard under test never ran")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if rows != nil || scanned != 0 {
		t.Errorf("rows = %v, scanned = %d, want no partial data to reach reconciliation", rows, scanned)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 once the query has succeeded", n)
	}
}

func TestAthenaStatisticsFailureKeepsResults(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	f.execResult = func(attempt int) (int, string) {
		if attempt == 2 {
			return http.StatusBadRequest, "InvalidRequestException"
		}
		return 0, ""
	}
	c := newTestClient(t, f)

	rows, scanned, err := c.executeQuery(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("executeQuery() error = %v, want the statistics lookup to stay best-effort", err)
	}
	if len(rows) != 2 || rows[0][0] != "value-1" || rows[1][0] != "value-2" {
		t.Errorf("rows = %v, want the two data rows with the header skipped", rows)
	}
	if scanned != 0 {
		t.Errorf("scanned = %d, want 0 when the statistics lookup fails", scanned)
	}
	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 on the success path", n)
	}
}

func TestAthenaStopFailureIsSwallowed(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		retried bool
	}{
		{"permission denied", http.StatusBadRequest, "AccessDeniedException", false},
		{"query already finished", http.StatusBadRequest, "InvalidRequestException", false},
		{"server error", http.StatusInternalServerError, "InternalServerException", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			f.stateFor = alwaysRunning
			f.stopResult = func(int) (int, string) { return tt.status, tt.code }
			c := newTestClient(t, f)

			id, err := cancelDuringPoll(t, f, c)

			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the cancellation error", err)
			}
			if strings.Contains(err.Error(), tt.code) {
				t.Errorf("error %q must not expose the cleanup failure", err)
			}

			stops := f.stopped()
			if tt.retried {
				if len(stops) < 2 {
					t.Errorf("stop attempts = %d, want the SDK to retry", len(stops))
				}
			} else if len(stops) != 1 || stops[0] != id {
				t.Errorf("stops = %v, want one attempt for %q", stops, id)
			}
		})
	}
}

func TestAthenaStopAccessDeniedFailsFast(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	f.stopResult = func(int) (int, string) { return http.StatusBadRequest, "AccessDeniedException" }
	c := newTestClient(t, f)

	start := time.Now()
	cancelDuringPoll(t, f, c)
	elapsed := time.Since(start)

	if n := len(f.stopped()); n != 1 {
		t.Errorf("stop attempts = %d, want 1: a denial is not retryable", n)
	}
	if elapsed >= athenaStopTimeout {
		t.Errorf("cancellation took %s, want well under the %s cleanup budget", elapsed, athenaStopTimeout)
	}
}

func TestAthenaStopRetriesOnThrottling(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	f.stopResult = func(attempt int) (int, string) {
		if attempt == 1 {
			return http.StatusBadRequest, "TooManyRequestsException"
		}
		return 0, ""
	}
	c := newTestClient(t, f)

	cancelDuringPoll(t, f, c)

	stops := f.stopped()
	if len(stops) < 2 {
		t.Fatalf("stop attempts = %d, want the SDK to retry a throttled stop", len(stops))
	}
	for _, id := range stops {
		if id != stops[0] {
			t.Errorf("retries addressed %q and %q, want one execution id", stops[0], id)
		}
	}
}

func TestAthenaStopTimeoutBoundsCleanup(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	f.stopGate = make(chan struct{}) // never released
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := c.executeQuery(ctx, "SELECT 1")
		done <- err
	}()

	awaitPoll(t, f)
	cancel()
	start := time.Now()

	select {
	case <-done:
	case <-time.After(athenaStopTimeout + 5*time.Second):
		t.Fatal("cleanup did not honour its deadline")
	}
	elapsed := time.Since(start)

	if elapsed < athenaStopTimeout {
		t.Errorf("returned after %s, want the full %s cleanup budget to be used", elapsed, athenaStopTimeout)
	}
	if n := len(f.stopped()); n == 0 {
		t.Error("expected a stop to be attempted before the deadline")
	}
}

func TestAthenaCancelledQueryReturnsNoRows(t *testing.T) {
	f := newFake()
	f.stateFor = alwaysRunning
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		rows    [][]string
		scanned int64
		err     error
	}
	done := make(chan result, 1)
	go func() {
		rows, scanned, err := c.executeQuery(ctx, "SELECT 1")
		done <- result{rows, scanned, err}
	}()

	awaitPoll(t, f)
	cancel()

	got := <-done
	if got.err == nil {
		t.Fatal("expected an error")
	}
	if got.rows != nil || got.scanned != 0 {
		t.Errorf("rows = %v, scanned = %d, want no partial data to reach reconciliation", got.rows, got.scanned)
	}
}

func TestAthenaSharedContextStopsEveryOwnID(t *testing.T) {
	const queries = 10

	f := newFake()
	f.stateFor = alwaysRunning
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range queries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = c.executeQuery(ctx, "SELECT 1")
		}()
	}

	polled := make(map[string]bool, queries)
	for len(polled) < queries {
		polled[awaitPoll(t, f)] = true
	}
	cancel()
	wg.Wait()

	stops := f.stopped()
	if len(stops) != queries {
		t.Fatalf("stop calls = %d, want one per query", len(stops))
	}
	seen := make(map[string]bool, queries)
	for _, id := range stops {
		if !polled[id] {
			t.Errorf("stopped %q, which no goroutine started", id)
		}
		if seen[id] {
			t.Errorf("stopped %q twice", id)
		}
		seen[id] = true
	}

	tokens := make(map[string]bool)
	for _, tok := range f.startTokens() {
		if tok == "" {
			t.Fatal("the SDK did not send a ClientRequestToken")
		}
		tokens[tok] = true
	}
	if len(tokens) != queries {
		t.Errorf("distinct request tokens = %d, want one per query", len(tokens))
	}
}

func TestAthenaIndependentContextsStopOnlyTheCancelledQuery(t *testing.T) {
	f := newFake()
	// The first query never finishes; later ones succeed at once.
	f.stateFor = func(id string) string {
		if id == "qid-001" {
			return "RUNNING"
		}
		return "SUCCEEDED"
	}
	c := newTestClient(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = c.executeQuery(ctx, "SELECT 1")
	}()
	if id := awaitPoll(t, f); id != "qid-001" {
		t.Fatalf("first poll was for %q, want qid-001", id)
	}

	for range 2 {
		rows, _, err := c.executeQuery(context.Background(), "SELECT 2")
		if err != nil {
			t.Fatalf("an independent query failed: %v", err)
		}
		if len(rows) != 2 {
			t.Errorf("rows = %v, want the unaffected query to return its data", rows)
		}
	}

	cancel()
	<-done

	stops := f.stopped()
	if len(stops) != 1 || stops[0] != "qid-001" {
		t.Fatalf("stops = %v, want only the cancelled query", stops)
	}
}

func curFakeRows(sql string) [][]string {
	switch {
	case strings.HasPrefix(sql, "SHOW COLUMNS"):
		return [][]string{
			{"line_item_resource_id"}, {"line_item_usage_type"},
			{"line_item_unblended_cost"}, {"product_instance_type"},
		}
	case strings.Contains(sql, "line_item_resource_id LIKE 'i-%'"):
		return [][]string{{
			"i-0abc", "BoxUsage:m5.large", "2026-01-01 00:00:00",
			"24", "12.00", "12.00", "OnDemand", "m5.large", "us-east-1", "Usage",
		}}
	default:
		return nil
	}
}

func reconcileFixture() (*analyzer.CostReport, *collector.ClusterInfo) {
	report := &analyzer.CostReport{
		Nodes: []analyzer.NodeCost{{
			Name: "node-a", InstanceType: "m5.large", Region: "us-east-1",
			HourlyPrice: 0.5, MonthlyPrice: 365.0,
		}},
	}
	info := &collector.ClusterInfo{
		Nodes: []collector.NodeInfo{{
			Name: "node-a", InstanceType: "m5.large", Region: "us-east-1",
			ProviderID: "aws:///us-east-1a/i-0abc",
		}},
		TotalNodes: 1,
	}
	return report, info
}

func TestReconcileFinancialOutputUnchanged(t *testing.T) {
	f := newFake()
	f.stateFor = succeedsImmediately
	f.rowsFor = curFakeRows
	c := newTestClient(t, f)

	report, info := reconcileFixture()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)

	got, err := NewReconciler(c).Reconcile(context.Background(), report, info, start, end)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if n := len(f.stopped()); n != 0 {
		t.Errorf("stop calls = %d, want 0 for a successful reconciliation", n)
	}
	if got.TotalEstimatedCost != 365.0 {
		t.Errorf("TotalEstimatedCost = %v, want the node's monthly price", got.TotalEstimatedCost)
	}
	if len(got.Nodes) != 1 {
		t.Fatalf("nodes = %+v, want the single fixture node", got.Nodes)
	}

	// $12 over 24 hours of CUR, normalised to a 730-hour month.
	want := NodeReconciliation{
		NodeName: "node-a", InstanceID: "i-0abc", InstanceType: "m5.large",
		Region: "us-east-1", EstimatedMonthlyCost: 365, ActualCost: 365,
		ActualComputeCost: 365, ActualHours: 24, PricingTerm: "OnDemand",
		OnDemandCost: 365, MatchMethod: "provider-id",
	}
	if got.Nodes[0] != want {
		t.Errorf("node reconciliation changed:\n got %+v\nwant %+v", got.Nodes[0], want)
	}
	if !got.PeriodStart.Equal(start) || !got.PeriodEnd.Equal(end) {
		t.Errorf("period = %s..%s, want %s..%s", got.PeriodStart, got.PeriodEnd, start, end)
	}

	got.GeneratedAt = time.Time{}
	canonical, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	t.Logf("canonical reconciliation report: %s", canonical)
}
