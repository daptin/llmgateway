package llmgateway_test

import (
	"context"
	"fmt"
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
	"github.com/daptin/llmgateway/guardrail"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/daptin/llmgateway/testkit"
)

type policyFixture struct {
	source     *testkit.CatalogSource
	clock      *testkit.Clock
	counters   *testkit.CounterStore
	cache      llmgateway.ResponseCache
	metering   *testkit.MeteringRecorder
	provider   adapter.Adapter
	authorizer llmgateway.Authorizer
}

func newPolicyFixture(document catalog.Document, provider adapter.Adapter) *policyFixture {
	clock := testkit.NewClock(time.Now())
	return &policyFixture{source: testkit.NewCatalogSource(document), clock: clock, counters: testkit.NewCounterStore(clock.Now), cache: testkit.NewResponseCache(clock.Now), metering: testkit.NewMeteringRecorder(), provider: provider, authorizer: testkit.AllowAuthorizer{}}
}
func (f *policyFixture) node(t *testing.T) *llmgateway.Engine {
	t.Helper()
	return f.nodeWithMetering(t, f.metering, f.clock)
}

func (f *policyFixture) nodeWithMetering(t *testing.T, metering llmgateway.MeteringPort, clock llmgateway.Clock) *llmgateway.Engine {
	t.Helper()
	registry := adapter.NewRegistry()
	if err := registry.Register("test", adapter.FactoryFunc(func(context.Context, catalog.Provider, adapter.Secret) (adapter.Adapter, error) {
		return f.provider, nil
	})); err != nil {
		t.Fatal(err)
	}
	engine, err := llmgateway.New(llmgateway.Dependencies{Catalog: f.source, Adapters: registry, Authorizer: f.authorizer, Metering: metering, Counters: f.counters, Cache: f.cache, Guardrails: guardrail.NewRegistry(), Telemetry: llmgateway.DiscardTelemetrySink{}, Selector: testkit.NewSelector(0), Clock: clock}, llmgateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := engine.Drain(ctx); err != nil {
			t.Error(err)
		}
	})
	return engine
}
func twoPolicyModels() catalog.Document {
	doc := testDocument()
	other := doc.Models[0]
	other.ID, other.Name = "other", "other"
	route := doc.Deployments[0]
	route.ID, route.ModelID = "other-route", "other"
	doc.Models = append(doc.Models, other)
	doc.Deployments = append(doc.Deployments, route)
	return doc
}
func policyFailure() *contract.Error {
	return &contract.Error{Code: contract.ErrorUnavailable, Message: "retryable", HTTPStatus: 503, Retryable: true}
}
func policySuccess() testkit.AdapterStep {
	return testkit.AdapterStep{Response: contract.Response{Chat: &contract.ChatResponse{ID: "ok"}, Usage: contract.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}}
}

func TestRequestedModelRetryPolicySurvivesFallback(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			doc := twoPolicyModels()
			doc.Models[0].FallbackModelIDs = []contract.ID{"other"}
			doc.Models[0].Invocation = catalog.InvocationPolicy{MaxAttempts: attempts, BaseRetryDelay: 37 * time.Millisecond, MaxRetryDelay: 37 * time.Millisecond}
			doc.Models[1].Invocation = catalog.InvocationPolicy{MaxAttempts: 1, BaseRetryDelay: time.Millisecond}
			provider := testkit.NewFaultAdapter(streamCapabilities(), testkit.AdapterStep{InvokeError: policyFailure()}, policySuccess())
			store := testkit.NewMeteringRecorder()
			engine := newEngineForDocument(t, doc, provider, store)
			if err := engine.Reload(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, err := engine.Invoke(context.Background(), contract.Principal{}, chatRequest("retry-policy", false))
			if (err == nil) != (attempts == 2) || len(provider.Attempts()) != attempts {
				t.Fatalf("attempts=%v err=%v", provider.Attempts(), err)
			}
			if attempts == 2 {
				completion, _ := store.Completion("retry-policy")
				if got := completion.Attempts[1].StartedAt.Sub(completion.Attempts[0].EndedAt); got != 37*time.Millisecond {
					t.Fatalf("requested-model backoff=%v", got)
				}
			}
		})
	}
}

