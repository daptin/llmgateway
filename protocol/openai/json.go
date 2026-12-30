package openai

import "github.com/daptin/llmgateway/internal/jsonx"

func rejectDuplicateJSONKeys(data []byte) error { return jsonx.RejectDuplicateKeys(data) }
