package llm

import (
	"context"

	"github.com/anthropics/anthropic-sdk-go"
)

// maxCacheBreakpoints is the most cache_control markers one Anthropic request
// may carry.
const maxCacheBreakpoints = 4

// promptCachingEnabled reports whether this provider marks cache breakpoints
// on the requests it builds. It is on unless prompt_caching is set to false.
func (c *AnthropicClient) promptCachingEnabled() bool {
	return c.pc == nil || c.pc.PromptCaching == nil || *c.pc.PromptCaching
}

// usesRawAnthropicMessages reports whether the request is passed through as
// the caller's own Anthropic JSON. Those requests keep whatever cache_control
// the caller chose, so no breakpoints are added to them.
func usesRawAnthropicMessages(ctx context.Context) bool {
	raw, ok := anthropicRawFromContext(ctx)
	return ok && len(raw.Messages) > 0
}

// applyPromptCaching marks prompt cache breakpoints on a request built from
// chat history. An agent loop resends the same tools, system prompt and
// growing history on every iteration, so caching that prefix makes each
// later request read the earlier ones from cache instead of paying for them
// again.
//
// Breakpoints go, in render order, on the last tool, the last system block
// and the last block of the last message; the last one moves forward each
// turn and the API's lookback finds the previous turn's entry. A place that
// already carries a marker keeps it, and no more than four are set in all.
// Prefixes shorter than the model's minimum are simply not cached.
func applyPromptCaching(params *anthropic.MessageNewParams) {
	used := countCacheBreakpoints(params)
	mark := func(cc *anthropic.CacheControlEphemeralParam) {
		if cc == nil || cc.Type != "" || used >= maxCacheBreakpoints {
			return
		}
		*cc = anthropic.NewCacheControlEphemeralParam()
		used++
	}

	if n := len(params.Tools); n > 0 {
		mark(params.Tools[n-1].GetCacheControl())
	}
	if n := len(params.System); n > 0 {
		mark(&params.System[n-1].CacheControl)
	}
	if n := len(params.Messages); n > 0 {
		blocks := params.Messages[n-1].Content
		// Thinking blocks can't carry a marker; use the last block that can.
		for i := len(blocks) - 1; i >= 0; i-- {
			if cc := blocks[i].GetCacheControl(); cc != nil {
				if text := blocks[i].OfText; text != nil && text.Text == "" {
					continue
				}
				mark(cc)
				break
			}
		}
	}
}

// countCacheBreakpoints counts the cache_control markers already on params.
func countCacheBreakpoints(params *anthropic.MessageNewParams) int {
	n := 0
	for _, t := range params.Tools {
		if cc := t.GetCacheControl(); cc != nil && cc.Type != "" {
			n++
		}
	}
	for _, s := range params.System {
		if s.CacheControl.Type != "" {
			n++
		}
	}
	for _, m := range params.Messages {
		for _, b := range m.Content {
			if cc := b.GetCacheControl(); cc != nil && cc.Type != "" {
				n++
			}
		}
	}
	return n
}
