package securityaudit

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
)

type LegacyEngine interface {
	Check(ctx context.Context, req Request) (*LegacyDecision, error)
}

type PromptEngine interface {
	EffectiveMode() Mode
	// Enqueue borrows req read-only for this call; implementations must copy
	// any request memory retained after returning.
	Enqueue(ctx context.Context, req Request) error
	Evaluate(ctx context.Context, req Request) (*PromptDecision, error)
	// BlockingFailOpen reports whether a request should pass through when the
	// blocking audit could not be completed.
	BlockingFailOpen() bool
}

type Coordinator struct {
	legacy LegacyEngine
	prompt PromptEngine
}

func NewCoordinator(legacy LegacyEngine, prompt PromptEngine) *Coordinator {
	return &Coordinator{legacy: legacy, prompt: prompt}
}

func (c *Coordinator) Check(ctx context.Context, req Request) Decision {
	if c == nil {
		return allowDecision(nil, nil)
	}
	mode := ModeOff
	if c.prompt != nil {
		mode = c.prompt.EffectiveMode()
	}
	switch mode {
	case ModeAsync:
		// Enqueue is deliberately best-effort. The implementation owns a bounded
		// context and copies request memory before it can outlive the Handler.
		_ = c.prompt.Enqueue(ctx, req)
		legacy, _ := c.checkLegacy(ctx, req)
		return prioritize(legacy, nil, false)
	case ModeBlocking:
		return c.checkBlocking(ctx, req)
	default:
		legacy, _ := c.checkLegacy(ctx, req)
		return prioritize(legacy, nil, false)
	}
}

func (c *Coordinator) checkBlocking(ctx context.Context, req Request) Decision {
	var wg sync.WaitGroup
	wg.Add(2)
	var legacy *LegacyDecision
	var prompt *PromptDecision
	go func() {
		defer wg.Done()
		legacy, _ = c.checkLegacy(ctx, req)
	}()
	go func() {
		defer wg.Done()
		if c.prompt == nil {
			prompt = unavailablePromptDecision(ErrorCodeUnavailable)
			return
		}
		result, err := c.prompt.Evaluate(ctx, req.Clone())
		if err != nil {
			var guardErr *GuardError
			if errors.As(err, &guardErr) &&
				(guardErr.Code == ErrorCodeInvalidResponse || guardErr.Code == ErrorCodeOutputTruncated) {
				// Preserve the specific code: "truncated" tells the operator to
				// raise max_tokens, "invalid" to fix the prompt contract.
				prompt = unavailablePromptDecision(guardErr.Code)
				return
			}
			prompt = unavailablePromptDecision(ErrorCodeUnavailable)
			return
		}
		if result == nil {
			prompt = unavailablePromptDecision(ErrorCodeUnavailable)
			return
		}
		prompt = result
	}()
	wg.Wait()
	return prioritize(legacy, prompt, c.prompt != nil && c.prompt.BlockingFailOpen())
}

func (c *Coordinator) checkLegacy(ctx context.Context, req Request) (*LegacyDecision, error) {
	if c.legacy == nil || req.SkipLegacy {
		return nil, nil
	}
	return c.legacy.Check(ctx, req)
}

func prioritize(legacy *LegacyDecision, prompt *PromptDecision, failOpen bool) Decision {
	if legacy != nil && legacy.Blocked {
		status := legacy.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusForbidden
		}
		code := legacy.ErrorCode
		if code == "" {
			code = "content_policy_violation"
		}
		return Decision{
			Kind: DecisionBlock, HTTPStatus: status, ErrorCode: code, ClientMessage: legacy.Message,
			Legacy: legacy, Prompt: prompt, AllowNextStage: false,
		}
	}
	if prompt == nil {
		return allowDecision(legacy, nil)
	}
	switch prompt.Kind {
	case DecisionBlock:
		// The guard fills these from the active config; fall back to the
		// historical response for any caller that produced a bare decision.
		status, message := prompt.HTTPStatus, prompt.ClientMessage
		if status < MinBlockHTTPStatus || status > MaxBlockHTTPStatus {
			status = http.StatusForbidden
		}
		if strings.TrimSpace(message) == "" {
			message = DefaultBlockMessage
		}
		return Decision{Kind: DecisionBlock, HTTPStatus: status, ErrorCode: ErrorCodeBlocked,
			ClientMessage: message, Legacy: legacy, Prompt: prompt}
	case DecisionInvalid, DecisionUnavailable:
		code := ErrorCodeUnavailable
		if prompt.Kind == DecisionInvalid {
			code = ErrorCodeInvalidResponse
		}
		if failOpen {
			// Kind stays unavailable so gateway logs and metrics still show the
			// audit did not run; only the routing outcome changes.
			return Decision{Kind: prompt.Kind, HTTPStatus: http.StatusOK, ErrorCode: code,
				Legacy: legacy, Prompt: prompt, AllowNextStage: true}
		}
		return Decision{Kind: prompt.Kind, HTTPStatus: http.StatusServiceUnavailable, ErrorCode: code,
			ClientMessage: "提示词安全审计暂时不可用，请稍后重试", Legacy: legacy, Prompt: prompt}
	case DecisionFlag:
		return Decision{Kind: DecisionFlag, HTTPStatus: http.StatusOK, Legacy: legacy, Prompt: prompt, AllowNextStage: true}
	default:
		return allowDecision(legacy, prompt)
	}
}

func allowDecision(legacy *LegacyDecision, prompt *PromptDecision) Decision {
	return Decision{Kind: DecisionAllow, HTTPStatus: http.StatusOK, Legacy: legacy, Prompt: prompt, AllowNextStage: true}
}

func unavailablePromptDecision(code string) *PromptDecision {
	kind := DecisionUnavailable
	if code == ErrorCodeInvalidResponse {
		kind = DecisionInvalid
	}
	return &PromptDecision{Kind: kind, ErrorCode: code, AllowNextStage: false}
}
