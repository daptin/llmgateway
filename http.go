package llmgateway

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/daptin/llmgateway/contract"

	"github.com/daptin/llmgateway/protocol/openai"
)

// HTTPOptions configures the strict OpenAI-compatible HTTP surface. The
// authenticator is supplied here so hosts that invoke the engine directly do
// not need to configure an unused HTTP authentication path.
type HTTPOptions struct {
	Authenticator Authenticator
	Protocol      openai.Options
}

// Handler exposes the engine's supported OpenAI-compatible HTTP routes.
func (e *Engine) Handler(options HTTPOptions) (http.Handler, error) {
	protocolHandler, err := openai.NewHandler(httpEngine{e}, options.Authenticator, options.Protocol)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/", protocolHandler)
	mux.Handle("/ocr", protocolHandler)
	mux.Handle("/rerank", protocolHandler)
	mux.HandleFunc("GET /healthz", func(response http.ResponseWriter, _ *http.Request) {
		writeStatus(response, http.StatusOK, e.Status())
	})
	mux.HandleFunc("GET /readyz", func(response http.ResponseWriter, _ *http.Request) {
		status := e.Status()
		code := http.StatusOK
		if !status.Ready || status.Degraded {
			code = http.StatusServiceUnavailable
		}
		writeStatus(response, code, status)
	})
	return mux, nil
}

// The HTTP adapter exposes the captured stream interval without changing the
// public direct-stream interface or resolving a second catalog snapshot.
type httpEngine struct{ *Engine }

func (e httpEngine) Stream(ctx context.Context, principal contract.Principal, request contract.Request, policy func(time.Duration) error) (contract.EventStream, error) {
	return e.Engine.stream(ctx, principal, request, policy)
}

func writeStatus(response http.ResponseWriter, code int, status Status) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(code)
	_ = json.NewEncoder(response).Encode(status)
}
