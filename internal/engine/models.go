package engine

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// modelEntry is one routable model ID together with the provider that answers
// for it. Both the OpenAI and Anthropic listings render the same entries; only
// the wire shape differs.
type modelEntry struct {
	ID       string
	Provider string
	OwnedBy  string
	Source   string
}

// modelRecord is one entry in the OpenAI-compatible /v1/models listing.
//
// The struct deliberately carries no display name. OpenAI's schema is
// (id, object, created, owned_by) and clients that meet an extra `name` field
// treat it as a display name — OpenRouter happens to ship one, so
// OpenAI-compatible clients (Chatbox, Cherry Studio, ...) read `name` and show
// it in their model pickers instead of the model ID. Since our `name` would be
// the *provider* name, that rendered every provider once per model. Provider
// attribution belongs in `meta`, which those clients ignore.
type modelRecord struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	OwnedBy string         `json:"owned_by"`
	Meta    map[string]any `json:"meta,omitempty"`
}

// collectModels builds the deduplicated, ID-sorted set of routable models from
// every enabled downstream's output_model_ids plus all aliases.
func (e *Engine) collectModels() ([]modelEntry, error) {
	downstreams, err := e.store.ListDownstreams()
	if err != nil {
		return nil, err
	}
	// Disabled downstreams behave "as if deleted": hide their models and any
	// alias that routes to them.
	dsName, disabled := downstreamModelIndex(downstreams)

	entries := make([]modelEntry, 0)
	for _, ds := range downstreams {
		if !ds.IsEnabled {
			continue
		}
		for _, m := range ds.OutputModelIDs {
			entries = append(entries, modelEntry{ID: m, Provider: ds.Name, OwnedBy: ds.ID, Source: "downstream"})
		}
	}

	aliases, err := e.store.ListAliases()
	if err != nil {
		return nil, err
	}
	addAlias := func(id, dsID string) modelEntry {
		return modelEntry{ID: id, Provider: dsName[dsID], OwnedBy: dsID, Source: "alias"}
	}
	for _, a := range aliases {
		if _, off := disabled[a.DownstreamID]; off {
			continue
		}
		// Skip regex aliases for input_model_id (they represent patterns, not model IDs)
		if !a.IsRegex {
			entries = append(entries, addAlias(a.InputModelID, a.DownstreamID))
		}
		// Surface announced names from regex groups so clients see routable model IDs.
		// Announced names always win over the group's output_model_id in dedup because
		// they're emitted earlier and the dedup pass keeps the first occurrence.
		for _, n := range a.AnnouncedNames {
			entries = append(entries, addAlias(n, a.DownstreamID))
		}
		entries = append(entries, addAlias(a.OutputModelID, a.DownstreamID))
	}

	// Deduplicate: keep the first occurrence of each model ID
	seen := make(map[string]struct{}, len(entries))
	deduped := make([]modelEntry, 0, len(entries))
	for _, m := range entries {
		if _, ok := seen[m.ID]; !ok {
			seen[m.ID] = struct{}{}
			deduped = append(deduped, m)
		}
	}

	sort.Slice(deduped, func(i, j int) bool { return deduped[i].ID < deduped[j].ID })
	return deduped, nil
}

