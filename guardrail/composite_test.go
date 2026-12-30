package guardrail

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func compositeRegistry(t *testing.T) *Registry {
	t.Helper()
	registry := NewRegistry()
	for name, factory := range map[string]Factory{"phrase": PhraseFactory{}, "regex": RegexFactory{}, "bounds": BoundsFactory{}, "http": HTTPFactory{}, "composite": CompositeFactory{Registry: registry}} {
		if err := registry.Register(name, factory); err != nil {
			t.Fatal(err)
		}
	}
	return registry
}
func TestCompositeMixedConditionsAndProperties(t *testing.T) {
	registry := compositeRegistry(t)
	factory, _ := registry.Factory("composite")
	checker, err := factory.Build(catalog.Guardrail{Phase: "input", Config: json.RawMessage(`{"all":[{"kind":"phrase","config":{"mode":"allow","patterns":["required"],"case_sensitive":true}},{"any":[{"kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"kind":"phrase","config":{"mode":"deny","patterns":["X"],"case_sensitive":true}}]}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{"required A X": true, "required clean": true, "required X": false, "A": false, "REQUIRED A": false, "prerequired alphabet": true} {
		request := contract.Request{Chat: &contract.ChatRequest{Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: text}}}}}}
		decision, err := checker.CheckInput(context.Background(), request)
		if err != nil || decision.Allowed != want {
			t.Fatalf("%q: %+v %v", text, decision, err)
		}
	}
	if checker.SupportsStreaming() || !checker.CacheStable() {
		t.Fatal("leaf properties were not propagated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := checker.CheckInput(ctx, contract.Request{}); err != context.Canceled {
		t.Fatalf("cancellation: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"allowed":true}`) }))
	defer server.Close()
	checker, err = factory.Build(catalog.Guardrail{Phase: "input", Config: json.RawMessage(fmt.Sprintf(`{"all":[{"kind":"http","config":{"endpoint":%q,"allow_insecure":true,"allow_private_network":true}},{"kind":"bounds","config":{"max_output_tokens":5}}]}`, server.URL))})
	if err != nil || checker.CacheStable() || checker.SupportsStreaming() {
		t.Fatalf("HTTP properties: %v", err)
	}
	defer checker.(interface{ CloseIdleConnections() }).CloseIdleConnections()
	if d, err := checker.CheckInput(context.Background(), contract.Request{MaxOutputTokens: 4}); err != nil || !d.Allowed {
		t.Fatalf("HTTP: %+v %v", d, err)
	}
}
func TestCompositeRejectsMalformedAndUnboundedTrees(t *testing.T) {
	factory := CompositeFactory{Registry: compositeRegistry(t)}
	leaf := `{"kind":"phrase","config":{"mode":"allow","patterns":["A"]}}`
	deep := leaf
	for i := 0; i < 8; i++ {
		deep = `{"all":[` + deep + `]}`
	}
	for _, raw := range []string{`{"all":[` + leaf + `],"kind":null}`, `{"all":[` + leaf + `],"kind":""}`, `null`, `{}`, `{"all":[]}`, `{"any":null}`, `{"all":[null]}`, `{"all":{},"any":[]}`, `{"all":[` + leaf + `],"kind":"phrase"}`, `{"any":[` + leaf + `],"config":{}}`, `{"kind":"unknown","config":{}}`, `{"kind":"composite","config":{}}`, `{"kind":"regex","config":{"mode":"allow","patterns":["["]}}`, `{"all":[` + leaf + `],"extra":1}`, deep, `{"any":[` + strings.TrimSuffix(strings.Repeat(leaf+",", 64), ",") + `]}`, strings.Repeat(" ", 65537) + leaf} {
		if _, err := factory.Build(catalog.Guardrail{Phase: "input", Config: json.RawMessage(raw)}); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	if _, err := factory.Build(catalog.Guardrail{Phase: "both", Config: json.RawMessage(`{"all":[{"kind":"bounds","config":{"max_output_tokens":1}}]}`)}); err == nil {
		t.Fatal("output bounds leaf accepted")
	}
}

func TestCompositeAcceptsExactDepthAndConditionBounds(t *testing.T) {
	factory := CompositeFactory{Registry: compositeRegistry(t)}
	leaf := `{"kind":"phrase","config":{"mode":"allow","patterns":["A"]}}`
	deep := leaf
	for i := 0; i < 7; i++ {
		deep = `{"all":[` + deep + `]}`
	}
	for _, raw := range []string{deep, `{"any":[` + strings.TrimSuffix(strings.Repeat(leaf+",", 63), ",") + `]}`} {
		if _, err := factory.Build(catalog.Guardrail{Phase: "input", Config: json.RawMessage(raw)}); err != nil {
			t.Fatal(err)
		}
	}
}
