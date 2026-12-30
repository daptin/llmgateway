package openaicompat

import (
	"bytes"
	"errors"
	"math"

	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/internal/jsonx"
)

// These are backend assertions about the provider's actual contract, not
// public request controls or token caps sent to an endpoint that lacks them.
type decisionTokenLimits struct {
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
}

func (limits decisionTokenLimits) validate() error {
	if limits.InputTokens == nil || limits.OutputTokens == nil || *limits.InputTokens <= 0 || *limits.OutputTokens < 0 || *limits.InputTokens > math.MaxInt64-*limits.OutputTokens {
		return errors.New("decision_token_limits requires positive input_tokens, explicit nonnegative output_tokens, and a nonoverflowing total")
	}
	return nil
}

func (a *Adapter) QuoteUsage(deployment catalog.Deployment, request contract.Request) (contract.Usage, bool, error) {
	if request.Operation != contract.OperationDecision {
		return contract.Usage{}, false, nil
	}
	parameters, err := parseDeploymentParameters(deployment.Parameters)
	if err != nil {
		return contract.Usage{}, false, err
	}
	limits := parameters.DecisionTokenLimits
	if limits == nil {
		return contract.Usage{}, false, nil
	}
	input, output := *limits.InputTokens, *limits.OutputTokens
	return contract.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output, Estimated: true}, true, nil
}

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
