package llmgateway_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/llmgateway"
	"github.com/daptin/llmgateway/adapter"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/daptin/llmgateway/testkit"
)

type budgetObservation struct {
	id        contract.ID
	remaining time.Duration
	err       error
}
type delayedBudgetMetering struct {
	*testkit.MeteringRecorder
	observations chan budgetObservation
	delay        time.Duration
}

func (m delayedBudgetMetering) wait(ctx context.Context, id contract.ID) error {
	deadline, _ := ctx.Deadline()
	m.observations <- budgetObservation{id, time.Until(deadline), ctx.Err()}
	timer := time.NewTimer(m.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m delayedBudgetMetering) Complete(ctx context.Context, c contract.Completion) error {
	if err := m.wait(ctx, c.Token.RequestID); err != nil {
		return err
	}
	return m.MeteringRecorder.Complete(ctx, c)
}
func (m delayedBudgetMetering) Cancel(ctx context.Context, c contract.Cancellation) error {
	if err := m.wait(ctx, c.Token.RequestID); err != nil {
		return err
	}
	return m.MeteringRecorder.Cancel(ctx, c)
}
func budgetStreamStep() testkit.AdapterStep {
	return testkit.AdapterStep{Events: []contract.StreamEvent{
		{Type: "content_delta", Chat: &contract.ChatDelta{Content: "first"}},
		{Type: "finish", Chat: &contract.ChatDelta{FinishReason: "stop"}, Terminal: true, Usage: &contract.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}},
	}}
}
func TestFinalizationTimeoutAcceptsPositiveDurations(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Nanosecond, time.Microsecond, time.Millisecond} {
		t.Run(timeout.String(), func(t *testing.T) {
			engine := streamEngine(t, testDocument(), testkit.NewFaultAdapter(streamCapabilities()), testkit.NewMeteringRecorder(), llmgateway.Options{FinalizationTimeout: timeout})
			t.Cleanup(func() {
				if err := engine.Drain(context.Background()); err != nil {
					t.Error(err)
				}
			})
			snapshot, err := engine.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			model, ok := snapshot.ModelByName("model")
			want := timeout
			if want == 0 {
				want = 5 * time.Second
			}
			if !ok || model.Invocation.FinalizationTimeout != want {
				t.Fatalf("captured finalization timeout=%v, want %v", model.Invocation.FinalizationTimeout, want)
			}
		})
	}
}

func TestModelFinalizationBudgetsAcrossEntryPointsAndFallback(t *testing.T) {
	for _, entry := range []string{"invoke", "stream-complete", "stream-cancel"} {
		t.Run(entry, func(t *testing.T) {
			doc := twoPolicyModels()
			doc.Models[0].FallbackModelIDs = []contract.ID{"other"}
			doc.Models[0].Invocation = catalog.InvocationPolicy{FinalizationTimeout: 20 * time.Millisecond, MaxAttempts: 2, BaseRetryDelay: time.Millisecond}
			doc.Models[1].Invocation.FinalizationTimeout = 200 * time.Millisecond
			success := policySuccess()
			failure := testkit.AdapterStep{InvokeError: policyFailure(), StreamError: policyFailure()}
			if entry != "invoke" {
				success = budgetStreamStep()
			}
			provider := testkit.NewFaultAdapter(streamCapabilities(), failure, success, success)
			fixture := newPolicyFixture(doc, provider)
			meter := delayedBudgetMetering{fixture.metering, make(chan budgetObservation, 4), 50 * time.Millisecond}
			engine := fixture.nodeWithMetering(t, meter, llmgateway.SystemClock{})
			for index, model := range []string{"model", "other"} {
				id := entry + "-" + model
				request := chatRequest(id, entry != "invoke")
				request.PublicModel = model
				ctx, cancel := context.WithCancel(context.Background())
				var err error
				if entry == "invoke" {
					_, err = engine.Invoke(ctx, contract.Principal{}, request)
				} else {
					var stream llmgateway.EventStream
					stream, err = engine.Stream(ctx, contract.Principal{}, request)
					if err != nil {
						cancel()
						t.Fatal(err)
					}
					if entry == "stream-cancel" {
						cancel()
						err = stream.Close(ctx)
					} else {
						for err == nil {
							_, err = stream.Next(ctx)
						}
						if errors.Is(err, io.EOF) {
							err = nil
						}
						_ = stream.Close(context.Background())
					}
				}
				cancel()
				seen := <-meter.observations
				want := doc.Models[index].Invocation.FinalizationTimeout
				if seen.id != contract.ID(id) || seen.err != nil || seen.remaining <= 0 || seen.remaining > want {
					t.Fatalf("captured budget: %+v, want <=%v", seen, want)
				}
				state := meter.State(contract.ID(id))
				if index == 0 {
					if !errors.Is(err, context.DeadlineExceeded) || state != "held" {
						t.Fatalf("expired finalization falsely settled: err=%v state=%s", err, state)
					}
				} else {
					expected := "finalized"
					if entry == "stream-cancel" {
						expected = "cancelled"
					}
					if err != nil || state != expected {
						t.Fatalf("independent model budget: err=%v state=%s", err, state)
					}
				}
			}
			if attempts := provider.Attempts(); len(attempts) != 3 || attempts[1] != "other-route" {
				t.Fatalf("fallback attempts=%v", attempts)
			}
		})
	}
}

