package openaicompat

import (
	"bytes"

	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/internal/jsonx"
)

func decodeDecisionResponse(request contract.Request, payload []byte) (contract.Response, error) {
	var wire struct {
		Model   string                             `json:"model"`
		Answers map[string]contract.DecisionAnswer `json:"answers"`
		Usage   usageWire                          `json:"usage"`
	}
	if err := jsonx.RejectDuplicateKeys(payload); err != nil {
		return contract.Response{}, providerFailure("upstream returned invalid decision JSON", err)
	}
	if err := jsonx.DecodeOne(bytes.NewReader(payload), &wire); err != nil {
		return contract.Response{Usage: canonicalUsage(wire.Usage)}, providerFailure("upstream returned an invalid decision response", err)
	}
	result := contract.Response{Decision: &contract.DecisionResponse{UpstreamModel: wire.Model, Answers: wire.Answers}, Usage: canonicalUsage(wire.Usage)}
	if err := request.Decision.ValidateResponse(result.Decision); err != nil {
		// Retain provider usage for terminalization, but never expose partial answers.
		result.Decision = nil
		return result, providerFailure("upstream returned invalid decision answers", err)
	}
	return result, nil
}
