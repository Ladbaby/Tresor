package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"sync"
	"time"

	"tresor/internal/jsplugins"
)

// managedHeartbeatInterval is the waiting-comment cadence for streaming
// managed responses. A package variable keeps tests fast.
var managedHeartbeatInterval = 5 * time.Second

// managedHoldCommitChars is how much answer text a turn may buffer before the
// streamer stops treating it as possibly-intermediate planning and streams it
// live. Intermediate turns that go on to call tools are short (observed
// ~160 chars), while real answers run to hundreds; committing after this many
// characters keeps the answer progressive without leaking planning text.
var managedHoldCommitChars = 256

// managedStreamer relays a managed generation to a streaming client as it is
// produced. The client's stream request governs the transport; the policy
// only shapes content (heartbeats, intermediate turns).
type managedStreamer struct {
	w         *statusCaptureWriter
	heartbeat bool
	// live means the policy shows intermediate turns: every chunk is relayed
	// verbatim from the first byte.
	live bool

	mu        sync.Mutex
	committed bool
	finished  bool
	// turnLive commits the current turn to live streaming once its held text
	// proves large enough to be an answer rather than planning.
	turnLive bool
	// output records whether any of the final answer reached the client, so the
	// publish path knows not to re-send the stored wire.
	output bool
	hold   bytes.Buffer
	// reasoning buffers the model's own thinking for the current turn until the
	// turn commits to live streaming. A held turn is published from the stored
	// wire (which already carries reasoning), so the buffer is only flushed once
	// the answer proves final; it stays a buffer until then so a tool-calling
	// intermediate turn can discard its planning text like the held content.
	reasoning bytes.Buffer
	// usage carries the downstream usage block (if any) so a synthesized
	// finish still reports token statistics.
	usage json.RawMessage
	// streamed is closed the first time answer content is written, so the
	// heartbeat goroutine stops signalling "working" once the reply is flowing.
	streamed chan struct{}
	// block records which content block the format currently has open, so a
	// block is opened once and closed exactly when the kind changes or the
	// stream ends.
	block string
	once  sync.Once
	// atLineStart tracks whether the next progress delta begins on a fresh
	// line, so a status never glues itself onto the trailing liveness dots.
	atLineStart bool
	// template renders the progress line, e.g. "Waiting for {label}…".
	template string
	// activity is the current human-readable status shown in progress frames.
	activity string
	// renderer supplies the wire frames for the client's format. It is shared
	// by every frame the streamer writes, so a format's block bookkeeping (for
	// example Anthropic's open/close of typed content blocks) stays consistent.
	renderer StreamRenderer
}

func newManagedStreamer(w *statusCaptureWriter, decision jsplugins.Decision, live bool, renderer StreamRenderer) *managedStreamer {
	if renderer == nil {
		renderer = chatRenderer{}
	}
	return &managedStreamer{
		w:           w,
		heartbeat:   decision.WantsHeartbeat(),
		live:        live,
		streamed:    make(chan struct{}),
		template:    decision.ActivityTemplate(),
		activity:    "Thinking…",
		atLineStart: true,
		renderer:    renderer,
	}
}

// setActivity records what the bot is doing now and wakes the heartbeat
// goroutine so the new status is emitted at once. An empty status is ignored.
func (s *managedStreamer) setActivity(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished || !s.committed || s.activity == text {
		if !s.finished {
			s.activity = text
		}
		return
	}
	s.activity = text
	if !s.heartbeat {
		return
	}
	// Emit at once so the new step is visible without waiting for the next
	// scheduled tick.
	if frame := s.heartbeatFrame(text); frame != nil {
		_, _ = s.w.Write(frame)
		s.w.Flush()
	}
}

// renderActivity fills the progress template with the given tool name/label.
func (s *managedStreamer) renderActivity(tool, label string) string {
	text := s.template
	if label == "" {
		label = tool
	}
	text = strings.ReplaceAll(text, "{label}", label)
	text = strings.ReplaceAll(text, "{tool}", tool)
	return text
}

// toolActivity renders the progress line for a tool step.
func (s *managedStreamer) toolActivity(name, label string) string {
	return s.renderActivity(name, label)
}

