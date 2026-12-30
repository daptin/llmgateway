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
