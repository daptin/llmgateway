package guardrail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
)

// CompositeFactory combines registered leaf checkers using explicit all/any trees.
// Failure modes, evaluation timeout and audit apply to the whole bound policy.
type CompositeFactory struct{ Registry *Registry }

const (
	maxCompositeDepth = 8
	maxCompositeNodes = 64
	maxCompositeBytes = 64 << 10
)

type compositeNode struct {
	All    json.RawMessage `json:"all"`
	Any    json.RawMessage `json:"any"`
	Kind   json.RawMessage `json:"kind"`
	Config json.RawMessage `json:"config"`
}

type compositeChecker struct {
	all      bool
	children []Checker
}

func (f CompositeFactory) Build(policy catalog.Guardrail) (Checker, error) {
	if len(policy.Config) > maxCompositeBytes {
		return nil, errors.New("composite configuration exceeds 64 KiB")
	}
	count := 0
	return f.build(policy, policy.Config, 1, &count)
}

func (f CompositeFactory) build(policy catalog.Guardrail, raw json.RawMessage, depth int, count *int) (Checker, error) {
	*count += 1
	if depth > maxCompositeDepth || *count > maxCompositeNodes {
		return nil, errors.New("composite exceeds depth 8 or 64 conditions")
	}
	var node compositeNode
	if err := strictConfig(raw, &node); err != nil {
		return nil, err
	}
	forms := 0
	if node.All != nil {
		forms++
	}
	if node.Any != nil {
		forms++
	}
	if node.Kind != nil {
		forms++
	}
	if forms != 1 {
		return nil, errors.New("condition requires exactly one of all, any, or kind/config")
	}
	if node.Kind != nil {
		var kind string
		if err := strictConfig(node.Kind, &kind); err != nil {
			return nil, err
		}
		// Nested groups use all/any, never an opaque recursively built factory config.
		if kind == "composite" {
			return nil, errors.New("nested composite conditions must use all/any")
		}
		factory, ok := f.Registry.Factory(kind)
		if !ok {
			return nil, fmt.Errorf("unregistered condition kind %q", kind)
		}
		policy.Kind, policy.Config = kind, node.Config
		return factory.Build(policy)
	}
	if node.Config != nil {
		return nil, errors.New("all/any groups cannot have config")
	}
	children := node.Any
	all := node.All != nil
	if all {
		children = node.All
	}
	var conditions []json.RawMessage
	if err := strictConfig(children, &conditions); err != nil {
		return nil, err
	}
	if len(conditions) == 0 {
		return nil, errors.New("all/any groups must be nonempty")
	}
	checker := compositeChecker{all: all}
	built := false
	defer func() {
		if !built {
			checker.CloseIdleConnections()
		}
	}()
	for _, child := range conditions {
		built, err := f.build(policy, child, depth+1, count)
		if err != nil {
			return nil, err
		}
		checker.children = append(checker.children, built)
	}
	built = true
	return checker, nil
}

func (c compositeChecker) evaluate(ctx context.Context, check func(Checker) (Decision, error)) (Decision, error) {
	for _, child := range c.children {
		if err := ctx.Err(); err != nil {
			return Decision{}, err
		}
		decision, err := check(child)
		if err != nil {
			return Decision{}, err
		}
		if err := ctx.Err(); err != nil {
			return Decision{}, err
		}
		if decision.Allowed != c.all {
			return Decision{Allowed: decision.Allowed, Reason: "composite_policy"}, nil
		}
	}
	return Decision{Allowed: c.all, Reason: "composite_policy"}, nil
}
func (c compositeChecker) CheckInput(ctx context.Context, request contract.Request) (Decision, error) {
	return c.evaluate(ctx, func(child Checker) (Decision, error) { return child.CheckInput(ctx, request) })
}
func (c compositeChecker) CheckOutput(ctx context.Context, request contract.Request, response contract.Response) (Decision, error) {
	return c.evaluate(ctx, func(child Checker) (Decision, error) { return child.CheckOutput(ctx, request, response) })
}
func (c compositeChecker) CheckStream(ctx context.Context, request contract.Request, event contract.StreamEvent) (Decision, error) {
	return c.evaluate(ctx, func(child Checker) (Decision, error) { return child.CheckStream(ctx, request, event) })
}
func (c compositeChecker) SupportsStreaming() bool {
	for _, child := range c.children {
		if !child.SupportsStreaming() {
			return false
		}
	}
	return true
}
func (c compositeChecker) CacheStable() bool {
	for _, child := range c.children {
		if !child.CacheStable() {
			return false
		}
	}
	return true
}
func (c compositeChecker) CloseIdleConnections() {
	for _, child := range c.children {
		if closer, ok := child.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}
