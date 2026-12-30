package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	baseadapter "github.com/daptin/llmgateway/adapter"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
)

const decisionInput = `{"model":"public","state":"invoice","questions":{"team":{"type":"choice","instructions":"Team?","criteria":{"billing":"Invoices","other":"Other"}},"review":{"type":"noul","instructions":"Review?"}}}`
const decisionOutput = `{"model":"jev-pinned","answers":{"team":{"type":"choice","choice":"billing","confidence":0.8,"probabilities":{"billing":0.9,"other":0.1}},"review":{"type":"noul","noul":0.5}},"usage":{"input_tokens":123,"output_tokens":12}}`

func TestDecisionAdapterUsesSharedTransportAndValidatesAnswers(t *testing.T) {
	request, err := openai.DecodeDecisionRequest("r", []byte(decisionInput))
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{
		"valid":        decisionOutput,
		"wrong option": strings.Replace(decisionOutput, `"choice":"billing"`, `"choice":"admin"`, 1),
		"wrong id":     strings.Replace(decisionOutput, `"review":{`, `"unknown":{`, 1),
		"null":         strings.Replace(decisionOutput, `"noul":0.5`, `"noul":null`, 1),
		"duplicate":    strings.Replace(decisionOutput, `"noul":0.5`, `"noul":0.5,"noul":1`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer secret-key" {
					t.Errorf("bad destination/auth")
				}
				body, _ := io.ReadAll(r.Body)
				var wire map[string]any
				_ = json.Unmarshal(body, &wire)
				if wire["model"] != "upstream-model" || wire["state"] != "invoice" {
					t.Errorf("bad request: %s", body)
				}
				_, _ = io.WriteString(w, payload)
			}))
			defer server.Close()
			a := buildAdapter(t, server, `{}`, Factory{})
			defer a.CloseIdleConnections()
			result, err := a.Invoke(context.Background(), deployment(), request)
			if name == "valid" {
				if err != nil || result.Decision == nil || result.Decision.UpstreamModel != "jev-pinned" || result.Usage.InputTokens != 123 {
					t.Fatalf("%#v %v", result, err)
				}
			} else {
				if err == nil || result.Decision != nil {
					t.Fatalf("accepted malformed answers: %#v %v", result, err)
				}
				if name != "duplicate" && result.Usage.InputTokens != 123 {
					t.Fatal("lost parsed provider usage")
				}
			}
		})
	}
}

func TestTypeSafeProviderCapabilitiesAndNetworkPolicy(t *testing.T) {
	factory := Factory{}
	instance, err := factory.Build(context.Background(), catalog.Provider{Type: "typesafe"}, baseadapter.NewSecret([]byte("key")))
	if err != nil {
		t.Fatal(err)
	}
	a := instance.(*Adapter)
	defer a.CloseIdleConnections()
	if a.baseURL.String() != "https://api.typesafe.ai/v1" || len(a.Capabilities().Operations) != 1 || !a.Capabilities().Supports(contract.OperationDecision) {
		t.Fatal("invalid TypeSafe capabilities")
	}
	if _, err := a.Invoke(context.Background(), deployment(), contract.Request{Operation: contract.OperationChat}); !errors.Is(err, baseadapter.ErrUnsupportedOperation) {
		t.Fatalf("accepted chat: %v", err)
	}
	for _, provider := range []catalog.Provider{{Type: "typesafe", BaseURL: "http://example.com/v1"}, {Type: "typesafe", BaseURL: "https://127.0.0.1/v1"}} {
		if _, err := factory.Build(context.Background(), provider, baseadapter.NewSecret([]byte("key"))); err == nil {
			t.Fatal("bypassed network restrictions")
		}
	}
	if _, err := parseDeploymentParameters(json.RawMessage(`{"decision":{"questions":{}}}`)); err == nil {
		t.Fatal("allowed canonical override")
	}
}

func TestDecisionUsageQuoteUsesOnlyBackendLimits(t *testing.T) {
	request, err := openai.DecodeDecisionRequest("r", []byte(decisionInput))
	if err != nil {
		t.Fatal(err)
	}
	a := &Adapter{}
	if _, bounded, err := a.QuoteUsage(deployment(), request); err != nil || bounded {
		t.Fatalf("unconfigured quote: %v %v", bounded, err)
	}
	for _, invalid := range []string{`{}`, `{"input_tokens":1}`, `{"input_tokens":0,"output_tokens":1}`, `{"input_tokens":10,"output_tokens":-1}`, `{"input_tokens":9223372036854775807,"output_tokens":1}`} {
		if _, _, err := a.QuoteUsage(deploymentWithParameters(`{"decision_token_limits":`+invalid+`}`), request); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	d := deploymentWithParameters(`{"decision_token_limits":{"input_tokens":4096,"output_tokens":512},"decision":{"vendor_setting":true}}`)
	quote, bounded, err := a.QuoteUsage(d, request)
	if err != nil || !bounded || quote.InputTokens != 4096 || quote.OutputTokens != 512 || quote.TotalTokens != 4608 {
		t.Fatalf("quote=%+v bounded=%v err=%v", quote, bounded, err)
	}
	encoded, err := encodeRequest(d, request)
	if err != nil || strings.Contains(string(encoded.body), "decision_token_limits") || !strings.Contains(string(encoded.body), "vendor_setting") {
		t.Fatalf("backend limits leaked upstream: %s %v", encoded.body, err)
	}
	if _, err := openai.DecodeDecisionRequest("r", []byte(strings.Replace(decisionInput, `"state":`, `"decision_token_limits":{"input_tokens":1,"output_tokens":1},"state":`, 1))); err == nil {
		t.Fatal("caller selected trusted bounds")
	}
}

func TestDecisionProviderCannotReturnAnswersBeyondDeclaredUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, decisionOutput) }))
	defer server.Close()
	a := buildAdapter(t, server, `{}`, Factory{})
	defer a.CloseIdleConnections()
	request, err := openai.DecodeDecisionRequest("r", []byte(decisionInput))
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.Invoke(context.Background(), deploymentWithParameters(`{"decision_token_limits":{"input_tokens":100,"output_tokens":10}}`), request)
	var providerErr *contract.Error
	if !errors.As(err, &providerErr) || providerErr.Retryable || result.Decision != nil || result.Usage.InputTokens != 123 || result.Usage.OutputTokens != 12 {
		t.Fatalf("provider contract violation: %+v %v", result, err)
	}
}
