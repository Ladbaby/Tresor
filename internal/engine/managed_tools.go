package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tresor/internal/inspect"
	"tresor/internal/integrations"
	"tresor/internal/jsplugins"
	"tresor/internal/store"
)

type managedExecutionLock struct {
	gate  chan struct{}
	users int
}

// executeManagedTools runs managed Chat generations directly against the pinned
// downstream. It never re-enters HandleProxy, retries, or transforms the transcript.
func (e *Engine) executeManagedTools(w *statusCaptureWriter, r *http.Request, result *modelResult, pipeline *Pipeline, owner *ExternalPlugin, decision jsplugins.Decision, codec Codec, entry *RequestLogEntry, start time.Time) bool {
	s := e.requestIntegrationState(r)
	// Display labels let progress frames name the step a service understands
	// ("TresorBotSendMessage") instead of the raw operation name.
	toolLabels := map[string]string{}
	for _, t := range decision.Tools {
		label := t.Label
		if label == "" {
			label = t.Name
		}
		toolLabels[t.Name] = label
	}
	labelFor := func(name string) string {
		if v, ok := toolLabels[name]; ok {
			return v
		}
		return name
	}
	// Derive tool-loop identity from the requested model (the bot alias). No
	// capability token or registration is involved: the alias is both the bot
	// identity and the continuation subject.
	r = withSynthesizedExecution(r, owner.executionService(decision.Service), result.model, result.model)
	ex := executionFromRequest(r)
	trace := entry.integrationCapture
	if trace != nil && ex != nil {
		trace.executionID, trace.inferenceID = ex.ExecutionID, ex.InferenceID
	}
	// Created once the client's stream flag is known; nil before that so early
	// failures keep writing plain JSON errors.
	var streamer *managedStreamer
	fail := func(status int, code string) bool {
		// A committed SSE response cannot carry a JSON error body: emit the
		// documented error frame instead (never a terminal [DONE]).
		if streamer != nil && streamer.isCommitted() {
			streamer.writeError(code)
		} else {
			integrationError(w, status, code)
		}
		entry.Status, entry.Error, entry.Duration = status, code, DurationMs(time.Since(start))
		if entry.Diagnostic != "" {
			log.Printf("managed inference rejected: %s", entry.Diagnostic)
		}
		e.logger.Record(entry)
		return true
	}
	reject := func(stage string, reason managedValidationReason) bool {
		entry.Diagnostic = stage + ":" + string(reason)
		return fail(http.StatusBadGateway, "unsupported_managed_route")
	}
	if ex == nil || s == nil || ex.AliasID == "" || !s.allows(owner, decision.Service, integrations.ExecuteTool) || s.serviceFor(owner, decision.Service) == nil {
		return fail(http.StatusUnauthorized, "execution_unauthorized")
	}
	lockKey := ex.ExecutionID + ":" + strconv.FormatInt(ex.Epoch, 10)
	e.executionMu.Lock()
	if e.managedLocks == nil {
		e.managedLocks = map[string]*managedExecutionLock{}
	}
	lock := e.managedLocks[lockKey]
	if lock == nil {
		lock = &managedExecutionLock{gate: make(chan struct{}, 1)}
		e.managedLocks[lockKey] = lock
	}
	lock.users++
	e.executionMu.Unlock()
	defer func() {
		e.executionMu.Lock()
		defer e.executionMu.Unlock()
		lock.users--
		if lock.users == 0 {
			delete(e.managedLocks, lockKey)
		}
	}()
	select {
	case lock.gate <- struct{}{}:
		defer func() { <-lock.gate }()
	case <-r.Context().Done():
		return fail(409, "operation_uncertain")
	}
	// The announced codec must be the one this route serves, or the client would
	// receive a response in a format it never asked for.
	if r.Method != http.MethodPost || codec == nil || decision.Codec != codec.Name() {
		entry.Diagnostic = "route:unsupported_method_path_or_codec"
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	if result.ds == nil || !containsFormat(result.ds.ApiFormats, "openai") {
		entry.Diagnostic = "route:openai_downstream_required"
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	// Transforms have per-generation lifetimes, separate from the service owner.
	transforms, transformErr := managedTransformPipeline(pipeline, owner)
	if transformErr != nil {
		entry.Diagnostic = "route:incompatible_transform"
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	if len(result.originalBody) == 0 {
		entry.Diagnostic = "request:empty_body"
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	// The stream flag is read from the raw body before the streamer exists, so
	// commit timing and every later validation failure behave exactly as they
	// did before the codec indirection (codecs never decide transport; the
	// chat codec derives the same value from these same bytes).
	clientStreaming := clientWantsStream(result.originalBody, r.URL.Path)
	// A streaming client gets a live response: headers commit before any
	// generation work and the policy only shapes content (heartbeats,
	// intermediate turns). The durable projection stays the replay authority.
	streamer = newManagedStreamer(w, decision, decision.ShowsIntermediate(), codec.Renderer())
	heartbeatStop := make(chan struct{})
	defer close(heartbeatStop)
	if clientStreaming {
		streamer.commit()
		go streamer.heartbeats(heartbeatStop)
	}
	prior, priorErr := e.store.ListManagedExecutionSegments(ex.ExecutionID)
	if priorErr != nil {
		return fail(502, "operation_uncertain")
	}
	// Decode through the route's codec so every format enters the loop as the
	// canonical transcript.
	decoded, err := decodeClientRequest(codec, result.originalBody, r.URL.Path)
	if err != nil {
		entry.Diagnostic = "request_validation:" + string(managedReason(err))
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	request := ChatRequest{Raw: decoded.Raw, Messages: decoded.Messages, Model: decoded.Model}
	clientNames := make([]string, 0)
	var toolDefs []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	_ = json.Unmarshal(request.Raw["tools"], &toolDefs)
	for _, td := range toolDefs {
		clientNames = append(clientNames, td.Function.Name)
	}
	hostNames := make([]string, len(decision.Tools))
	for i, tool := range decision.Tools {
		hostNames[i] = tool.Name
	}
	if err := ValidateToolNames(clientNames, hostNames); err != nil {
		return fail(http.StatusBadRequest, "tool_name_collision")
	}
	canonical, err := canonicalJSON(result.originalBody)
	if err != nil {
		entry.Diagnostic = "request:canonicalization_failed"
		return fail(http.StatusBadRequest, "unsupported_managed_route")
	}
	route, _ := json.Marshal(map[string]any{"downstream": result.ds.ID, "model": result.resolvedModel, "codec": decision.Codec})
	packageID, digest := "", ""
	if identity, ok := owner.runtime.(interface{ SourceIdentity() (string, string) }); ok {
		packageID, digest = identity.SourceIdentity()
	}
	privateConfig, configErr := json.Marshal(owner.stepConfig)
	if configErr != nil {
		return fail(502, "integration_unavailable")
	}
	configIdentity, identityErr := e.store.ConfigurationIdentity(privateConfig)
	if identityErr != nil {
		return fail(502, "integration_unavailable")
	}
	transformSnapshot := []any{}
	for _, step := range transforms.ExternalSteps {
		id, digest := step.PluginName(), ""
		if identity, ok := step.runtime.(interface{ SourceIdentity() (string, string) }); ok {
			id, digest = identity.SourceIdentity()
		}
		config, err := json.Marshal(step.stepConfig)
		if err != nil {
			return fail(502, "integration_unavailable")
		}
		configID, err := e.store.ConfigurationIdentity(config)
		if err != nil {
			return fail(502, "integration_unavailable")
		}
		hooks := []string{}
		for _, hook := range []string{"request", "responseHeaders", "response", "streamStart", "streamEvent", "streamEnd", "finish"} {
			if step.runtime.HasHook(hook) {
				hooks = append(hooks, hook)
			}
		}
		transformSnapshot = append(transformSnapshot, map[string]any{"id": id, "digest": digest, "rule": step.ruleID, "step": step.stepID, "config": configID, "hooks": hooks})
	}
	snapshot, _ := json.Marshal(map[string]any{"plugin": packageID, "digest": digest, "service": owner.executionService(decision.Service), "config": configIdentity, "tools": decision.Tools, "binding": s.serviceFor(owner, decision.Service).BindingIdentity(), "transforms": transformSnapshot, "projection_version": 1})
	managed, created, err := e.store.BeginManagedInference(store.ManagedInference{ExecutionID: ex.ExecutionID, Epoch: ex.Epoch, InferenceID: ex.InferenceID, Status: "running", Codec: decision.Codec, Route: route, Snapshot: snapshot}, canonical)
	if err != nil {
		return fail(http.StatusConflict, "integration_conflict")
	}
	var recovery []ChatMessage
	if !created && managed != nil && managed.Status != "complete" {
		if !semanticEqual(managed.Snapshot, snapshot) || !semanticEqual(managed.Route, route) {
			return fail(409, "continuation_mismatch")
		}
		checkpoints, checkpointErr := e.store.ListManagedSegments(ex.ExecutionID, ex.InferenceID, ex.Epoch)
		if checkpointErr != nil || len(checkpoints) != 1 || json.Unmarshal(checkpoints[0].FullJSON, &recovery) != nil || len(recovery) == 0 {
			return fail(409, "operation_uncertain")
		}
		var role string
		_ = json.Unmarshal(recovery[len(recovery)-1]["role"], &role)
		if role != "assistant" {
			return fail(409, "operation_uncertain")
		}
		calls, parseErr := ParseToolCalls(recovery[len(recovery)-1], hostNames)
		if parseErr != nil || len(calls) == 0 {
			return fail(409, "operation_uncertain")
		}
	}
	if !created && len(recovery) == 0 {
		// Never re-run an uncertain generation or tool effect. Only finalized
		// durable responses are replayable.
		stored := managed
		if stored == nil || stored.Status != "complete" || len(stored.Response) == 0 {
			return fail(http.StatusConflict, "operation_uncertain")
		}
		if trace != nil {
			trace.projection("replay", 0, stored.Response, true)
		}
		if streamer.isCommitted() {
			// Silence heartbeats: the stored wire carries its own terminal
			// marker and is written without the streamer's lock.
			streamer.stop()
		}
		// A committed stream already wrote its opening frame; the replay must
		// not emit a second one.
		if err := writeStoredManagedProjection(w, stored.Response, clientStreaming, codec.Renderer(), streamer.isCommitted()); err != nil {
			entry.Error = "integration_unavailable"
		}
		entry.Status = http.StatusOK
		entry.Duration = DurationMs(time.Since(start))
		e.logger.Record(entry)
		return true
	}
	ctx, ge := e.prepareDownstreamContext(r, result, "openai")
	if ge != nil {
		return fail(ge.status, "integration_unavailable")
	}
	ctx.DownstreamFormat = "openai"
	// Decode speed is measured only for streaming clients (the downstream is
	// then streamed too). Reset per generation below so the window reflects the
	// final visible generation rather than folding in tool-execution time.
	if e.payloadStore != nil && clientStreaming {
		ctx.decode = &decodeMeasurement{format: "openai"}
	}
	defer func() { ctx.decode.finalize(entry) }()
	historySegments := []store.ManagedSegment{}
	for _, seg := range prior {
		if seg.InferenceID != ex.InferenceID {
			historySegments = append(historySegments, seg)
		}
		if seg.Epoch == ex.Epoch && len(seg.PendingClientIDs) > 0 && seg.InferenceID != ex.InferenceID {
			pending, pendingErr := e.store.ManagedSegmentPending(seg)
			if pendingErr != nil {
				return fail(409, "continuation_mismatch")
			}
			if !pending {
				continue
			}
			old, err := e.store.ManagedInferenceSnapshot(ex.ExecutionID, ex.Epoch, seg.InferenceID)
			if err != nil || !compatibleManagedSnapshot(old, snapshot) {
				return fail(409, "continuation_mismatch")
			}
		}
	}
	messages, historyErr := reconstructManaged(request.Messages, historySegments, ex.Epoch)
	if historyErr != nil {
		return fail(409, "continuation_mismatch")
	}
	transcript := []ChatMessage{}
	segment := store.ManagedSegment{ExecutionID: ex.ExecutionID, Epoch: ex.Epoch, InferenceID: ex.InferenceID, Order: 0, FullJSON: json.RawMessage(`[]`), VisibleJSON: json.RawMessage(`null`), Provenance: `{}`}
	saveProjection := func(visible ChatMessage, pending []string, hosts map[string]ChatMessage) error {
		segment.FullJSON, _ = json.Marshal(transcript)
		segment.VisibleJSON, _ = json.Marshal(map[string]any{"managed_visible_version": 1, "message": visible})
		segment.PendingClientIDs = pending
		provenance, _ := json.Marshal(hosts)
		segment.Provenance = string(provenance)
		return e.store.UpdateManagedSegment(segment)
	}
	if created {
		if err := e.store.SaveManagedSegment(segment); err != nil {
			return fail(502, "operation_uncertain")
		}
	}
	// Bind client outcomes so later inferences cannot replace settled results.
	for _, m := range request.Messages {
		var role, id string
		_ = json.Unmarshal(m["role"], &role)
		if role != "tool" {
			continue
		}
		_ = json.Unmarshal(m["tool_call_id"], &id)
		raw, _ := json.Marshal(m)
		if err := e.store.BindManagedClientResult(ex.ExecutionID, ex.Epoch, id, raw); err != nil {
			return fail(409, "continuation_mismatch")
		}
	}
	// Inject host declarations once, preserving every client declaration.
	var allTools []json.RawMessage
	if raw := request.Raw["tools"]; len(raw) > 0 {
		if json.Unmarshal(raw, &allTools) != nil {
			entry.Diagnostic = "request:malformed_tools"
			return fail(400, "unsupported_managed_route")
		}
	}
	for _, tool := range decision.Tools {
		raw, marshalErr := json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": tool.Name, "description": tool.Description, "parameters": tool.Parameters}})
		if marshalErr != nil {
			entry.Diagnostic = "request:host_tool_encoding_failed"
			return fail(400, "unsupported_managed_route")
		}
		allTools = append(allTools, raw)
	}
	request.Raw["tools"], _ = json.Marshal(allTools)
	if decision.Instructions != "" {
		instruction, _ := json.Marshal(decision.Instructions)
		messages = append([]ChatMessage{{"role": json.RawMessage(`"system"`), "content": instruction}}, messages...)
	}
	// Notices are remarks a service wants the model to read as news that arrived
	// since the person's last message (a delegated task's answer, say). They go
	// immediately before the newest user message, on the first generation only:
	// the transcript, the durable segments and every later generation stay
	// untouched, so a tool loop or a replayed request cannot show them twice.
	// Earlier history keeps its exact bytes, which is what lets the downstream
	// prompt cache still match.
	if len(decision.Notices) > 0 {
		messages = insertManagedNotices(messages, decision.Notices)
	}
	// Managed history is durable and intentionally fails closed if prior anchors
	// cannot be reconstructed. The first implementation stores each final turn.
	generation := 0
	transformActive := false
	finishTransforms := func(reason string) error {
		if !transformActive {
			return nil
		}
		transformActive = false
		return transforms.finishAttempt(ctx, reason)
	}
	defer func() { _ = finishTransforms("error") }()
	publishProjection := func(projection []byte, pending []string, hosts map[string]ChatMessage, responseStatus int) bool {
		visible, stored, err := applyManagedProjection(transforms, ctx, r, projection, clientStreaming)
		if err != nil {
			return reject("response_transform", "incompatible_projection")
		}
		if err = saveProjection(visible, pending, hosts); err != nil {
			return fail(502, "operation_uncertain")
		}
		if err = finishTransforms("success"); err != nil {
			return fail(502, "integration_unavailable")
		}
		if err = e.store.FinalizeManagedInference(segment, stored); err != nil {
			return fail(502, "operation_uncertain")
		}
		if trace != nil {
			trace.projection("projection", generation+1, stored, false)
		}
		if streamer.isCommitted() {
			// When the live stream already carried the final turn, only the
			// terminal marker is missing; the stored wire stays the replay
			// authority. When nothing reached the client (hold mode discarded a
			// tool-call turn, or the downstream never streamed), the stored
			// projection carries the response instead of an empty [DONE].
			if streamer.hasLiveOutput() {
				if err = streamer.finishTurn(); err != nil {
					entry.Error = "integration_unavailable"
				}
			} else if _, isChat := codec.Renderer().(chatRenderer); isChat {
				// A Chat client's stored wire is already in its own format;
				// replay it verbatim so the finish reason, usage and any client
				// tool calls reach the stream the streamer already opened.
				streamer.stop()
				if err = writeStoredManagedProjection(w, stored, clientStreaming, codec.Renderer(), streamer.isCommitted()); err != nil {
					entry.Error = "integration_unavailable"
				}
			} else {
				// The stream is already open, so its closing frames and the
				// stored turn must go through the streamer rather than being
				// spliced into the middle of it.
				if err = streamer.publishStored(storedCanonical(stored)); err != nil {
					entry.Error = "integration_unavailable"
				}
			}
		} else if err = writeStoredManagedProjection(w, stored, clientStreaming, codec.Renderer(), streamer.isCommitted()); err != nil {
			entry.Error = "integration_unavailable"
		}
		entry.Status = responseStatus
		entry.Duration = DurationMs(time.Since(start))
		e.logger.Record(entry)
		return true
	}
	if len(recovery) > 0 {
		transcript = append(transcript, recovery[:len(recovery)-1]...)
		messages = append(messages, transcript...)
		for _, m := range transcript {
			var role string
			_ = json.Unmarshal(m["role"], &role)
			if role == "assistant" {
				generation++
			}
		}
	}
	for {
		if r.Context().Err() != nil {
			return fail(http.StatusBadGateway, "operation_uncertain")
		}
		bodyMap := make(map[string]json.RawMessage, len(request.Raw)+2)
		for k, v := range request.Raw {
			bodyMap[k] = append(json.RawMessage(nil), v...)
		}
		mb, _ := json.Marshal(messages)
		bodyMap["messages"] = mb
		bodyMap["model"], _ = json.Marshal(result.resolvedModel)
		// Stream the downstream only when the client itself is streaming, so a
		// real decode measurement is possible. A non-streaming client keeps the
		// buffered path and decode stays unavailable (matching the normal path).
		if clientStreaming {
			bodyMap["stream"] = json.RawMessage("true")
			bodyMap["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		} else {
			bodyMap["stream"] = json.RawMessage("false")
		}
		if streamer != nil {
			if generation == 0 {
				streamer.setActivity("Thinking…")
			} else {
				streamer.setActivity("Thinking about the results…")
			}
		}
		body, _ := json.Marshal(bodyMap)
		// The loop hands the downstream a canonical Chat request, whatever
		// format the client used, so the inner request must carry that route
		// rather than the client's own.
		innerReq := r.Clone(r.Context())
		innerReq.URL.Path = "/v1/chat/completions"
		innerReq.URL.RawQuery = ""
		innerReq.Header = r.Header.Clone()
		innerReq.Header.Del("Authorization")
		innerReq.Header.Del("X-API-Key")
		innerReq.Header.Set("Content-Type", "application/json")
		if err := finishTransforms("success"); err != nil {
			return fail(502, "integration_unavailable")
		}
		transformActive = true
		if err := transforms.beginAttempt(ctx, innerReq, generation); err != nil {
			return fail(502, "integration_unavailable")
		}
		ctx.execution().CurrentFormat = "openai"
		if len(recovery) == 0 {
			transformedReq, transformedBody, err := ExecuteRequestPipeline(innerReq, body, ctx, transforms.RequestSteps)
			if err != nil {
				return reject("request_transform", "execution_failed")
			}
			if err = validateManagedRequestTransform(body, transformedBody, innerReq, transformedReq, ctx); err != nil {
				return reject("request_transform", "semantic_change")
			}
			innerReq, body = transformedReq, transformedBody
		}
		var data []byte
		responseStatus := http.StatusOK
		if len(recovery) > 0 {
			message := recovery[len(recovery)-1]
			data, _ = json.Marshal(map[string]any{"choices": []any{map[string]any{"message": message, "index": 0, "finish_reason": "tool_calls"}}})
			if trace != nil {
				trace.add(inspect.Event{Kind: "recovery", Generation: generation + 1, Replayed: true, ContentType: "application/json", Body: string(data)})
			}
			recovery = nil
		} else {
			if trace != nil {
				trace.add(inspect.Event{Kind: "generation_request", Generation: generation + 1, ContentType: innerReq.Header.Get("Content-Type"), Body: string(body)})
			}
			// Reset the decode window for this generation so only the final
			// visible generation's rate is reported.
			if e.payloadStore != nil && clientStreaming {
				ctx.decode = &decodeMeasurement{format: "openai"}
			}
			resp, cancel, err := e.forwardRequest(innerReq, body, ctx)
			if err != nil {
				cancel()
				// A shaping failure is a local fault; do not report it as an
				// unavailable upstream, which would suggest retrying.
				var shapeErr *shapingError
				if errors.As(err, &shapeErr) {
					return fail(http.StatusInternalServerError, "request_shaping_failed")
				}
				return fail(http.StatusBadGateway, "integration_unavailable")
			}
			var raw *boundedResponseCapture
			if trace != nil {
				raw = &boundedResponseCapture{}
				resp.Body = &captureReadCloser{Reader: io.TeeReader(resp.Body, raw), Closer: resp.Body}
			}
			var readErr error
			if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
				// Relay chunks only to a streaming client; a buffered client
				// must never receive SSE frames even if the downstream
				// misbehaves and streams a non-stream request.
				var forward func(string) error
				if clientStreaming {
					forward = streamer.onData
				}
				data, readErr = collectManagedSSE(resp.Body, func(d []byte) {
					ctx.observeDecodeEvent(SSEChunk{Data: d}, time.Now())
				}, forward)
			} else {
				data, readErr = io.ReadAll(io.LimitReader(resp.Body, externalCollectionLimit+1))
			}
			resp.Body.Close()
			cancel()
			if trace != nil {
				event := inspect.Event{Kind: "generation_response", Generation: generation + 1, Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: string(raw.Bytes()), Truncated: raw.truncated}
				if readErr != nil {
					event.Error = "response_read_failed"
				}
				trace.add(event)
			}
			if readErr != nil || len(data) > externalCollectionLimit {
				return fail(http.StatusBadGateway, "integration_unavailable")
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fail(http.StatusBadGateway, "integration_unavailable")
			}
			if trace != nil {
				if usage, ok := UsageFromResponseBody(data); ok {
					accumulateManagedUsage(entry, usage)
				}
			}
			responseStatus = resp.StatusCode
		}
		if r.Context().Err() != nil {
			return fail(502, "operation_uncertain")
		}
		if _, err := ValidateOneChoiceResponse(data); err != nil {
			return reject("response_validation", managedReason(err))
		}
		var root map[string]json.RawMessage
		_ = json.Unmarshal(data, &root)
		var choices []map[string]json.RawMessage
		_ = json.Unmarshal(root["choices"], &choices)
		var message ChatMessage
		_ = json.Unmarshal(choices[0]["message"], &message)
		calls, err := ParseToolCalls(message, hostNames)
		if err != nil {
			return reject("tool_calls", managedReason(err))
		}
		// The id recorded for a call must be one the client's format can
		// reproduce, otherwise the request that answers the call cannot be
		// matched to it. Gemini names the function instead of echoing an id, so
		// its id is derived from the call itself; every other format keeps the
		// downstream's id.
		occurrences := map[string]int{}
		for i := range calls {
			key := calls[i].Name + "\x00" + string(calls[i].Arguments)
			occurrence := occurrences[key]
			occurrences[key]++
			clientID := codec.ClientCallID(calls[i], occurrence)
			if clientID == calls[i].ID {
				continue
			}
			remapToolCallID(message, calls[i].Name, calls[i].Arguments, calls[i].ID, clientID)
			calls[i].ID = clientID
		}
		if len(calls) > 0 {
			streamer.abortTurn()
		}
		if len(calls) == 0 {
			transcript = append(transcript, message)
			projection, _ := json.Marshal(root)
			return publishProjection(projection, nil, nil, responseStatus)
		}
		for _, call := range calls {
			if r.Context().Err() != nil {
				return fail(502, "operation_uncertain")
			}
			if !call.HostOwned {
				declared := false
				for _, name := range clientNames {
					if name == call.Name {
						declared = true
					}
				}
				if !declared {
					return reject("tool_ownership", "undeclared_tool")
				}
			}
		}
		transcript = append(transcript, message)
		segment.FullJSON, _ = json.Marshal(transcript)
		if err := e.store.UpdateManagedSegment(segment); err != nil {
			return fail(502, "operation_uncertain")
		}
		messages = append(messages, message)
		hostResults := map[string]ChatMessage{}
		var clientCalls []ToolCall
		for _, call := range calls {
			if r.Context().Err() != nil {
				return fail(502, "operation_uncertain")
			}
			if !call.HostOwned {
				clientCalls = append(clientCalls, call)
				continue
			}
			if streamer != nil {
				streamer.setActivity(streamer.toolActivity(call.Name, labelFor(call.Name)))
			}
			if trace != nil {
				trace.add(inspect.Event{Kind: "tool_call", Generation: generation + 1, ToolName: call.Name, CallID: call.ID, ContentType: "application/json", Body: string(call.Arguments)})
			}
			arg, argErr := canonicalJSON([]byte(call.Arguments))
			if argErr != nil {
				return reject("host_arguments", "canonicalization_failed")
			}
			identity, _ := json.Marshal([]any{ex.ExecutionID, ex.Epoch, ex.InferenceID, generation, call.ID, json.RawMessage(arg)})
			sum := sha256.Sum256(identity)
			opID := hex.EncodeToString(sum[:])
			ledger, fresh, err := e.store.BeginManagedToolCall(store.ManagedToolCall{ExecutionID: ex.ExecutionID, Epoch: ex.Epoch, InferenceID: ex.InferenceID, Generation: generation, CallID: call.ID, OperationID: opID, Status: "running"}, arg)
			if err != nil {
				return fail(http.StatusBadGateway, "operation_uncertain")
			}
			if !fresh && ledger.Status == "complete" {
				var cached ChatMessage
				if json.Unmarshal(ledger.Result, &cached) != nil {
					return fail(502, "operation_uncertain")
				}
				if trace != nil {
					trace.add(inspect.Event{Kind: "tool_result", Generation: generation + 1, ToolName: call.Name, CallID: call.ID, Replayed: true, ContentType: "application/json", Body: string(ledger.Result)})
				}
				messages = append(messages, cached)
				hostResults[call.ID] = cached
				continue
			}
			var tool jsplugins.HostTool
			for _, t := range decision.Tools {
				if t.Name == call.Name {
					tool = t
					break
				}
			}
			payload := map[string]any{"execution": ex, "operation_id": opID, "tool": tool.Name, "arguments": json.RawMessage(call.Arguments), "reconcile": !fresh}
			// The conversation the turn belongs to, so a tool can act on that
			// conversation alone. Recomputed per call from the same request; it is
			// one cheap header read and keeps the payload self-describing.
			if conversation := conversationID(r, result.originalBody); conversation != "" {
				payload["conversation_id"] = conversation
			}
			serviceResp, resultBytes, err := s.serviceFor(owner, decision.Service).Do(r.Context(), integrations.ExecuteTool, payload)
			if trace != nil {
				event := inspect.Event{Kind: "tool_result", Generation: generation + 1, ToolName: call.Name, CallID: call.ID, ContentType: "application/json", Body: string(resultBytes)}
				if serviceResp != nil {
					event.Status = serviceResp.StatusCode
				}
				if err != nil {
					event.Error = "service_unavailable"
				}
				trace.add(event)
			}
			// A valid versioned 4xx tool response is a domain outcome, not ambiguous IO.
			if err != nil || serviceResp == nil || serviceResp.StatusCode >= 500 || serviceResp.StatusCode < 200 || serviceResp.StatusCode >= 300 && serviceResp.StatusCode < 400 {
				_ = e.store.CompleteManagedToolCall(ex.ExecutionID, ex.InferenceID, call.ID, ex.Epoch, generation, "uncertain", nil, "service unavailable")
				return fail(http.StatusBadGateway, "operation_uncertain")
			}
			var envelope integrations.Envelope
			if json.Unmarshal(resultBytes, &envelope) != nil || envelope.Version != integrations.EnvelopeVersion || !json.Valid(envelope.Payload) {
				return fail(http.StatusBadGateway, "integration_unavailable")
			}
			toolMsg, _ := json.Marshal(map[string]any{"role": "tool", "tool_call_id": call.ID, "content": toolResultText(envelope.Payload)})
			if err := e.store.CompleteManagedToolCall(ex.ExecutionID, ex.InferenceID, call.ID, ex.Epoch, generation, "complete", toolMsg, ""); err != nil {
				return fail(http.StatusBadGateway, "operation_uncertain")
			}
			var tm ChatMessage
			_ = json.Unmarshal(toolMsg, &tm)
			messages = append(messages, tm)
			hostResults[call.ID] = tm
		}
		if len(clientCalls) > 0 {
			if streamer != nil {
				names := make([]string, 0, len(clientCalls))
				for _, c := range clientCalls {
					names = append(names, labelFor(c.Name))
				}
				streamer.setActivity(streamer.toolActivity(strings.Join(names, ", "), strings.Join(names, ", ")))
			}
			projected, _, projectionErr := ProjectAssistantMessage(message, hostNames)
			if projectionErr != nil {
				return reject("projection", managedReason(projectionErr))
			}
			pending := []string{}
			for _, call := range clientCalls {
				pending = append(pending, call.ID)
			}
			var outChoices []json.RawMessage
			_ = json.Unmarshal(root["choices"], &outChoices)
			choice := map[string]json.RawMessage{}
			_ = json.Unmarshal(outChoices[0], &choice)
			choice["message"], _ = json.Marshal(projected)
			choice["finish_reason"], _ = json.Marshal("tool_calls")
			outChoices[0], _ = json.Marshal(choice)
			root["choices"], _ = json.Marshal(outChoices)
			out, _ := json.Marshal(root)
			return publishProjection(out, pending, hostResults, responseStatus)
		}
		for _, call := range calls {
			transcript = append(transcript, hostResults[call.ID])
		}
		generation++
	}
}

func compatibleManagedSnapshot(a, b []byte) bool {
	var old, current map[string]json.RawMessage
	if json.Unmarshal(a, &old) != nil || json.Unmarshal(b, &current) != nil {
		return false
	}
	for _, key := range []string{"plugin", "digest", "service", "tools", "binding", "config", "transforms", "projection_version"} {
		if len(old[key]) == 0 && len(current[key]) == 0 {
			continue
		}
		if !semanticEqual(old[key], current[key]) {
			return false
		}
	}
	return true
}

func containsFormat(formats []string, value string) bool {
	for _, f := range formats {
		if strings.EqualFold(f, value) {
			return true
		}
	}
	return false
}

// canonicalJSON produces deterministic object-key ordering for durable identity.
func canonicalJSON(raw []byte) ([]byte, error) {
	if !json.Valid(raw) {
		return nil, io.ErrUnexpectedEOF
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// toolResultText renders a tool payload as readable plain text, matching the
// OpenAI Chat Completions tool-result convention pi uses: {role:"tool",
// content:<plain text>, tool_call_id}. A payload with a top-level "text" string
// (e.g. TresorBotSendMessage) is used verbatim; an "error" object renders as a
// short error line; anything else falls back to indented JSON so the model and
// the inspector both see legible output instead of a compact JSON blob with
// escaped newlines.
func toolResultText(payload []byte) string {
	var obj map[string]json.RawMessage
	if json.Unmarshal(payload, &obj) == nil {
		if raw, ok := obj["text"]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil && s != "" {
				return s
			}
		}
		if raw, ok := obj["error"]; ok {
			var e struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &e) == nil && (e.Code != "" || e.Message != "") {
				msg := e.Message
				if msg == "" {
					msg = e.Code
				}
				if e.Code != "" && e.Message != "" && e.Code != e.Message {
					return e.Code + ": " + msg
				}
				return msg
			}
		}
	}
	// Fallback: any other JSON (object, array, or scalar) is indented so the
	// model and inspector see legible output. Non-JSON input is returned as-is.
	var buf bytes.Buffer
	if err := json.Indent(&buf, payload, "", "  "); err != nil {
		return string(payload)
	}
	return buf.String()
}