// markStreamed signals that answer content is now flowing, which retires the
// heartbeat indicator. Safe to call many times.
func (s *managedStreamer) markStreamed() {
	s.once.Do(func() { close(s.streamed) })
}

// currentActivity returns the status line to show in progress frames.
func (s *managedStreamer) currentActivity() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activity == "" {
		return "Working…"
	}
	return s.activity
}

// heartbeatFrame builds the wire frame emitted while the bot is working. It is
// a real chat.completion.chunk rather than an SSE comment: comments are
// ignored by SSE clients, so a chat client could never surface them. The mark
// travels in reasoning_content so clients render it as a "thinking" indicator
// and it never mixes into the answer text.
func (s *managedStreamer) heartbeatFrame(text string) []byte {
	if text == "" {
		return nil
	}
	// Each status occupies its own line: clients append reasoning deltas to one
	// buffer, so without a trailing break consecutive steps run together and
	// become unreadable. When liveness dots are pending on the current line, a
	// leading break keeps the new status from being glued onto them.
	if !s.atLineStart {
		text = "\n" + text
	}
	s.atLineStart = true
	return s.progressFrame(text + "\n")
}

// progressFrame renders one progress delta in the client's format. Once answer
// content is streaming its block must stay open until the turn ends: closing it
// for a status pulse would emit the answer item's done event early, and the
// reopened item would carry deltas with no matching added event.
func (s *managedStreamer) progressFrame(text string) []byte {
	if s.block == "content" {
		return nil
	}
	return append(s.openBlock("progress"), s.renderer.FrameProgress(text)...)
}

// reasoningFrame renders the model's own chain of thought in the client's
// format, in the same thinking channel a status uses but distinguishable from
// it. It shares the block bookkeeping so a format with typed blocks opens the
// thinking block exactly once.
func (s *managedStreamer) reasoningFrame(text string) []byte {
	if s.block == "content" {
		return nil
	}
	return append(s.openBlock("progress"), s.renderer.FrameReasoning(text)...)
}

// terminates reports whether the renderer writes an explicit closing turn.
func terminates(renderer StreamRenderer) bool {
	t, ok := renderer.(streamTerminator)
	return ok && t.FrameAlwaysTerminates()
}

// closeBlock closes whichever block the format currently has open, if any.
func (s *managedStreamer) closeBlock() error {
	lifecycle, ok := s.renderer.(streamLifecycle)
	if !ok || !lifecycle.FrameBlocks() || s.block == "" {
		return nil
	}
	if _, err := s.w.Write(lifecycle.FrameCloseBlock()); err != nil {
		return err
	}
	s.block = ""
	return nil
}

// openBlock opens the block for the given kind when the format frames its
// content in blocks, closing the previously open block if the kind changed. It
// returns the wire bytes to write ahead of the delta, if any.
func (s *managedStreamer) openBlock(kind string) []byte {
	lifecycle, ok := s.renderer.(streamLifecycle)
	if !ok || !lifecycle.FrameBlocks() || s.block == kind {
		return nil
	}
	var frames []byte
	if s.block != "" {
		frames = append(frames, lifecycle.FrameCloseBlock()...)
	}
	frames = append(frames, lifecycle.FrameOpenBlock(kind)...)
	s.block = kind
	return frames
}

// commit sends the SSE headers before any generation work so the client sees
// progress immediately. When heartbeats are enabled it also emits one
// heartbeat frame right away, so there is an immediate sign of life instead of
// silence until the first interval elapses. Idempotent.
func (s *managedStreamer) commit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.committed || s.finished {
		return
	}
	s.committed = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.WriteHeader(http.StatusOK)
	// Formats with named lifecycle events need their opening frame before any
	// delta, otherwise the client rejects the deltas that follow.
	if frame := s.renderer.FrameStart(); len(frame) > 0 {
		_, _ = s.w.Write(frame)
	}
	if s.heartbeat {
		if frame := s.heartbeatFrame(s.activity); frame != nil {
			_, _ = s.w.Write(frame)
		}
	}
	s.w.Flush()
}

