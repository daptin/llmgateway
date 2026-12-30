package llmgateway

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/daptin/llmgateway/accounting"
	"github.com/daptin/llmgateway/adapter"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/internal/routing"
)

// settledUsage gives provider-reported token counts precedence. Providers that
// omit usage must never turn a billable request into a zero-usage record, so the
// admission estimate becomes the conservative terminal value and is marked as
// estimated.
func settledUsage(reported, estimate contract.Usage, pricing catalog.Pricing) (contract.Usage, error) {
	usage := reported
	usedEstimate := false
	if tokenUsageEmpty(usage) {
		usage.InputTokens = estimate.InputTokens
		usage.OutputTokens = estimate.OutputTokens
		usage.CacheReadTokens = estimate.CacheReadTokens
		usage.CacheWriteTokens = estimate.CacheWriteTokens
		usage.ReasoningTokens = estimate.ReasoningTokens
		usage.TotalTokens = estimate.TotalTokens
		usedEstimate = !tokenUsageEmpty(estimate)
	}
	usage.Measures = mergedMeasures(estimate.Measures, reported.Measures)
	for name := range estimate.Measures {
		if _, reportedMeasure := reported.Measures[name]; !reportedMeasure {
			usedEstimate = true
		}
	}
	usage.Estimated = reported.Estimated || usedEstimate
	if !usage.Valid() {
		return contract.Usage{}, errors.New("usage is invalid")
	}
	if err := normalizeTokenTotal(&usage); err != nil {
		return contract.Usage{}, err
	}
	usage.CostMicros = 0
	cost, err := accounting.CostMicros(usage, pricing)
	if err != nil {
		return contract.Usage{}, err
	}
	usage.CostMicros = cost
	return usage, nil
}

func normalizeTokenTotal(usage *contract.Usage) error {
	if usage == nil || usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.InputTokens > math.MaxInt64-usage.OutputTokens {
		return errors.New("token usage is invalid or overflows")
	}
	minimum := usage.InputTokens + usage.OutputTokens
	if usage.TotalTokens < minimum {
		usage.TotalTokens = minimum
	}
	return nil
}

func tokenUsageEmpty(usage contract.Usage) bool {
	return usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CacheReadTokens == 0 &&
		usage.CacheWriteTokens == 0 && usage.ReasoningTokens == 0 && usage.TotalTokens == 0
}

func mergedMeasures(estimate, reported map[string]int64) map[string]int64 {
	if len(estimate) == 0 && len(reported) == 0 {
		return nil
	}
	result := make(map[string]int64, len(estimate)+len(reported))
	for name, value := range estimate {
		result[name] = value
	}
	for name, value := range reported {
		result[name] = value
	}
	return result
}

func applyRequestExposure(request *contract.Request) error {
	if request == nil {
		return errors.New("request is required")
	}
	var output int64
	switch request.Operation {
	case contract.OperationDecision:
		if request.Decision == nil {
			return errors.New("decision payload is required")
		}
		raw, err := json.Marshal(request.Decision)
		if err != nil {
			return err
		}
		request.EstimatedUsage.InputTokens = max(request.EstimatedUsage.InputTokens, int64(len(raw)))
		request.EstimatedUsage.Estimated = true
	case contract.OperationChat:
		if request.Chat == nil || request.Chat.N < 0 || request.Chat.MaxCompletionTokens < 0 ||
			(request.Chat.N > 0 && request.Chat.MaxCompletionTokens > math.MaxInt64/int64(request.Chat.N)) {
			return errors.New("chat output exposure overflows")
		}
		output = request.Chat.MaxCompletionTokens * int64(request.Chat.N)
	case contract.OperationTextCompletion:
		if request.TextCompletion == nil || request.TextCompletion.BestOf < 0 || request.TextCompletion.MaxTokens < 0 ||
			(request.TextCompletion.BestOf > 0 && request.TextCompletion.MaxTokens > math.MaxInt64/int64(request.TextCompletion.BestOf)) {
			return errors.New("text completion output exposure overflows")
		}
		output = request.TextCompletion.MaxTokens * int64(request.TextCompletion.BestOf)
		request.MaxOutputTokens = output
	case contract.OperationResponses:
		output = request.MaxOutputTokens
	}
	if request.EstimatedUsage.OutputTokens < output {
		request.EstimatedUsage.OutputTokens = output
		request.EstimatedUsage.Estimated = true
	}
	return normalizeTokenTotal(&request.EstimatedUsage)
}

func reservationExposure(prepared preparedRequest, attempts []routing.Attempt) (contract.Usage, []contract.Usage, bool, error) {
	if len(attempts) == 0 {
		return contract.Usage{}, nil, false, errors.New("route plan has no attempts")
	}
	exposure := contract.Usage{Estimated: true}
	perAttempt := make([]contract.Usage, 0, len(attempts))
	bounded := textExposureBounded(prepared.request)
	if prepared.request.Operation == contract.OperationDecision {
		bounded = true
	}
	for _, attempt := range attempts {
		estimate := prepared.request.EstimatedUsage
		if prepared.boundedTokens && prepared.request.Operation == contract.OperationDecision {
			quoter, ok := prepared.runtime.adapters[attempt.Provider.ID].(adapter.UsageQuoter)
			if !ok {
				bounded = false
			} else {
				type quoteResult struct {
					usage   contract.Usage
					bounded bool
				}
				quote, err := callExtension("adapter usage quote", func() (quoteResult, error) {
					usage, bounded, err := quoter.QuoteUsage(attempt.Deployment, prepared.request)
					return quoteResult{usage, bounded}, err
				})
				if err != nil {
					return contract.Usage{}, nil, false, err
				}
				if quote.bounded {
					estimate = quote.usage
					if !estimate.Valid() || estimate.InputTokens <= 0 {
						return contract.Usage{}, nil, false, errors.New("invalid provider usage bound")
					}
				} else {
					bounded = false
				}
			}
		} else if prepared.request.Operation == contract.OperationDecision {
			bounded = false
		}
		usage, err := settledUsage(contract.Usage{}, estimate, attempt.Deployment.Pricing)
		if err != nil {
			return contract.Usage{}, nil, false, err
		}
		perAttempt = append(perAttempt, usage)
		exposure, err = addUsage(exposure, usage)
		if err != nil {
			return contract.Usage{}, nil, false, err
		}
	}
	return exposure, perAttempt, bounded, nil
}