// handleModels responds to GET /v1/models and GET /models. The same URL is used
// by OpenAI-compatible and Anthropic-compatible clients, so the reply shape is
// chosen from the request: see clientWantsAnthropicListing.
// Proxy auth is validated by HandleProxy before reaching this function.
func (e *Engine) handleModels(r *http.Request, w http.ResponseWriter) {
	entries, err := e.collectModels()
	if err != nil {
		log.Printf("Error listing models: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if clientWantsAnthropicListing(r) {
		writeAnthropicModels(r, w, entries)
		return
	}
	writeOpenAIModels(w, entries)
}

// clientWantsAnthropicListing reports whether the caller speaks the Anthropic
// Messages API.
//
// /v1/models carries no format in its path — OpenAI and Anthropic clients hit
// the identical URL — so the path cannot disambiguate (unlike /v1/messages vs
// /v1/chat/completions). The `anthropic-version` header is the reliable marker:
// it is mandatory for the Anthropic Messages API, so every Anthropic SDK and
// every client configured as "Anthropic compatible" sends it, while
// OpenAI-compatible clients never do.
//
// Responding to Anthropic callers with the OpenAI shape made their model fetch
// fail outright: they read `data[].type == "model"`, which the OpenAI shape
// omits, and discard the whole list.
func clientWantsAnthropicListing(r *http.Request) bool {
	return r.Header.Get("anthropic-version") != ""
}

// writeOpenAIModels renders entries as an OpenAI-style model list.
func writeOpenAIModels(w http.ResponseWriter, entries []modelEntry) {
	created := time.Now().Unix()
	data := make([]modelRecord, 0, len(entries))
	for _, m := range entries {
		data = append(data, modelRecord{
			ID:      m.ID,
			Object:  "model",
			Created: created,
			OwnedBy: m.OwnedBy,
			Meta:    map[string]any{"source": m.Source, "provider": m.Provider},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

// anthropicModelRecord is one entry in the Anthropic Messages API model list.
// Anthropic uses `type` (not `object`) and RFC 3339 `created_at` (not a unix
// `created`), and clients filter on `type == "model"`.
type anthropicModelRecord struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
}

// anthropicDefaultPageSize matches Anthropic's own default page size.
const anthropicDefaultPageSize = 20

// writeAnthropicModels renders entries as an Anthropic Messages API model list.
//
// `display_name` mirrors the model ID rather than the provider name: Anthropic
// clients generally show display_name in their pickers, and repeating the
// provider name once per model is the rendering bug this whole shape exists to
// avoid on the OpenAI side.
//
// `limit` and the `after_id` cursor are honored the way Anthropic documents
// them; `before_id` is ignored because we never paginate backwards.
func writeAnthropicModels(r *http.Request, w http.ResponseWriter, entries []modelEntry) {
	limit := anthropicDefaultPageSize
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}

	start := 0
	if after := r.URL.Query().Get("after_id"); after != "" {
		// Entries are sorted by ID, so the cursor is a binary seek to the first
		// ID strictly greater than it. That resumes right after an existing
		// entry, and — when the provider's model list changed between pages —
		// skips past a cursor whose model has since disappeared instead of
		// replaying page 1 forever.
		start = sort.Search(len(entries), func(i int) bool { return entries[i].ID > after })
	}
	if start > len(entries) {
		start = len(entries)
	}
	page := entries[start:]
	hasMore := len(page) > limit
	if hasMore {
		page = page[:limit]
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	data := make([]anthropicModelRecord, 0, len(page))
	for _, m := range page {
		data = append(data, anthropicModelRecord{
			Type:        "model",
			ID:          m.ID,
			DisplayName: m.ID,
			CreatedAt:   createdAt,
		})
	}

	// Anthropic returns null cursors for an empty page.
	var firstID, lastID any
	if len(data) > 0 {
		firstID = data[0].ID
		lastID = data[len(data)-1].ID
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"data":     data,
		"has_more": hasMore,
		"first_id": firstID,
		"last_id":  lastID,
	})
}

// geminiModelRecord is one entry in the Gemini-format /v1beta/models listing.
// Google's schema is documented at
// https://ai.google.dev/api/models#method:-models.list — we emit the fields
// that Gemini-format clients (e.g. Cherry Studio) actually consume, namely
// `name` (the model identifier, e.g. "models/gemini-2.5-pro") and `displayName`.
type geminiModelRecord struct {
	Name                       string   `json:"name"`
	DisplayName                string   `json:"displayName,omitempty"`
	Description                string   `json:"description,omitempty"`
	Version                    string   `json:"version,omitempty"`
	InputTokenLimit            int      `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           int      `json:"outputTokenLimit,omitempty"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
}

// handleGeminiModels responds to GET /v1beta/models with a Gemini-format list
// of available models. We surface every downstream model regardless of the
// downstream's configured `api_formats`: when a Gemini-format request comes
// in for a downstream that speaks OpenAI, Anthropic, or OpenAI Responses, the
// engine auto-inserts the appropriate Gemini->X transformer (see
// buildPipeline). Hiding those models here would be a lie about what's
// reachable.
//
// Alias inputs (the model name the client uses to talk to the gateway) are
// also surfaced so human-friendly alias names appear in the picker.
//
// Query parameters honored:
//   - pageSize:  cap on returned entries (default 1000, max 1000 to match Google's behavior)
//   - pageToken: opaque cursor returned in the previous response; we don't paginate
//     (all results fit in one page unless the catalog grows huge), so we
//     accept and ignore it but never emit one.
//
// Proxy auth is validated by HandleProxy before reaching this function.
func (e *Engine) handleGeminiModels(r *http.Request, w http.ResponseWriter) {
	const maxPageSize = 1000
	const defaultPageSize = 1000
	pageSize := defaultPageSize
	if ps := r.URL.Query().Get("pageSize"); ps != "" {
		if n, err := strconv.Atoi(ps); err == nil && n > 0 {
			if n > maxPageSize {
				n = maxPageSize
			}
			pageSize = n
		}
	}

	downstreams, err := e.store.ListDownstreams()
	if err != nil {
		log.Printf("Error listing providers for gemini models: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	aliases, err := e.store.ListAliases()
	if err != nil {
		log.Printf("Error listing aliases for gemini models: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Build a downstream-id -> name map so we can attribute models to their
	// upstream in the description field.
	dsName := make(map[string]string, len(downstreams))
	disabled := make(map[string]struct{}, len(downstreams))
	for _, ds := range downstreams {
		dsName[ds.ID] = ds.Name
		if !ds.IsEnabled {
			disabled[ds.ID] = struct{}{}
		}
	}

	geminiMethods := []string{"generateContent", "streamGenerateContent", "countTokens"}
	seen := make(map[string]struct{})
	out := make([]geminiModelRecord, 0)

	// Surface every model that any downstream advertises. Google's convention
	// is for `name` to be prefixed with "models/", so we add the prefix if
	// the downstream's output_model_id doesn't already include it. This
	// matches what Google's own /v1beta/models returns and what Cherry
	// Studio's parser (listModels.ts line 192) handles via
	// `m.name.startsWith('models/') ? m.name.slice(7) : m.name`.
	//
	// We include models from every downstream — not just Gemini-format ones
	// — because the engine can auto-translate Gemini->OpenAI/Anthropic/
	// OpenAI Responses. See the function-level comment for the rationale.
	for _, ds := range downstreams {
		if !ds.IsEnabled {
			continue
		}
		for _, m := range ds.OutputModelIDs {
			name := m
			if !strings.HasPrefix(name, "models/") {
				name = "models/" + name
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, geminiModelRecord{
				Name:                       name,
				DisplayName:                m,
				Description:                "via " + ds.Name,
				SupportedGenerationMethods: geminiMethods,
			})
		}
	}

	// Also surface alias inputs so users see their human-friendly alias
	// names in the model picker rather than only the upstream IDs. We include
	// aliases regardless of the downstream's api_formats for the same reason
	// as above (auto-translation makes any of them reachable).
	for _, a := range aliases {
		if _, off := disabled[a.DownstreamID]; off {
			continue
		}
		if a.IsRegex {
			// Skip the regex pattern itself — it's not a concrete model ID.
			// Announced names (if any) are surfaced below.
		} else {
			ds, err := e.store.GetDownstream(a.DownstreamID)
			if err != nil || ds == nil {
				continue
			}
			name := "models/" + a.InputModelID
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				out = append(out, geminiModelRecord{
					Name:                       name,
					DisplayName:                a.InputModelID,
					Description:                "via " + dsName[ds.ID] + " (alias for " + a.OutputModelID + ")",
					SupportedGenerationMethods: geminiMethods,
				})
			}
		}
		// Surface announced names from regex groups. These are concrete IDs
		// the user wants clients to see in the picker.
		ds, err := e.store.GetDownstream(a.DownstreamID)
		if err != nil || ds == nil {
			continue
		}
		for _, n := range a.AnnouncedNames {
			name := "models/" + n
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, geminiModelRecord{
				Name:                       name,
				DisplayName:                n,
				Description:                "via " + dsName[ds.ID] + " (alias for " + a.OutputModelID + ")",
				SupportedGenerationMethods: geminiMethods,
			})
		}
	}

	// Sort by name for deterministic output.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	// Apply pageSize cap.
	if len(out) > pageSize {
		out = out[:pageSize]
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"models": out,
	})
}
