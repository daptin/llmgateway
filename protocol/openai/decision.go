package openai

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/daptin/llmgateway/contract"
)

// DecodeDecisionRequest is shared by HTTP and host action callers.
func DecodeDecisionRequest(id contract.ID, body []byte) (contract.Request, error) {
	invalid := func(err error) (contract.Request, error) {
		return contract.Request{}, gatewayError(contract.ErrorInvalidRequest, "invalid decision request", http.StatusBadRequest, false, err)
	}
	if len(body) > contract.MaxDecisionBytes {
		return invalid(nil)
	}
	if err := rejectDuplicateJSONKeys(body); err != nil {
		return invalid(err)
	}
	var wire struct {
		Model     string                               `json:"model"`
		State     json.RawMessage                      `json:"state"`
		Questions map[string]contract.DecisionQuestion `json:"questions"`
	}
	if err := decodeStrict(body, &wire); err != nil {
		return invalid(err)
	}
	request := contract.Request{ID: id, PublicModel: strings.TrimSpace(wire.Model), Operation: contract.OperationDecision,
		Decision:       &contract.DecisionRequest{State: wire.State, Questions: wire.Questions},
		EstimatedUsage: contract.Usage{InputTokens: int64(len(body)), TotalTokens: int64(len(body)), Estimated: true}}
	if err := request.Validate(); err != nil {
		return invalid(err)
	}
	return request, nil
}

func (h *Handler) decision(response http.ResponseWriter, request *http.Request) {
	id, principal, ok := h.authenticatedRequest(response, request)
	if !ok {
		return
	}
	body, err := readJSONBody(response, request, min(h.maxBody, contract.MaxDecisionBytes))
	if err != nil {
		writeError(response, err, id)
		return
	}
	canonical, err := DecodeDecisionRequest(id, body)
	if err != nil {
		writeError(response, err, id)
		return
	}
	result, err := h.engine.Invoke(request.Context(), principal, canonical)
	if err != nil {
		writeError(response, err, id)
		return
	}
	if err := canonical.Decision.ValidateResponse(result.Decision); err != nil {
		writeError(response, gatewayError(contract.ErrorProvider, "invalid decision result", http.StatusBadGateway, false, err), id)
		return
	}
	writeJSON(response, http.StatusOK, id, map[string]any{"model": result.Model, "upstream_model": result.Decision.UpstreamModel, "answers": result.Decision.Answers, "usage": map[string]any{"input_tokens": result.Usage.InputTokens, "output_tokens": result.Usage.OutputTokens, "total_tokens": result.Usage.TotalTokens, "estimated": result.Usage.Estimated}})
}