func TestModelFinalizationRetainsInflightPolicyAcrossReload(t *testing.T) {
	doc := testDocument()
	doc.Models[0].Invocation.FinalizationTimeout = 200 * time.Millisecond
	entered, release := make(chan struct{}), make(chan struct{})
	provider := policyObserver{FaultAdapter: testkit.NewFaultAdapter(streamCapabilities(), policySuccess(), policySuccess()), before: func(ctx context.Context, r contract.Request) error {
		if r.ID == "old-finalization" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}}
	fixture := newPolicyFixture(doc, provider)
	meter := delayedBudgetMetering{fixture.metering, make(chan budgetObservation, 4), 50 * time.Millisecond}
	engine := fixture.nodeWithMetering(t, meter, llmgateway.SystemClock{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := engine.Invoke(ctx, contract.Principal{}, chatRequest("old-finalization", false))
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("old invocation did not start")
	}
	doc.Revision = 2
	doc.Models[0].Invocation.FinalizationTimeout = 20 * time.Millisecond
	fixture.source.Set(doc)
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Invoke(context.Background(), contract.Principal{}, chatRequest("new-finalization", false)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("new finalization policy not applied: %v", err)
	}
	drainCtx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if err := engine.Drain(drainCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain did not wait for active invocation: %v", err)
	}
	stop()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("reload/drain changed in-flight finalization: %v", err)
	}
	fresh, old := <-meter.observations, <-meter.observations
	if old.id != "old-finalization" || old.remaining < 100*time.Millisecond || fresh.remaining > 20*time.Millisecond {
		t.Fatalf("old/new budget: %+v %+v", old, fresh)
	}
	if err := engine.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestModelBudgetInvalidReloadAndRepair(t *testing.T) {
	doc := testDocument()
	fixture := newPolicyFixture(doc, testkit.NewFaultAdapter(streamCapabilities()))
	engine := fixture.node(t)
	for _, policy := range []catalog.InvocationPolicy{{StreamKeepalive: -1}, {StreamKeepalive: time.Nanosecond}, {FinalizationTimeout: -1}} {
		doc.Revision = 2
		doc.Models[0].Invocation = policy
		fixture.source.Set(doc)
		if err := engine.Reload(context.Background()); err == nil || engine.Status().Revision != 1 || !engine.Status().Degraded {
			t.Fatalf("invalid candidate replaced active snapshot: %v", err)
		}
	}
	doc.Revision = 3
	doc.Models[0].Invocation = catalog.InvocationPolicy{StreamKeepalive: 10 * time.Millisecond, FinalizationTimeout: 100 * time.Millisecond}
	fixture.source.Set(doc)
	if err := engine.Reload(context.Background()); err != nil || engine.Status().Degraded {
		t.Fatalf("policy repair: %v", err)
	}
}

type silentBudgetAdapter struct {
	*testkit.FaultAdapter
	before, after <-chan struct{}
	entered       chan contract.ID
	calls         atomic.Int64
}

func (a *silentBudgetAdapter) Stream(ctx context.Context, d catalog.Deployment, r contract.Request) (adapter.Stream, error) {
	a.calls.Add(1)
	if d.ID == "d" {
		return nil, policyFailure()
	}
	select {
	case a.entered <- r.ID:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-a.before:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &silentBudgetStream{after: a.after}, nil
}

type silentBudgetStream struct {
	after <-chan struct{}
	first bool
}

func (s *silentBudgetStream) Next(ctx context.Context) (contract.StreamEvent, error) {
	if !s.first {
		s.first = true
		return contract.StreamEvent{Type: "content_delta", Chat: &contract.ChatDelta{Content: "first"}}, nil
	}
	select {
	case <-s.after:
	case <-ctx.Done():
		return contract.StreamEvent{}, ctx.Err()
	}
	return contract.StreamEvent{Type: "finish", Chat: &contract.ChatDelta{FinishReason: "stop"}, Terminal: true, Usage: &contract.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}, nil
}
func (*silentBudgetStream) Close() error { return nil }

type observedSSE struct {
	beats       atomic.Int64
	first, done chan struct{}
	cancel      context.CancelFunc
}

func observeBudgetSSE(t *testing.T, client *http.Client, url, id, model string) *observedSSE {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":true,"max_tokens":8}`, model)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", id)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 {
		t.Fatalf("stream status=%d", response.StatusCode)
	}
	observed := &observedSSE{first: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(observed.done)
		defer response.Body.Close()
		first := false
		scanner := bufio.NewScanner(response.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if line == ": keep-alive" {
				observed.beats.Add(1)
			}
			if !first && strings.Contains(line, `"content":"first"`) {
				first = true
				close(observed.first)
			}
		}
	}()
	return observed
}
func TestHTTPKeepaliveCapturesRequestedModelPolicy(t *testing.T) {
	doc := twoPolicyModels()
	doc.Models[0].FallbackModelIDs = []contract.ID{"other"}
	doc.Models[0].Invocation.StreamKeepalive = 10 * time.Millisecond
	doc.Models[1].Invocation.StreamKeepalive = time.Second
	before, after := make(chan struct{}), make(chan struct{})
	provider := &silentBudgetAdapter{FaultAdapter: testkit.NewFaultAdapter(streamCapabilities()), before: before, after: after, entered: make(chan contract.ID, 4)}
	fixture := newPolicyFixture(doc, provider)
	authorizer := &policyAuthorizer{}
	fixture.authorizer = authorizer
	engine := fixture.nodeWithMetering(t, fixture.metering, llmgateway.SystemClock{})
	handler, err := engine.Handler(llmgateway.HTTPOptions{Authenticator: llmgateway.AuthenticatorFunc(func(context.Context, string) (contract.Principal, error) { return contract.Principal{}, nil }), Protocol: openai.Options{StreamKeepalive: 5 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	fast := observeBudgetSSE(t, server.Client(), server.URL, "fast", "model")
	slow := observeBudgetSSE(t, server.Client(), server.URL, "slow", "other")
	// Both requests have captured the old snapshot and are waiting for setup.
	for i := 0; i < 2; i++ {
		select {
		case <-provider.entered:
		case <-time.After(time.Second):
			t.Fatal("provider setup did not start")
		}
	}
	doc.Revision = 2
	for i := range doc.Models {
		doc.Models[i].Invocation.StreamKeepalive = time.Millisecond
	}
	fixture.source.Set(doc)
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	fresh := observeBudgetSSE(t, server.Client(), server.URL, "fresh", "other")
	time.Sleep(80 * time.Millisecond)
	if fast.beats.Load() == 0 || fresh.beats.Load() == 0 || slow.beats.Load() != 0 {
		t.Fatalf("setup keepalives fast=%d slow=%d fresh=%d", fast.beats.Load(), slow.beats.Load(), fresh.beats.Load())
	}
	close(before)
	for _, stream := range []*observedSSE{fast, slow, fresh} {
		select {
		case <-stream.first:
		case <-time.After(time.Second):
			t.Fatal("first semantic event missing")
		}
	}
	previous := fast.beats.Load()
	time.Sleep(60 * time.Millisecond)
	if fast.beats.Load() <= previous || slow.beats.Load() != 0 {
		t.Fatalf("between-event keepalives fast=%d slow=%d", fast.beats.Load(), slow.beats.Load())
	}
	fresh.cancel()
	select {
	case <-fresh.done:
	case <-time.After(time.Second):
		t.Fatal("stream cancellation did not finish")
	}
	deadline := time.Now().Add(time.Second)
	for fixture.metering.State("fresh") != "cancelled" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if state := fixture.metering.State("fresh"); state != "cancelled" {
		t.Fatalf("cancelled HTTP stream did not settle before provider release: %s", state)
	}
	close(after)
	for _, stream := range []*observedSSE{fast, slow} {
		select {
		case <-stream.done:
		case <-time.After(time.Second):
			t.Fatal("stream did not complete")
		}
	}
	if fixture.metering.State("fast") != "finalized" || fixture.metering.State("slow") != "finalized" || fixture.metering.State("fresh") != "cancelled" {
		t.Fatalf("stream metering states: %s %s %s", fixture.metering.State("fast"), fixture.metering.State("slow"), fixture.metering.State("fresh"))
	}
	if provider.calls.Load() != 4 {
		t.Fatalf("provider calls=%d, expected one retry/fallback plus three streams", provider.calls.Load())
	}
	authorizer.denied.Store(true)
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"other","messages":[{"role":"user","content":"denied"}],"stream":true,"max_tokens":8}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", "revoked-stream")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || !strings.Contains(string(raw), `"error"`) || provider.calls.Load() != 4 || len(fixture.metering.Admissions()) != 3 {
		t.Fatalf("stream policy bypassed revoked access: err=%v body=%s calls=%d", err, raw, provider.calls.Load())
	}

}