func TestDeploymentCircuitPolicyIsSharedAcrossNodesAndIsolatedByRoute(t *testing.T) {
	doc := twoPolicyModels()
	for i := range doc.Models {
		doc.Models[i].Invocation.MaxAttempts = 1
	}
	doc.Deployments[0].Circuit = catalog.CircuitPolicy{Failures: 1, Window: 3 * time.Second, Cooldown: time.Second}
	doc.Deployments[1].Circuit = catalog.CircuitPolicy{Failures: 3, Window: 6 * time.Second, Cooldown: 2 * time.Second}
	provider := testkit.NewFaultAdapter(streamCapabilities(), testkit.AdapterStep{InvokeError: policyFailure()}, testkit.AdapterStep{InvokeError: policyFailure()}, testkit.AdapterStep{InvokeError: policyFailure()}, policySuccess())
	fixture := newPolicyFixture(doc, provider)
	a, b := fixture.node(t), fixture.node(t)
	invoke := func(node *llmgateway.Engine, id, model string) error {
		r := chatRequest(id, false)
		r.PublicModel = model
		_, err := node.Invoke(context.Background(), contract.Principal{}, r)
		return err
	}
	if err := invoke(a, "circuit-a", "model"); err == nil {
		t.Fatal("provider failure lost")
	}
	if err := invoke(b, "circuit-b", "model"); err == nil || len(provider.Attempts()) != 1 {
		t.Fatalf("node bypassed open circuit: %v %v", provider.Attempts(), err)
	}
	for _, id := range []string{"other-a", "other-b"} {
		if err := invoke(b, id, "other"); err == nil {
			t.Fatal("provider failure lost")
		}
	}
	if len(provider.Attempts()) != 3 {
		t.Fatal("circuit settings crossed deployments")
	}
	fixture.clock.Advance(1100 * time.Millisecond)
	if err := invoke(b, "probe", "model"); err != nil || len(provider.Attempts()) != 4 {
		t.Fatalf("deployment cooldown/probe: %v", err)
	}
}

type policyAuthorizer struct{ denied atomic.Bool }

func (a *policyAuthorizer) Authorize(context.Context, contract.Principal, catalog.Model) error {
	if a.denied.Load() {
		return &contract.Error{Code: contract.ErrorPermission, Message: "denied", HTTPStatus: 403}
	}
	return nil
}