// heartbeats emits a visible progress frame while the bot works. It stops as
// soon as the response finishes so no frame trails the terminal marker.
func (s *managedStreamer) heartbeats(stop <-chan struct{}) {
	if !s.heartbeat {
		return
	}
	ticker := time.NewTicker(managedHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-s.streamed:
			// The answer is flowing; a "working" indicator would now be noise.
			return
		case <-ticker.C:
			if !s.writePulse() {
				return
			}
		}
	}
}

// onData receives every upstream data payload of one generation. With the
// show-intermediate policy every chunk is relayed verbatim. Otherwise a turn
// is held until either it proves large enough to be the final answer (then the
// hold is flushed and the rest streams live) or it calls tools (then the hold
// is discarded as planning text).
func (s *managedStreamer) onData(data string) error {
	if data == "[DONE]" {
		// The streamer owns the terminal marker; finishTurn writes it once the
		// final turn is published. Forwarding [DONE] here would duplicate it.
		return nil
	}
	if s.live {
		s.relay(data)
		return nil
	}
	var chunk struct {
		Choices []struct {
			Delta map[string]json.RawMessage `json:"delta"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal([]byte(data), &chunk) != nil {
		return ErrManagedChat
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		s.mu.Lock()
		s.usage = chunk.Usage
		s.mu.Unlock()
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	delta := chunk.Choices[0].Delta
	if raw, ok := delta["tool_calls"]; ok && string(raw) != "null" {
		// The turn calls tools, so it is not the final answer: drop any held
		// planning text and stop treating the rest of the turn as an answer.
		s.mu.Lock()
		s.hold.Reset()
		s.reasoning.Reset()
		s.turnLive = false
		s.mu.Unlock()
		return nil
	}
	// The model's own reasoning belongs in the client's thinking block. It is
	// buffered with the held answer so a planning turn that calls tools
	// discards it too, and flushed ahead of the answer once the turn proves to
	// be the final reply. Without this the client only ever saw the heartbeat
	// status text, never the real chain of thought.
	if piece := reasoningDelta(delta); piece != "" {
		s.mu.Lock()
		if s.finished {
			s.mu.Unlock()
			return nil
		}
		if s.turnLive {
			if err := s.writeProgressLocked(piece); err != nil {
				s.mu.Unlock()
				return err
			}
			s.mu.Unlock()
		} else {
			if s.reasoning.Len()+len(piece) > externalCollectionLimit {
				s.mu.Unlock()
				return ErrManagedChat
			}
			s.reasoning.WriteString(piece)
			s.mu.Unlock()
		}
	}
	// Only visible answer text counts toward the answer. The model's reasoning
	// is internal: it must never be re-emitted as answer content, because the
	// client would render planning text as part of the reply.
	var text strings.Builder
	if raw, ok := delta["content"]; ok && string(raw) != "null" {
		var piece string
		if json.Unmarshal(raw, &piece) == nil {
			text.WriteString(piece)
		}
	}
	if text.Len() == 0 {
		return nil
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return nil
	}
	if s.turnLive {
		s.mu.Unlock()
		return s.writeContent([]byte(text.String()))
	}
	if s.hold.Len()+text.Len() > externalCollectionLimit {
		s.mu.Unlock()
		return ErrManagedChat
	}
	s.hold.WriteString(text.String())
	if s.hold.Len() < managedHoldCommitChars {
		s.mu.Unlock()
		return nil
	}
	// The turn has produced enough answer text to be the final reply, not short
	// planning: flush what we held as the first progressive chunk, then keep
	// streaming the remaining content deltas.
	pending := append([]byte(nil), s.hold.Bytes()...)
	pendingReasoning := append([]byte(nil), s.reasoning.Bytes()...)
	s.hold.Reset()
	s.reasoning.Reset()
	s.turnLive = true
	s.output = true
	s.mu.Unlock()
	if err := s.writeProgress(pendingReasoning); err != nil {
		return err
	}
	return s.writeContent(pending)
}

// writeProgressLocked emits the model's own reasoning as a thinking frame while
// the caller already holds s.mu. Unlike a heartbeat status it carries no
// trailing line break: these are the model's words, not a progress line.
func (s *managedStreamer) writeProgressLocked(text string) error {
	if text == "" || s.finished {
		return nil
	}
	frame := s.reasoningFrame(text)
	if frame == nil {
		return nil
	}
	if _, err := s.w.Write(frame); err != nil {
		return err
	}
	s.w.Flush()
	return nil
}

// writeProgress emits model reasoning with the lock held by the helper.
func (s *managedStreamer) writeProgress(text []byte) error {
	if len(text) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeProgressLocked(string(text))
}

// reasoningDelta reads one chunk's reasoning text, accepting the two spellings
// providers use. Empty when the chunk carried none.
func reasoningDelta(delta map[string]json.RawMessage) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		raw, ok := delta[key]
		if !ok || string(raw) == "null" {
			continue
		}
		var piece string
		if json.Unmarshal(raw, &piece) == nil && piece != "" {
			return piece
		}
	}
	return ""
}

// messageReasoning reads the reasoning a stored assistant message carries, in
// the same two spellings a stream uses. Empty when it has none.
func messageReasoning(message ChatMessage) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		raw, ok := message[key]
		if !ok || string(raw) == "null" {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) == nil && text != "" {
			return text
		}
	}
	return ""
}

// relay forwards one upstream chunk, recording that the client saw answer
// content. Chat clients receive the chunk verbatim, which is the historical
// wire. Any other format must not see OpenAI Chat bytes, so the chunk is parsed
// and re-rendered through that format's frames.
func (s *managedStreamer) relay(data string) {
	if _, isChat := s.renderer.(chatRenderer); !isChat && s.renderer != nil {
		s.relayRendered(data)
		return
	}
	s.mu.Lock()
	if s.finished || !s.committed {
		s.mu.Unlock()
		return
	}
	s.output = true
	s.markStreamed()
	_, err := s.w.Write([]byte("data: " + data + "\n\n"))
	if err == nil {
		s.w.Flush()
	}
	s.mu.Unlock()
}

// relayRendered translates one upstream Chat chunk into the client's format.
// Status text keeps travelling as progress so clients still see the bot
// working, and answer text as content.
func (s *managedStreamer) relayRendered(data string) {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal([]byte(data), &chunk) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished || !s.committed {
		return
	}
	if len(chunk.Usage) > 0 {
		s.usage = chunk.Usage
	}
	for _, choice := range chunk.Choices {
		if choice.Delta.ReasoningContent != "" {
			if _, err := s.w.Write(s.reasoningFrame(choice.Delta.ReasoningContent)); err != nil {
				return
			}
		}
		if choice.Delta.Content != "" {
			if _, err := s.w.Write(s.openBlock("content")); err != nil {
				return
			}
			if _, err := s.w.Write(s.renderer.FrameContent(choice.Delta.Content)); err != nil {
				return
			}
			s.output = true
			s.markStreamed()
		}
	}
	s.w.Flush()
}

// writeContent emits a synthesized content chunk and flushes it.
func (s *managedStreamer) writeContent(text []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	if _, err := s.w.Write(s.openBlock("content")); err != nil {
		return err
	}
	if _, err := s.w.Write(s.renderer.FrameContent(string(text))); err != nil {
		return err
	}
	s.w.Flush()
	s.markStreamed()
	return nil
}

// publishStored answers a client whose stream is already open but which saw no
// live answer: the stored turn is rendered through the same block lifecycle the
// live path uses, so the client receives well-formed frames rather than a
// response spliced into an open stream.
func (s *managedStreamer) publishStored(canonical []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	s.finished = true
	root, err := ValidateOneChoiceResponse(canonical)
	if err != nil {
		return err
	}
	message, err := managedResponseMessage(root)
	if err != nil {
		return err
	}
	var text string
	if raw, ok := message["content"]; ok {
		_ = json.Unmarshal(raw, &text)
	}
	usage := root["usage"]
	if reasoning := messageReasoning(message); reasoning != "" {
		if _, err := s.w.Write(s.reasoningFrame(reasoning)); err != nil {
			return err
		}
	}
	if text != "" {
		if _, err := s.w.Write(s.openBlock("content")); err != nil {
			return err
		}
		if _, err := s.w.Write(s.renderer.FrameContent(text)); err != nil {
			return err
		}
		s.output = true
	}
	if caller, ok := s.renderer.(streamToolCaller); ok {
		if calls, err := storedToolCalls(message); err == nil && len(calls) > 0 {
			if _, err := s.w.Write(caller.FrameToolCalls(calls)); err != nil {
				return err
			}
			s.output = true
		}
	}
	if terminates(s.renderer) {
		if err := s.closeBlock(); err != nil {
			return err
		}
		if _, err := s.w.Write(s.renderer.FrameFinish(usage)); err != nil {
			return err
		}
	}
	if _, err := s.w.Write(s.renderer.FrameEnd()); err != nil {
		return err
	}
	s.w.Flush()
	return nil
}

// abortTurn discards a held intermediate turn.
func (s *managedStreamer) abortTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold.Reset()
	s.turnLive = false
}

// finishTurn flushes any short final answer that never crossed the commit
// threshold, then terminates the stream with the single [DONE] marker. Longer
// answers already streamed live, so only the terminal marker is missing.
func (s *managedStreamer) finishTurn() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	s.finished = true
	// A held turn that never proved large enough is published here.
	held := !s.live && !s.turnLive && s.hold.Len() > 0
	if held {
		if s.reasoning.Len() > 0 {
			if _, err := s.w.Write(s.reasoningFrame(s.reasoning.String())); err != nil {
				return err
			}
		}
		if _, err := s.w.Write(s.openBlock("content")); err != nil {
			return err
		}
		if _, err := s.w.Write(s.renderer.FrameContent(s.hold.String())); err != nil {
			return err
		}
		s.output = true
	}
	s.hold.Reset()
	s.reasoning.Reset()
	// A format with an explicit turn end needs its closing frames whether the
	// answer streamed live or was just flushed above; omitting them leaves the
	// client without a stop reason.
	if terminates(s.renderer) && (held || s.live || s.turnLive) {
		if err := s.closeBlock(); err != nil {
			return err
		}
		if _, err := s.w.Write(s.renderer.FrameFinish(s.usage)); err != nil {
			return err
		}
	} else if held {
		if _, err := s.w.Write(s.renderer.FrameFinish(s.usage)); err != nil {
			return err
		}
	}
	if _, err := s.w.Write(s.renderer.FrameEnd()); err != nil {
		return err
	}
	s.w.Flush()
	return nil
}

// writeError reports a post-commit failure as a documented error object and
// terminates without a normal successful finish. Idempotent: only the first
// terminal write wins, so a later finish or repeated error is suppressed.
func (s *managedStreamer) writeError(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return
	}
	s.finished = true
	_, _ = s.w.Write(s.renderer.FrameError(code))
	s.w.Flush()
}

// stop silences the streamer without writing: heartbeats cease and any later
// terminal write is suppressed. Used before writing a stored wire directly so
// no comment can trail its terminal marker and no heartbeat races the write.
func (s *managedStreamer) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
}

// hasLiveOutput reports whether the final answer already reached the client.
// When it did not (hold mode discarded a tool-call turn, or the downstream
// never streamed), the stored projection must carry the response.
func (s *managedStreamer) hasLiveOutput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.output
}

// committed reports whether response headers were already sent.
func (s *managedStreamer) isCommitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}

// writePulse emits the periodic liveness dot and records that the line is no
// longer empty.
func (s *managedStreamer) writePulse() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return false
	}
	if _, err := s.w.Write(s.progressFrame(".")); err != nil {
		return false
	}
	s.atLineStart = false
	s.w.Flush()
	return true
}

// writeFrame emits one wire frame and flushes it. Reports false once the
// response has finished, so heartbeats stop before the terminal marker.
func (s *managedStreamer) writeFrame(frame []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return false
	}
	if _, err := s.w.Write(frame); err != nil {
		return false
	}
	s.w.Flush()
	return true
}
