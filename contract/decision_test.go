package contract

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func decisionFixture(t *testing.T) (*DecisionRequest, *DecisionResponse) {
	t.Helper()
	var request DecisionRequest
	var response DecisionResponse
	if err := json.Unmarshal([]byte(`{"state":{"message":"invoice"},"questions":{"team":{"type":"choice","instructions":"Team?","criteria":{"billing":"Invoice","other":"Other"}},"severity":{"type":"score","instructions":"Severity?","criteria":["Low","High"]},"review":{"type":"noul","instructions":"Review?"}}}`), &request); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"upstream_model":"jev-pinned","answers":{"team":{"type":"choice","choice":"billing","confidence":0.8,"probabilities":{"billing":0.9,"other":0.1}},"severity":{"type":"score","score":0.2,"confidence":0.6,"probabilities":{"0":0.8,"1":0.2},"legend":{"0":"Low","1":"High"}},"review":{"type":"noul","noul":0.5}}}`), &response); err != nil {
		t.Fatal(err)
	}
	return &request, &response
}

func TestDecisionResponseBoundToQuestions(t *testing.T) {
	r, response := decisionFixture(t)
	if err := r.ValidateResponse(response); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*DecisionResponse){
		"missing":            func(r *DecisionResponse) { delete(r.Answers, "review") },
		"extra":              func(r *DecisionResponse) { r.Answers["extra"] = r.Answers["review"] },
		"wrong type":         func(r *DecisionResponse) { a := r.Answers["review"]; a.Type = "score"; r.Answers["review"] = a },
		"unknown option":     func(r *DecisionResponse) { a := r.Answers["team"]; a.Choice = "admin"; r.Answers["team"] = a },
		"not maximum":        func(r *DecisionResponse) { a := r.Answers["team"]; a.Choice = "other"; r.Answers["team"] = a },
		"probability sum":    func(r *DecisionResponse) { *r.Answers["team"].Probabilities["billing"] = 0.2 },
		"null probability":   func(r *DecisionResponse) { r.Answers["team"].Probabilities["other"] = nil },
		"nan":                func(r *DecisionResponse) { *r.Answers["review"].Noul = math.NaN() },
		"score range":        func(r *DecisionResponse) { *r.Answers["severity"].Score = 2 },
		"legend":             func(r *DecisionResponse) { r.Answers["severity"].Legend["1"] = json.RawMessage(`"Wrong"`) },
		"missing confidence": func(r *DecisionResponse) { a := r.Answers["team"]; a.Confidence = nil; r.Answers["team"] = a },
		"noul extra":         func(r *DecisionResponse) { a := r.Answers["review"]; a.Confidence = a.Noul; r.Answers["review"] = a },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req, res := decisionFixture(t)
			mutate(res)
			if req.ValidateResponse(res) == nil {
				t.Fatal("accepted invalid answer")
			}
		})
	}
}

func TestDecisionRequestLimitsAndShapes(t *testing.T) {
	for _, state := range []string{`null`, `1`, `true`, `{"a":1,"a":2}`, `"` + strings.Repeat("x", MaxDecisionBytes) + `"`} {
		r, _ := decisionFixture(t)
		r.State = json.RawMessage(state)
		if r.Validate() == nil {
			t.Fatalf("accepted state of length %d", len(state))
		}
	}
	for _, question := range []string{
		`{"type":"choice","instructions":"?","criteria":[]}`,
		`{"type":"score","instructions":"?","criteria":["one"]}`,
		`{"type":"noul","criteria":{"true":"yes"}}`,
		`{"type":"box","instructions":"?"}`,
		`{"type":"noul","instructions":null}`,
	} {
		r, _ := decisionFixture(t)
		var q DecisionQuestion
		_ = json.Unmarshal([]byte(question), &q)
		r.Questions["bad"] = q
		if r.Validate() == nil {
			t.Fatalf("accepted %s", question)
		}
	}
	r, _ := decisionFixture(t)
	for i := 0; i <= MaxDecisionQuestions; i++ {
		r.Questions[strings.Repeat("q", i+1)] = r.Questions["review"]
	}
	if r.Validate() == nil {
		t.Fatal("accepted too many questions")
	}
	canonical := Request{ID: "r", PublicModel: "m", Operation: OperationDecision, Decision: r, Stream: true}
	if canonical.Validate() == nil {
		t.Fatal("accepted streaming")
	}
}