func TestModelCachePolicyReloadAndRevocationAcrossNodes(t *testing.T) {
	doc := twoPolicyModels()
	for i := range doc.Models {
		doc.Models[i].Capabilities = map[string]bool{"exact_cache": true}
	}
	doc.Models[0].Invocation.CacheTTL = time.Second
	doc.Models[1].Invocation.CacheTTL = 10 * time.Second
	steps := make([]testkit.AdapterStep, 12)
	for i := range steps {
		steps[i] = policySuccess()
	}
	provider := testkit.NewFaultAdapter(streamCapabilities(), steps...)
	fixture := newPolicyFixture(doc, provider)
	authorizer := &policyAuthorizer{}
	fixture.authorizer = authorizer
	a, b := fixture.node(t), fixture.node(t)
	invoke := func(node *llmgateway.Engine, id, model string) error {
		r := chatRequest(id, false)
		r.PublicModel = model
		zero := 0.0
		r.Chat.Temperature = &zero
		_, err := node.Invoke(context.Background(), contract.Principal{KeyID: "one"}, r)
		return err
	}
	for _, call := range []struct {
		node      *llmgateway.Engine
		id, model string
	}{{a, "prime-a", "model"}, {b, "hit-a", "model"}, {b, "prime-b", "other"}} {
		if err := invoke(call.node, call.id, call.model); err != nil {
			t.Fatal(err)
		}
	}
	if len(provider.Attempts()) != 2 {
		t.Fatal("nodes did not share cache")
	}
	fixture.clock.Advance(2 * time.Second)
	if err := invoke(b, "expired-a", "model"); err != nil {
		t.Fatal(err)
	}
	if err := invoke(a, "live-b", "other"); err != nil {
		t.Fatal(err)
	}
	if len(provider.Attempts()) != 3 {
		t.Fatal("model TTLs were not independent")
	}
	doc.Revision = 2
	doc.Models[0].Invocation.MaxCacheEntryBytes = 1
	fixture.source.Set(doc)
	for _, node := range []*llmgateway.Engine{a, b} {
		if err := node.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, model := range []string{"model", "other"} {
		for i := 0; i < 2; i++ {
			if err := invoke(a, fmt.Sprintf("size-%s-%d", model, i), model); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(provider.Attempts()) != 6 {
		t.Fatalf("model cache entry bounds crossed models: %v", provider.Attempts())
	}
	authorizer.denied.Store(true)
	if err := invoke(b, "revoked-cache", "other"); err == nil || len(provider.Attempts()) != 6 {
		t.Fatal("cache bypassed revoked access")
	}
	doc.Revision = 3
	doc.Models[0].Invocation.CacheTTL = -1
	fixture.source.Set(doc)
	if err := a.Reload(context.Background()); err == nil || a.Status().Revision != 2 {
		t.Fatal("invalid policy replaced snapshot")
	}
	doc.Revision = 4
	doc.Models[0].Invocation.CacheTTL = 2 * time.Second
	fixture.source.Set(doc)
	if err := a.Reload(context.Background()); err != nil || a.Status().Degraded {
		t.Fatalf("policy repair: %v", err)
	}
	// Applying constructor defaults must not mutate the host's source document.
	source, _ := fixture.source.Load(context.Background(), 0)
	if source.Models[0].Invocation.MaxAttempts != 0 {
		t.Fatal("engine mutated source-owned configuration")
	}
}

type policyObserver struct {
	*testkit.FaultAdapter
	before func(context.Context, contract.Request) error
}

func (a policyObserver) Invoke(ctx context.Context, d catalog.Deployment, r contract.Request) (contract.Response, error) {
	if err := a.before(ctx, r); err != nil {
		return contract.Response{}, err
	}
	return a.FaultAdapter.Invoke(ctx, d, r)
}

func TestModelDeadlineKeepsInflightSnapshotOnReload(t *testing.T) {
	doc := testDocument()
	doc.Models[0].Invocation.RequestTimeout = time.Second
	entered, release := make(chan struct{}), make(chan struct{})
	provider := policyObserver{FaultAdapter: testkit.NewFaultAdapter(streamCapabilities(), policySuccess()), before: func(ctx context.Context, r contract.Request) error {
		if r.ID == "old" {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	fixture := newPolicyFixture(doc, provider)
	engine := fixture.node(t)
	done := make(chan error, 1)
	go func() {
		_, err := engine.Invoke(context.Background(), contract.Principal{}, chatRequest("old", false))
		done <- err
	}()
	<-entered
	doc.Revision = 2
	doc.Models[0].Invocation.RequestTimeout = 10 * time.Millisecond
	fixture.source.Set(doc)
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Invoke(context.Background(), contract.Principal{}, chatRequest("new", false)); err == nil {
		t.Fatal("new model deadline ignored")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("reload changed in-flight deadline: %v", err)
	}
	if completion, ok := fixture.metering.Completion("old"); !ok || completion.Status != "succeeded" {
		t.Fatal("old request not settled")
	}
}

func TestModelStreamDeadlinesOverrideEngineDefaults(t *testing.T) {
	for _, stage := range []string{"first", "idle", "request", "request-after-first"} {
		t.Run(stage, func(t *testing.T) {
			doc := testDocument()
			doc.Models[0].Invocation = catalog.InvocationPolicy{RequestTimeout: time.Second, FirstEventTimeout: time.Second, StreamIdleTimeout: time.Second}
			switch stage {
			case "first":
				doc.Models[0].Invocation.FirstEventTimeout = 15 * time.Millisecond
			case "idle":
				doc.Models[0].Invocation.StreamIdleTimeout = 15 * time.Millisecond
			case "request", "request-after-first":
				doc.Models[0].Invocation.RequestTimeout = 15 * time.Millisecond
			}
			store := testkit.NewMeteringRecorder()
			engine := streamEngine(t, doc, waitingAdapter{first: stage == "idle" || stage == "request-after-first"}, store, llmgateway.Options{RequestTimeout: time.Millisecond, FirstEventTimeout: time.Millisecond, StreamIdleTimeout: time.Millisecond})
			started := time.Now()
			stream, err := engine.Stream(context.Background(), contract.Principal{}, chatRequest("model-stream-"+stage, true))
			if stage == "idle" || stage == "request-after-first" {
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close(context.Background())
				if _, err = stream.Next(context.Background()); err != nil {
					t.Fatal(err)
				}
				_, err = stream.Next(context.Background())
			}
			if err == nil || time.Since(started) < 8*time.Millisecond || time.Since(started) > time.Second {
				t.Fatalf("%s deadline: %v elapsed=%v", stage, err, time.Since(started))
			}
		})
	}
}

func TestHTTPModelDeadlineHasNoImplicitProtocolCap(t *testing.T) {
	for _, cap := range []time.Duration{0, 50 * time.Millisecond} {
		t.Run(cap.String(), func(t *testing.T) {
			doc := testDocument()
			doc.Models[0].Invocation.RequestTimeout = 3 * time.Minute
			var remaining time.Duration
			provider := policyObserver{FaultAdapter: testkit.NewFaultAdapter(streamCapabilities(), policySuccess()), before: func(ctx context.Context, _ contract.Request) error {
				deadline, _ := ctx.Deadline()
				remaining = time.Until(deadline)
				return nil
			}}
			engine := newPolicyFixture(doc, provider).node(t)
			handler, err := engine.Handler(llmgateway.HTTPOptions{Authenticator: llmgateway.AuthenticatorFunc(func(context.Context, string) (contract.Principal, error) { return contract.Principal{}, nil }), Protocol: openai.Options{TotalRequestTimeout: cap}})
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model","messages":[{"role":"user","content":"hi"}]}`))
			handler.ServeHTTP(response, request)
			if response.Code != 200 || (cap == 0 && remaining < 150*time.Second) || (cap > 0 && remaining > cap) {
				t.Fatalf("protocol/model deadline: status=%d remaining=%v", response.Code, remaining)
			}
		})
	}
}

type policyCacheProbe struct {
	llmgateway.ResponseCache
	budgets chan time.Duration
}

func (c policyCacheProbe) record(ctx context.Context) {
	deadline, _ := ctx.Deadline()
	c.budgets <- time.Until(deadline)
}
func (c policyCacheProbe) Get(ctx context.Context, key string) ([]byte, bool, error) {
	c.record(ctx)
	return c.ResponseCache.Get(ctx, key)
}
func (c policyCacheProbe) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	c.record(ctx)
	return c.ResponseCache.Set(ctx, key, value, ttl)
}
func TestCachePortUsesRequestedModelOperationBudget(t *testing.T) {
	doc := twoPolicyModels()
	for i := range doc.Models {
		doc.Models[i].Capabilities = map[string]bool{"exact_cache": true}
	}
	doc.Models[0].Invocation.CacheTimeout = 20 * time.Millisecond
	doc.Models[1].Invocation.CacheTimeout = 60 * time.Millisecond
	fixture := newPolicyFixture(doc, testkit.NewFaultAdapter(streamCapabilities(), policySuccess(), policySuccess()))
	budgets := make(chan time.Duration, 4)
	fixture.cache = policyCacheProbe{ResponseCache: fixture.cache, budgets: budgets}
	engine := fixture.node(t)
	for _, model := range doc.Models {
		r := chatRequest("budget-"+model.Name, false)
		r.PublicModel = model.Name
		zero := 0.0
		r.Chat.Temperature = &zero
		if _, err := engine.Invoke(context.Background(), contract.Principal{KeyID: "one"}, r); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			select {
			case budget := <-budgets:
				if budget <= 0 || budget > model.Invocation.CacheTimeout {
					t.Fatalf("%s cache budget=%v", model.Name, budget)
				}
			default:
				t.Fatal("cache port was not reached")
			}
		}
	}
}