func aggregateAttemptUsage(attempts []contract.Attempt) (contract.Usage, error) {
	var total contract.Usage
	for _, attempt := range attempts {
		var err error
		total, err = addUsage(total, attempt.Usage)
		if err != nil {
			return contract.Usage{}, err
		}
	}
	return total, nil
}

func addUsage(left, right contract.Usage) (contract.Usage, error) {
	if !left.Valid() || !right.Valid() {
		return contract.Usage{}, errors.New("aggregate usage is invalid")
	}
	values := [][2]int64{
		{left.InputTokens, right.InputTokens}, {left.OutputTokens, right.OutputTokens},
		{left.CacheReadTokens, right.CacheReadTokens}, {left.CacheWriteTokens, right.CacheWriteTokens},
		{left.ReasoningTokens, right.ReasoningTokens}, {left.TotalTokens, right.TotalTokens},
		{left.CostMicros, right.CostMicros},
	}
	sums := make([]int64, len(values))
	for index, pair := range values {
		if pair[0] > math.MaxInt64-pair[1] {
			return contract.Usage{}, errors.New("aggregate usage overflows")
		}
		sums[index] = pair[0] + pair[1]
	}
	measures := make(map[string]int64, len(left.Measures)+len(right.Measures))
	for name, value := range left.Measures {
		measures[name] = value
	}
	for name, value := range right.Measures {
		if measures[name] > math.MaxInt64-value {
			return contract.Usage{}, errors.New("aggregate usage measure overflows")
		}
		measures[name] += value
	}
	if len(measures) == 0 {
		measures = nil
	}
	return contract.Usage{
		InputTokens: sums[0], OutputTokens: sums[1], CacheReadTokens: sums[2], CacheWriteTokens: sums[3],
		ReasoningTokens: sums[4], TotalTokens: sums[5], CostMicros: sums[6], Estimated: left.Estimated || right.Estimated,
		Measures: measures,
	}, nil
}

// textExposureBounded excludes provider-sized media and native external tools.
func textExposureBounded(request contract.Request) bool {
	if request.Operation != contract.OperationChat || request.Chat == nil || request.Chat.MaxCompletionTokens <= 0 {
		return false
	}
	for _, message := range request.Chat.Messages {
		for _, part := range message.Content {
			if part.Type != "text" && part.Type != "input_text" && part.Type != "output_text" && part.Type != "refusal" {
				return false
			}
		}
	}
	for _, tool := range request.Chat.Tools {
		if tool.Type != "function" {
			return false
		}
	}
	return true
}

// Token pricing must cover input and output, or total tokens alone. Zero is an
// explicit free rate; an omitted price is not free. Mixed/category-specific
// schedules are not accepted as a complete price for a budgeted text request.
func tokenPricesKnown(pricing catalog.Pricing) bool {
	_, total := pricing.Rates["total_tokens"]
	_, input := pricing.Rates["input_tokens"]
	_, output := pricing.Rates["output_tokens"]
	if total {
		return len(pricing.Rates) == 1
	}
	if !input || !output {
		return false
	}
	return len(pricing.Rates) == 2
}

func applyBoundedTextExposure(request *contract.Request) error {
	if !textExposureBounded(*request) {
		return nil
	}
	raw, err := json.Marshal(request.Chat)
	if err != nil {
		return err
	}
	input := int64(len(raw)) + 256*int64(len(request.Chat.Messages)+len(request.Chat.Tools)+1)
	if request.EstimatedUsage.InputTokens < input {
		request.EstimatedUsage.InputTokens = input
	}
	request.EstimatedUsage.Estimated = true
	return normalizeTokenTotal(&request.EstimatedUsage)
}

// In a budgeted text request an absent category must not become free exposure.
// Zero cannot prove absence versus a provider's omitted field, so retain that
// category's conservative estimate and identify the settlement as estimated.
func (prepared preparedRequest) settledUsage(reported contract.Usage, pricing catalog.Pricing) (contract.Usage, error) {
	if prepared.boundedTokens {
		if reported.InputTokens == 0 {
			reported.InputTokens = prepared.request.EstimatedUsage.InputTokens
			reported.Estimated = true
		}
		if reported.OutputTokens == 0 {
			reported.OutputTokens = prepared.request.EstimatedUsage.OutputTokens
			reported.Estimated = true
		}
	}
	return settledUsage(reported, prepared.request.EstimatedUsage, pricing)
}

// Decision deployments can have different provider-contract bounds. Retain the
// chosen attempt's reservation when its reported token categories are absent.
func (prepared preparedRequest) settledAttemptUsage(reported contract.Usage, pricing catalog.Pricing, index int) (contract.Usage, error) {
	if prepared.request.Operation == contract.OperationDecision && prepared.boundedTokens && prepared.exposureBounded {
		prepared.request.EstimatedUsage = prepared.attemptExposure[index]
	}
	return prepared.settledUsage(reported, pricing)
}
