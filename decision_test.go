package llmgateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/llmgateway"
	"github.com/daptin/llmgateway/adapter"
	"github.com/daptin/llmgateway/adapter/openaicompat"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/guardrail"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/daptin/llmgateway/testkit"
)

type decisionAuthorizer struct{ denied atomic.Bool }

func (a *decisionAuthorizer) Authorize(context.Context, contract.Principal, catalog.Model) error {
	if a.denied.Load() {
		return errors.New("revoked")
	}
	return nil
}

func TestDecisionHTTPInvokeCacheRevocationAndFailedUsage(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer key" {
			t.Error("invalid upstream request")
		}
		var request struct {
			State json.RawMessage `json:"state"`
			Model string          `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Model != "jev-pinned" {
			t.Error("public alias leaked upstream")
		}
		id := "review"
		if strings.Contains(string(request.State), "malformed") {
			id = "wrong"
		}
		fmt.Fprintf(w, `{"model":"jev-resolved","answers":{%q:{"type":"noul","noul":0.5}},"usage":{"input_tokens":20,"output_tokens":3}}`, id)
	}))
	defer upstream.Close()
	document := testDocument()
	document.Providers[0].Type = "typesafe"
	document.Providers[0].BaseURL = upstream.URL + "/v1"
	document.Providers[0].AllowInsecure = true
	document.Providers[0].AllowPrivateNetwork = true
	document.Providers[0].SecretRef = "secret"
	document.Models[0].Operations = []contract.Operation{contract.OperationDecision}
	document.Models[0].Capabilities = map[string]bool{"exact_cache": true}
	document.Deployments[0].Operations = []contract.Operation{contract.OperationDecision}
	document.Deployments[0].UpstreamModel = "jev-pinned"
	document.Deployments[0].Pricing.Rates = map[string]int64{"input_tokens": 1_000_000, "output_tokens": 0}
	document.Models[0].GuardrailIDs = []contract.ID{"phrase"}
	document.Guardrails = []catalog.Guardrail{{ID: "phrase", Name: "no-secret", Kind: "phrase", Phase: "input", Config: json.RawMessage(`{"mode":"deny","patterns":["secret"]}`), FailMode: "closed", Enabled: true}}
	registry := adapter.NewRegistry()
	if err := registry.Register("typesafe", openaicompat.Factory{}); err != nil {
		t.Fatal(err)
	}
	guards := guardrail.NewRegistry()
	_ = guards.Register("phrase", guardrail.PhraseFactory{})
	clock := testkit.NewAutoClock(time.Now())
	meter := testkit.NewMeteringRecorder()
	authorizer := &decisionAuthorizer{}
	engine, err := llmgateway.New(llmgateway.Dependencies{Catalog: testkit.NewCatalogSource(document), Adapters: registry, Secrets: testkit.SecretResolver{"secret": []byte("key")}, Authorizer: authorizer, Metering: meter, Counters: testkit.NewCounterStore(clock.Now), Cache: testkit.NewResponseCache(clock.Now), Guardrails: guards, Telemetry: llmgateway.DiscardTelemetrySink{}, Selector: testkit.NewSelector(0), Clock: clock}, llmgateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Drain(context.Background()); err != nil {
			t.Error(err)
		}
	})
	body := `{"model":"model","state":"invoice","questions":{"review":{"type":"noul","instructions":"Review?"}}}`
	request, err := openai.DecodeDecisionRequest("direct", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	principal := contract.Principal{OwnerID: "owner"}
	result, err := engine.Invoke(context.Background(), principal, request)
	if err != nil || result.Decision == nil || result.Model != "model" || result.Decision.UpstreamModel != "jev-resolved" || result.Usage.CostMicros != 20 {
		t.Fatalf("%+v %v", result, err)
	}
	handler, err := engine.Handler(llmgateway.HTTPOptions{Authenticator: llmgateway.AuthenticatorFunc(func(context.Context, string) (contract.Principal, error) { return principal, nil })})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	httpRequest := httptest.NewRequest("POST", "/v1/systemone", strings.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer key")
	httpRequest.Header.Set("X-Request-ID", "http")
	handler.ServeHTTP(recorder, httpRequest)
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"noul":0.5`) || calls.Load() != 1 {
		t.Fatalf("cache convergence: calls=%d %d %s", calls.Load(), recorder.Code, recorder.Body.String())
	}
	request.ID = "bounded-cache"
	if _, err := engine.Invoke(contract.WithBoundedTokenExposure(context.Background()), principal, request); err != nil || calls.Load() != 1 {
		t.Fatalf("bounded cache: %v", err)
	}
	admissions := meter.Admissions()
	if !admissions[len(admissions)-1].TokensBounded {
		t.Fatal("known cached usage was not bounded")
	}
	authorizer.denied.Store(true)
	request.ID = "revoked"
	if _, err := engine.Invoke(context.Background(), principal, request); err == nil || calls.Load() != 1 || len(meter.Admissions()) != 3 {
		t.Fatalf("revocation bypass: %v", err)
	}
	authorizer.denied.Store(false)
	request.ID = "guardrail"
	request.Decision.State = json.RawMessage(`"s\u0065cret"`)
	if _, err := engine.Invoke(context.Background(), principal, request); err == nil || calls.Load() != 1 {
		t.Fatal("escaped state bypassed guardrail")
	}
	request.ID = "other-owner"
	request.Decision.State = json.RawMessage(`"invoice"`)
	if _, err := engine.Invoke(context.Background(), contract.Principal{OwnerID: "other"}, request); err != nil || calls.Load() != 2 {
		t.Fatal("cache crossed principal boundary")
	}
	request.ID = "failed"
	request.Decision.State = json.RawMessage(`"malformed"`)
	if _, err := engine.Invoke(context.Background(), principal, request); err == nil {
		t.Fatal("accepted malformed result")
	}
	completion, ok := meter.Completion("failed")
	if !ok || completion.Status != "failed" || completion.Usage.InputTokens != 20 || completion.Usage.CostMicros != 20 || completion.Response != nil {
		t.Fatalf("failed usage: %+v", completion)
	}
	request.ID = "quota"
	request.Decision.State = json.RawMessage(`"uncached"`)
	before := calls.Load()
	meter.RejectAdmissions(llmgateway.ErrAdmissionDenied)
	if _, err := engine.Invoke(context.Background(), principal, request); err == nil || calls.Load() != before {
		t.Fatal("admission denial reached provider")
	}
}

