package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/daptin/llmgateway/internal/jsonx"
)

const (
	MaxDecisionBytes             = 1 << 20
	MaxDecisionQuestions         = 64
	MaxDecisionOptions           = 255
	MaxDecisionLevels            = 10
	DecisionProbabilityTolerance = 0.001
)

// DecisionRequest evaluates independent typed questions against shared state.
// Raw JSON preserves structured descriptions without interpreting application data.
type DecisionRequest struct {
	State     json.RawMessage             `json:"state"`
	Questions map[string]DecisionQuestion `json:"questions"`
}

type DecisionQuestion struct {
	Type         string          `json:"type"`
	Instructions json.RawMessage `json:"instructions,omitempty"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

type DecisionResponse struct {
	UpstreamModel string                    `json:"upstream_model"`
	Answers       map[string]DecisionAnswer `json:"answers"`
}

// Pointers distinguish a valid zero probability/score from an absent value.
type DecisionAnswer struct {
	Type          string                     `json:"type"`
	Choice        string                     `json:"choice,omitempty"`
	Score         *float64                   `json:"score,omitempty"`
	Noul          *float64                   `json:"noul,omitempty"`
	Confidence    *float64                   `json:"confidence,omitempty"`
	Probabilities map[string]*float64        `json:"probabilities,omitempty"`
	Legend        map[string]json.RawMessage `json:"legend,omitempty"`
}

func decisionValue(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && len(raw) <= MaxDecisionBytes && (raw[0] == '"' || raw[0] == '{' || raw[0] == '[') && json.Valid(raw) && jsonx.RejectDuplicateKeys(raw) == nil
}

func decisionID(id string) bool { return strings.TrimSpace(id) != "" && len(id) <= 200 }

func (r *DecisionRequest) Validate() error {
	if r == nil || !decisionValue(r.State) || len(r.Questions) == 0 || len(r.Questions) > MaxDecisionQuestions {
		return errors.New("decision requires text/JSON state and 1..64 questions")
	}
	bytesUsed := len(r.State)
	for id, question := range r.Questions {
		bytesUsed += len(id) + len(question.Type) + len(question.Instructions) + len(question.Criteria)
		if bytesUsed > MaxDecisionBytes {
			return errors.New("decision payload exceeds 1 MiB")
		}
		if !decisionID(id) {
			return errors.New("invalid decision question ID")
		}
		if len(question.Instructions) != 0 && !decisionValue(question.Instructions) {
			return errors.New("decision instructions must be text, an object, or an array")
		}
		switch question.Type {
		case "choice":
			var options map[string]json.RawMessage
			if !decisionValue(question.Criteria) || json.Unmarshal(question.Criteria, &options) != nil || len(options) < 1 || len(options) > MaxDecisionOptions || len(question.Instructions) == 0 {
				return errors.New("choice requires instructions and 1..255 named criteria")
			}
			for option, description := range options {
				if !decisionID(option) || !decisionValue(description) {
					return errors.New("invalid choice criterion")
				}
			}
		case "score":
			var levels []json.RawMessage
			if !decisionValue(question.Criteria) || json.Unmarshal(question.Criteria, &levels) != nil || len(levels) < 2 || len(levels) > MaxDecisionLevels || len(question.Instructions) == 0 {
				return errors.New("score requires instructions and 2..10 ordered criteria")
			}
			for _, level := range levels {
				if !decisionValue(level) {
					return errors.New("invalid score criterion")
				}
			}
		case "noul":
			if len(question.Criteria) != 0 {
				var criteria map[string]json.RawMessage
				if !decisionValue(question.Criteria) || json.Unmarshal(question.Criteria, &criteria) != nil || len(criteria) != 2 || !decisionValue(criteria["true"]) || !decisionValue(criteria["false"]) {
					return errors.New("noul criteria require true and false descriptions")
				}
			} else if len(question.Instructions) == 0 {
				return errors.New("noul requires instructions or criteria")
			}
		default:
			return fmt.Errorf("unsupported decision question type %q", question.Type)
		}
	}
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > MaxDecisionBytes {
		return errors.New("decision payload exceeds 1 MiB or contains invalid JSON")
	}
	return nil
}

func decisionNumber(value *float64, minimum, maximum float64) bool {
	return value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= minimum && *value <= maximum
}

// ValidateResponse binds the result to the exact questions and answer space.
func (r *DecisionRequest) ValidateResponse(response *DecisionResponse) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if response == nil || strings.TrimSpace(response.UpstreamModel) == "" || len(response.Answers) != len(r.Questions) {
		return errors.New("decision response requires upstream model and exactly one answer per question")
	}
	for id, question := range r.Questions {
		answer, exists := response.Answers[id]
		if !exists || answer.Type != question.Type {
			return errors.New("decision answer ID or type does not match request")
		}
		if question.Type == "noul" {
			if !decisionNumber(answer.Noul, 0, 1) || answer.Score != nil || answer.Choice != "" || answer.Confidence != nil || len(answer.Probabilities) != 0 || len(answer.Legend) != 0 {
				return errors.New("invalid noul answer")
			}
			continue
		}
		if !decisionNumber(answer.Confidence, 0, 1) || answer.Noul != nil {
			return errors.New("invalid decision confidence or answer fields")
		}
		expected := make(map[string]json.RawMessage)
		if question.Type == "choice" {
			_ = json.Unmarshal(question.Criteria, &expected)
			if _, ok := expected[answer.Choice]; !ok || answer.Score != nil || len(answer.Legend) != 0 {
				return errors.New("invalid choice answer")
			}
		} else {
			var levels []json.RawMessage
			_ = json.Unmarshal(question.Criteria, &levels)
			if !decisionNumber(answer.Score, 0, float64(len(levels)-1)) || answer.Choice != "" || len(answer.Legend) != len(levels) {
				return errors.New("invalid score answer")
			}
			for index, level := range levels {
				key := strconv.Itoa(index)
				expected[key] = level
				var provided, requested any
				if json.Unmarshal(answer.Legend[key], &provided) != nil || json.Unmarshal(level, &requested) != nil || !reflect.DeepEqual(provided, requested) {
					return errors.New("score legend does not match criteria")
				}
			}
		}
		if len(answer.Probabilities) != len(expected) {
			return errors.New("decision probability keys do not match criteria")
		}
		var sum float64
		for option := range expected {
			probability := answer.Probabilities[option]
			if !decisionNumber(probability, 0, 1) {
				return errors.New("invalid decision probability")
			}
			sum += *probability
			if question.Type == "choice" && answer.Probabilities[answer.Choice] != nil && *probability > *answer.Probabilities[answer.Choice]+DecisionProbabilityTolerance {
				return errors.New("choice is not a highest-probability option")
			}
		}
		if math.Abs(sum-1) > DecisionProbabilityTolerance {
			return errors.New("decision probabilities must sum to one")
		}
	}
	return nil
}
