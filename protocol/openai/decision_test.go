package openai

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/daptin/llmgateway/contract"
)

const decisionRequestBody = `{"model":"allowed","state":{"message":"invoice"},"questions":{"review":{"type":"noul","instructions":"Review?"}}}`

func TestDecisionProtocolAndSharedDecoder(t *testing.T) {
	p := 0.5
	engine := &fakeEngine{snapshot: testSnapshot(t), invokeResult: contract.Response{Model: "allowed", Decision: &contract.DecisionResponse{UpstreamModel: "jev-pinned", Answers: map[string]contract.DecisionAnswer{"review": {Type: "noul", Noul: &p}}}}}
	handler := testHandler(t, engine, fakeAuthenticator{})
	response := perform(handler, http.MethodPost, "/v1/systemone", decisionRequestBody, "key")
	if response.Code != 200 {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	canonical, err := DecodeDecisionRequest(engine.invokeRequest.ID, []byte(decisionRequestBody))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(engine.invokeRequest.Decision)
	want, _ := json.Marshal(canonical.Decision)
	if string(got) != string(want) || engine.invokeRequest.Operation != contract.OperationDecision {
		t.Fatal("HTTP and decoder diverged")
	}
	if !strings.Contains(response.Body.String(), `"noul":0.5`) || strings.Contains(response.Body.String(), `"confidence"`) {
		t.Fatal(response.Body.String())
	}
	for _, body := range []string{
		strings.Replace(decisionRequestBody, `"model":"allowed"`, `"model":"allowed","stream":true`, 1),
		strings.Replace(decisionRequestBody, `"message":"invoice"`, `"message":"invoice","message":"other"`, 1),
		strings.Replace(decisionRequestBody, `"instructions":"Review?"`, `"instructions":"Review?","unexpected":true`, 1),
	} {
		if _, err := DecodeDecisionRequest("r", []byte(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	batch := `{"custom_id":"r","method":"POST","url":"/v1/systemone","body":` + decisionRequestBody + `}`
	if lines, err := DecodeBatchInput([]byte(batch), "/v1/systemone"); err != nil || len(lines) != 1 {
		t.Fatalf("batch: %v", err)
	}
}