func TestDecisionBudgetQuotesIncludeRetriesAndAttemptSettlement(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "retry", 500)
			return
		}
		var request struct {
			State string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		usage := `,"usage":{"input_tokens":20,"output_tokens":3}`
		if request.State == "missing" {
			usage = ""
		}
		fmt.Fprintf(w, `{"model":"jev-pinned","answers":{"review":{"type":"noul","noul":0.5}}%s}`, usage)
	}))
	defer upstream.Close()
	document := testDocument()
	document.Providers[0].Type = "typesafe"
	document.Providers[0].BaseURL = upstream.URL + "/v1"
	document.Providers[0].AllowInsecure = true
	document.Providers[0].AllowPrivateNetwork = true
	document.Providers[0].SecretRef = "key"
	document.Models[0].Operations = []contract.Operation{contract.OperationDecision}
	document.Models[0].Invocation.MaxAttempts = 2
	first := document.Deployments[0]
	first.Operations = []contract.Operation{contract.OperationDecision}
	first.Parameters = json.RawMessage(`{"decision_token_limits":{"input_tokens":1000,"output_tokens":100}}`)
	first.Pricing.Rates = map[string]int64{"input_tokens": 1_000_000, "output_tokens": 0}
	second := first
	second.ID = "second"
	second.Name = "second"
	second.Priority = 1
	second.Parameters = json.RawMessage(`{"decision_token_limits":{"input_tokens":2000,"output_tokens":200}}`)
	second.Pricing.Rates = map[string]int64{"input_tokens": 2_000_000, "output_tokens": 1_000_000}
	document.Deployments = []catalog.Deployment{first, second}
	registry := adapter.NewRegistry()
	_ = registry.Register("typesafe", openaicompat.Factory{})
	clock := testkit.NewAutoClock(time.Now())
	meter := testkit.NewMeteringRecorder()
	source := testkit.NewCatalogSource(document)
	engine, err := llmgateway.New(llmgateway.Dependencies{Catalog: source, Adapters: registry, Secrets: testkit.SecretResolver{"key": []byte("key")}, Authorizer: testkit.AllowAuthorizer{}, Metering: meter, Counters: testkit.NewCounterStore(clock.Now), Cache: llmgateway.DisabledResponseCache{}, Guardrails: guardrail.NewRegistry(), Telemetry: llmgateway.DiscardTelemetrySink{}, Selector: testkit.NewSelector(0), Clock: clock}, llmgateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer engine.Drain(context.Background())
	request, err := openai.DecodeDecisionRequest("retry", []byte(`{"model":"model","state":"invoice","questions":{"review":{"type":"noul","instructions":"Review?"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := contract.WithBoundedTokenExposure(context.Background())
	if _, err := engine.Invoke(ctx, contract.Principal{}, request); err != nil {
		t.Fatal(err)
	}
	admission := meter.Admissions()[0]
	if !admission.TokensBounded || !admission.PricesKnown || admission.EstimatedUsage.InputTokens != 3000 || admission.EstimatedUsage.OutputTokens != 300 || admission.EstimatedUsage.CostMicros != 5200 || len(admission.Quotes) != 2 {
		t.Fatalf("reservation=%+v", admission)
	}
	completion, ok := meter.Completion("retry")
	if !ok || completion.Usage.TotalTokens != 1123 || completion.Usage.CostMicros != 1043 {
		t.Fatalf("settlement=%+v", completion)
	}
	request.ID = "missing"
	request.Decision.State = json.RawMessage(`"missing"`)
	if _, err := engine.Invoke(ctx, contract.Principal{}, request); err != nil {
		t.Fatal(err)
	}
	completion, _ = meter.Completion("missing")
	if !completion.Usage.Estimated || completion.Usage.InputTokens != 1000 || completion.Usage.OutputTokens != 100 {
		t.Fatalf("missing usage did not retain attempt ceiling: %+v", completion)
	}
	document.Revision++
	document.Deployments[1].Parameters = nil
	source.Set(document)
	if err := engine.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	meter.RejectAdmissions(llmgateway.ErrAdmissionDenied)
	request.ID = "missing-attempt-bound"
	before := calls.Load()
	if _, err := engine.Invoke(ctx, contract.Principal{}, request); err == nil || calls.Load() != before {
		t.Fatal("unbounded retry plan reached provider")
	}
	admissions := meter.Admissions()
	if admissions[len(admissions)-1].TokensBounded {
		t.Fatal("missing retry bound was ignored")
	}

}
