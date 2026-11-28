package engine

import (
	"encoding/json"
)

// UsageFromResponseBody parses a (possibly streaming, possibly
// non-streaming) downstream response body and returns a sparsely populated
// UsageBlock. The helper is tolerant of partial / fragmented SSE bodies:
// a stream whose final usage event has not yet arrived will simply return
// a UsageBlock with whichever fields were already seen (which the caller
// is expected to merge into a running accumulator).
//
// Returns (nil, false) if the body isn't a recognised usage shape or
// fails to parse. Callers that receive (nil, false) should leave their
// accumulator untouched.
func UsageFromResponseBody(body []byte) (*UsageBlock, bool) {
	if len(body) == 0 {
		return nil, false
	}
	// Top-level array → batch-style response without per-row usage.
	bodyTrim := body
	if bodyTrim[0] == '[' {
		return nil, false
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(bodyTrim, &doc); err != nil {
		return nil, false
	}
	return UsageFromDecodedUsage(doc)
}

// UsageFromDecodedUsage walks a decoded JSON value that *may* contain a
// usage block (either at the top level, in a `message` wrapper, or
// inside `usageMetadata`) and returns the corresponding UsageBlock. The
// function is intentionally permissive about which shape the upstream
// picked — Anthropic streaming wraps usage under `message`, OpenAI puts
// it at the top level, Gemini uses `usageMetadata`.
func UsageFromDecodedUsage(doc map[string]interface{}) (*UsageBlock, bool) {
	usage, ok := locateUsageBlock(doc)
	if !ok {
		return nil, false
	}
	return usageFromMap(usage), true
}

// locateUsageBlock returns the map whose keys are cache token fields, no
// matter where in the envelope the upstream put it. Returns nil/false
// when no recognised location carries a usage block.
func locateUsageBlock(doc map[string]interface{}) (map[string]interface{}, bool) {
	if u, ok := doc["usage"].(map[string]interface{}); ok && looksLikeUsage(u) {
		return u, true
	}
	if m, ok := doc["message"].(map[string]interface{}); ok {
		if u, ok := m["usage"].(map[string]interface{}); ok && looksLikeUsage(u) {
			return u, true
		}
	}
	// Responses API SSE events (e.g. response.completed) wrap the usage under
	// `response.usage` rather than at the top level — the whole event is
	// `{"type":"response.completed","response":{...,"usage":{...}}}`.
	if r, ok := doc["response"].(map[string]interface{}); ok {
		if u, ok := r["usage"].(map[string]interface{}); ok && looksLikeUsage(u) {
			return u, true
		}
	}
	if u, ok := doc["usageMetadata"].(map[string]interface{}); ok && looksLikeUsage(u) {
		return u, true
	}
	return nil, false
}

// looksLikeUsage returns true when m contains at least one cache-relevant
// token field. We require *some* signal — request blocks that contain
// only `output_tokens` for a non-streaming response would be noise.
func looksLikeUsage(m map[string]interface{}) bool {
	candidates := []string{
		"input_tokens", "output_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens",
		"prompt_tokens", "completion_tokens", "cached_tokens",
		"promptTokenCount", "candidatesTokenCount",
		"cachedContentTokenCount",
	}
	for _, k := range candidates {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// cacheReadAliases returns the prompt-cache hit count under whichever alias
// the upstream used, and whether that count is a *subset* of the prompt total
// rather than a figure reported beside a fresh-input count.
//
// Anthropic names it cache_read_input_tokens and excludes it from input_tokens.
// OpenAI names it cached_tokens (Chat Completions) or
// input_tokens_details.cached_tokens (Responses) and includes it in the prompt
// total. Gemini names it cachedContentTokenCount and also includes it.
//
// Anthropic-shaped gateways run by other vendors (Qwen's /v1/messages endpoint,
// for one) emit both spellings for the same hit count. They are aliases, never
// two separate amounts of cached prompt — adding them doubles the hits and
// pushes the cache-hit rate above 100%. The explicit Anthropic field wins so
// the fresh-input convention is preserved.
func cacheReadAliases(m map[string]interface{}) (int64, bool, bool) {
	if v, ok := m["cache_read_input_tokens"]; ok {
		return asInt64(v), false, true
	}
	if v, ok := m["cached_tokens"]; ok {
		return asInt64(v), true, true
	}
	if details, ok := m["prompt_tokens_details"].(map[string]interface{}); ok {
		if v, ok := details["cached_tokens"]; ok {
			return asInt64(v), true, true
		}
	}
	// Responses API (e.g. ChatGPT/Codex) nests the count under
	// input_tokens_details.cached_tokens.
	if details, ok := m["input_tokens_details"].(map[string]interface{}); ok {
		if v, ok := details["cached_tokens"]; ok {
			return asInt64(v), true, true
		}
	}
	if v, ok := m["cachedContentTokenCount"]; ok {
		return asInt64(v), true, true
	}
	return 0, false, false
}

// usageFromMap converts a decoded JSON usage map into a UsageBlock. All
// fields are pointers so we can preserve "absent" semantics: a stream
// that reported only one side of the usage on a particular event keeps
// the other side unset so a later merge doesn't clobber a non-zero
// value with a zero default.
//
// Every recognised spelling of the cache-hit count collapses into
// CacheReadTokens, and InputTokens always ends up holding only the freshly
// processed prompt. That single convention is what makes the hit rate
// cached/(input+cached+creation) correct for all four formats.
func usageFromMap(m map[string]interface{}) *UsageBlock {
	u := &UsageBlock{}
	for k, v := range m {
		switch k {
		case "input_tokens", "prompt_tokens", "promptTokenCount":
			u.InputTokens = ptrInt(asInt64(v))
		case "output_tokens", "completion_tokens", "candidatesTokenCount":
			u.OutputTokens = ptrInt(asInt64(v))
		case "cache_creation_input_tokens":
			u.CacheCreationTokens = ptrInt(asInt64(v))
		}
	}
	cached, isSubsetOfInput, present := cacheReadAliases(m)
	if !present {
		return u
	}
	u.CacheReadTokens = ptrInt(cached)
	// When the count is a subset of the reported prompt total, subtract it so
	// InputTokens means "freshly processed" everywhere downstream. A malformed
	// count (cached > total, or negative) is left alone: preserving the reported
	// total is safer than inventing a negative fresh-input value.
	if isSubsetOfInput && u.InputTokens != nil && cached >= 0 && cached <= *u.InputTokens {
		u.InputTokens = ptrInt(*u.InputTokens - cached)
	}
	return u
}

// ptrInt is a tiny helper to take the address of a literal int64
// without intermediate variables.
func ptrInt(v int64) *int64 { return &v }

// asInt64 coerces a decoded JSON numeric value to int64. encoding/json
// always decodes numbers to float64; defensive coercion lets us accept
// any numeric kind without panicking on weird inputs.
func asInt64(v interface{}) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, _ := n.Int64()
		return i
	default:
		return 0
	}
}
