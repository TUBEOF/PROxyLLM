package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// streamEncoder encodes canonical IR events into the Anthropic Messages SSE
// wire format (docs.anthropic.com/en/api/messages-streaming, accessed
// 2026-09-10): named `event:` lines with one JSON `data:` payload,
// each event terminated by a dispatching blank line. Wire conformance is
// pinned by the golden fixture anthropic/stream-events.sse and enforced via
// round trips through the package's fixture-verified stream decoder.
//
// Mapping (the exact inverse of streamDecoder.mapEvent):
//   - Start → message_start (full message snapshot; stop_reason/stop_sequence
//     emitted as explicit nulls, matching the fixture's wire shape)
//   - Ping → ping
//   - BlockStart → content_block_start (text/thinking with empty-string
//     init content, tool_use with an empty `input` object)
//   - Delta → content_block_delta (text_delta, thinking_delta,
//     signature_delta, input_json_delta)
//   - BlockStop → content_block_stop
//   - MessageDelta → message_delta (stop_reason + stop_sequence:null in
//     .delta, usage at the top level)
//   - Done → message_stop
//   - Error → error (nested {type, message} object)
//   - Comment → a wire comment line (`:…`, kept alive by relay consumers)
//   - unknown event/delta kinds → a wire comment line (never fail the stream
//     over a kind this build does not know)
//
// Each Write flushes when the sink implements http.Flusher, so bytes reach
// the client as they arrive.
//
// The encoder also repairs the two block shapes the reference never
// produces but several upstreams emit:
//   - a TEXT block is announced only once real (non-whitespace) text has
//     arrived for it — a block the upstream never fills is dropped, and a
//     whitespace-only separator between blocks vanishes; leading
//     whitespace-only deltas that real text later follows ride that text's
//     first delta (the reference sends the verbatim text concatenation);
//   - a THINKING block's stop is held, so a thinking block that follows with
//     nothing but such vanished separators in between merges into the SAME
//     block — the reference only produces back-to-back thinking blocks as
//     one trace between tool calls, and a fragmented pair renders as
//     "thought, no output, thought" to the client. Each thinking block
//     carries exactly ONE signature_delta, just before its stop (the
//     reference's order), so a merged pair serves the later chunk's.
//
// All in-between block indexes renumber to stay sequential on the wire.
type streamEncoder struct {
	w io.Writer

	// idxMap maps the incoming event's block index to the wire index. Blocks
	// dropped above never enter the map, so wire indexes stay sequential.
	idxMap   map[int]int
	nextWire int

	// kinds remembers the kind of each tracked IR block: a thinking block's
	// stop is the one a hold defers.
	kinds map[int]string

	// pendingText: a text BlockStart seen with no real text yet. Its wire
	// block is announced lazily and suppressed entirely when the upstream
	// ends it first.
	pendingText bool
	pendingIR   int

	// pendingSpace accumulates the leading whitespace-only deltas of a
	// hidden text block: real text that follows re-plays them as part of its
	// first text delta, a block that ends whitespace-only drops them.
	pendingSpace string

	// heldSig buffers the signature_delta of an open thinking block: the
	// reference sends one signature just before content_block_stop, so the
	// encoder holds it until the stop releases and keeps only the later
	// chunk's when fragments merge.
	heldSig   string
	heldSigOK bool

	// heldStop: a thinking block's stop deferred so an adjacent thinking
	// block can merge into it. wire is the merged block's wire index.
	heldStop bool
	heldWire int
}

// NewStreamEncoder returns the Anthropic Messages SSE stream encoder for w.
func NewStreamEncoder(w io.Writer) translate.StreamEncoder {
	return &streamEncoder{w: w, kinds: map[int]string{}}
}

// announce maps an IR block index to a fresh wire index (one must not exist).
func (e *streamEncoder) announce(irIdx int) int {
	wire := e.nextWire
	e.nextWire++
	if e.idxMap == nil {
		e.idxMap = map[int]int{}
	}
	e.idxMap[irIdx] = wire
	return wire
}

// wireOf returns the wire index for an IR index ("" , false when unmapped —
// a block the encoder suppressed).
func (e *streamEncoder) wireOf(irIdx int) (int, bool) {
	wire, ok := e.idxMap[irIdx]
	return wire, ok
}

// releaseHeldStop emits a held thinking stop — any event that would break
// the adjacent-thinking adjacency needs it gone first. The block's buffered
// signature goes out just before it, the one-sig-before-stop order of the
// reference.
func (e *streamEncoder) releaseHeldStop() ([]wireEvent, error) {
	if !e.heldStop {
		return nil, nil
	}
	e.heldStop = false
	var out []wireEvent
	if e.heldSigOK {
		e.heldSigOK = false
		name, data, err := marshal(wireBlockDeltaEvent{Type: "content_block_delta", Index: e.heldWire,
			Delta: wireStreamDelta{Type: "signature_delta", Signature: e.heldSig}})
		if err != nil {
			return nil, err
		}
		out = append(out, wireEvent{name: name, data: data})
	}
	name, data, err := marshal(wireBlockStopEvent{Type: "content_block_stop", Index: e.heldWire})
	out = append(out, wireEvent{name: name, data: data})
	return out, err
}

// wireEvent is one event queued by encode().
type wireEvent struct {
	name string
	data json.RawMessage
}

// Write encodes one canonical event onto the wire.
func (e *streamEncoder) Write(ctx context.Context, ev ir.StreamEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	events, err := e.encode(ev)
	if err != nil {
		return err
	}
	for _, we := range events {
		if we.name == "" {
			// Comments and unknown kinds relay as wire comment lines.
			if _, err = io.WriteString(e.w, ":\n\n"); err != nil {
				return fmt.Errorf("anthropic: encode stream event %s: %w", ev.Type, err)
			}
			continue
		}
		if _, err = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", we.name, we.data); err != nil {
			return fmt.Errorf("anthropic: encode stream event %s: %w", ev.Type, err)
		}
	}
	if f, ok := e.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// blockEvents returns (events, flushed) with (nil, err) passthroughs.

// encode maps one canonical event onto one or more wire events (a held
// thinking stop releases ahead of the event that ends the adjacency). An
// empty name means "wire comment".
func (e *streamEncoder) encode(ev ir.StreamEvent) ([]wireEvent, error) {
	var out []wireEvent
	push := func(name string, data json.RawMessage) {
		out = append(out, wireEvent{name: name, data: data})
	}
	closeHeld := func() error {
		rels, err := e.releaseHeldStop()
		if err != nil {
			return err
		}
		out = append(out, rels...)
		return nil
	}
	switch ev.Type {
	case ir.Start:
		resp := ir.Response{}
		if ev.Response != nil {
			resp = *ev.Response
		}
		// An upstream that names no message (native Ollama's wire has no id
		// field) still owes the client an addressable one; a set id — an
		// upstream's or the executor's emulated-stream id — is relayed
		// verbatim.
		if resp.ID == "" {
			resp.ID = translate.MintID("msg_")
		}
		name, data, err := marshal(wireStartEvent{Type: "message_start", Message: wireStartMessage{
			ID:      resp.ID,
			Type:    "message",
			Role:    "assistant",
			Model:   resp.Model,
			Content: []wireBlock{},
			Usage:   usageToWire(resp.Usage),
		}})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.Ping:
		name, data, err := marshal(wirePingEvent{Type: "ping"})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.BlockStart:
		// A text block starts hidden: it is announced on its first real text
		// delta or suppressed at its stop.
		if _, isText := ev.Part.(ir.TextPart); isText {
			e.pendingText = true
			e.pendingIR = ev.Index
			return nil, nil
		}
		// A thinking block whose stop is still held is the SAME trace: merge
		// instead of opening a second block.
		if _, isThink := ev.Part.(ir.ThinkingPart); isThink && e.heldStop {
			e.heldStop = false
			if e.idxMap == nil {
				e.idxMap = map[int]int{}
			}
			e.idxMap[ev.Index] = e.heldWire
			return nil, nil
		}
		// Any other block breaks the adjacency: the held stop goes out first,
		// and an empty text block the upstream never filled vanishes.
		if err := closeHeld(); err != nil {
			return nil, err
		}
		e.pendingText = false
		wire := e.announce(ev.Index)
		e.kinds[ev.Index] = blockKind(ev.Part)
		blk, err := encodeContentBlock(ev.Part)
		if err != nil {
			return nil, err
		}
		name, data, err := marshal(wireBlockStartEvent{Type: "content_block_start", Index: wire, ContentBlock: blk})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.Delta:
		irIdx := ev.Index // kinds is keyed by the IR index, before any remap
		d, ok := encodeStreamDelta(ev.Delta)
		if !ok {
			// Unknown delta kinds tolerate like unknown wire types: they
			// relay as wire comments.
			return []wireEvent{{name: ""}}, nil
		}
		// Text on a hidden block opens it — leading whitespace-only deltas
		// ride the first real one; a block that ends whitespace-only drops
		// them as the separator they are.
		if ev.Delta.Kind == ir.DeltaText && e.pendingText && ev.Index == e.pendingIR {
			if strings.TrimSpace(ev.Delta.Text) == "" {
				e.pendingSpace += ev.Delta.Text
				return nil, nil
			}
			if err := closeHeld(); err != nil {
				return nil, err
			}
			wire := e.announce(e.pendingIR)
			e.kinds[e.pendingIR] = "text"
			e.pendingText = false
			name, data, err := marshal(wireBlockStartEvent{Type: "content_block_start", Index: wire,
				ContentBlock: json.RawMessage(`{"type":"text","text":""}`)})
			if err != nil {
				return nil, err
			}
			push(name, data)
			d.Text = e.pendingSpace + d.Text
			e.pendingSpace = ""
			ev.Index = wire
		} else if wire, mapped := e.wireOf(ev.Index); mapped {
			ev.Index = wire
		} else {
			// A delta for a block this encoder never announced (a suppressed
			// empty/whitespace block): drop the fragment.
			return nil, nil
		}
		// A signature for a thinking block is held: the reference sends one
		// signature just before the block's stop, and the hold is the same
		// buffering window that lets fragments merge — the later chunk's
		// signature replaces, so a merged block still carries exactly one.
		if ev.Delta.Kind == ir.DeltaSignature && !e.heldStop && e.kinds[irIdx] == "thinking" {
			e.heldSig, e.heldSigOK = d.Signature, true
			return nil, nil
		}
		name, data, err := marshal(wireBlockDeltaEvent{Type: "content_block_delta", Index: ev.Index, Delta: d})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.BlockStop:
		if e.pendingText && ev.Index == e.pendingIR {
			// The text block never carried text: it vanishes. The thinking
			// adjacency survives — a held stop (if any) waits on.
			e.pendingText = false
			e.pendingSpace = ""
			return nil, nil
		}
		wire, mapped := e.wireOf(ev.Index)
		if !mapped {
			return nil, nil
		}
		// A thinking stop holds so an adjacent thinking block can merge;
		// every other stop goes out as-is.
		if e.kinds[ev.Index] == "thinking" {
			e.heldStop = true
			e.heldWire = wire
			return nil, nil
		}
		name, data, err := marshal(wireBlockStopEvent{Type: "content_block_stop", Index: wire})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.MessageDelta:
		if err := closeHeld(); err != nil {
			return nil, err
		}
		e.pendingText = false
		e.pendingSpace = ""
		md := ev.MessageDelta
		if md == nil {
			return nil, nil
		}
		var seq *string
		if md.StopSequence != "" {
			s := md.StopSequence
			seq = &s
		}
		name, data, err := marshal(wireMessageDeltaEvent{
			Type: "message_delta",
			Delta: wireMessageDeltaDelta{
				StopReason:   stopReasonToWire(md.StopReason),
				StopSequence: seq,
			},
			Usage: usageToWire(md.Usage),
		})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.Done:
		if err := closeHeld(); err != nil {
			return nil, err
		}
		e.pendingText = false
		name, data, err := marshal(wireMessageStopEvent{Type: "message_stop"})
		if err != nil {
			return nil, err
		}
		push(name, data)
	case ir.Error:
		if err := closeHeld(); err != nil {
			return nil, err
		}
		e.pendingText = false
		we := wireStreamError{}
		if ev.Error != nil {
			we = wireStreamError{Type: ev.Error.Type, Message: ev.Error.Message}
		}
		name, data, err := marshal(wireErrorEvent{Type: "error", Error: we})
		if err != nil {
			return nil, err
		}
		push(name, data)
	default:
		// Unknown event kinds relay as wire comments.
		return []wireEvent{{name: ""}}, nil
	}
	return out, nil
}

// blockKind names the part kind a tracked block carries ("" = other).
func blockKind(p ir.Part) string {
	switch p.(type) {
	case ir.TextPart:
		return "text"
	case ir.ThinkingPart:
		return "thinking"
	default:
		return ""
	}
}

// marshal serializes an event payload and pairs it with its wire name.
func marshal(v any) (string, json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", nil, fmt.Errorf("anthropic: marshal stream event: %w", err)
	}
	return wireEventName(v), raw, nil
}

// encodeContentBlock renders the content_block payload for a BlockStart
// event: empty-init blocks per the fixture (text "", thinking "", tool_use
// with `"input":{}`), any other part via the shared block conversion.
func encodeContentBlock(p ir.Part) (json.RawMessage, error) {
	switch pt := p.(type) {
	case ir.TextPart:
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "text", Text: pt.Text})
	case ir.ThinkingPart:
		return json.Marshal(struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
		}{Type: "thinking", Thinking: pt.Thinking})
	case ir.ToolCallPart:
		input := pt.Input
		if len(input) == 0 || string(input) == "null" {
			input = json.RawMessage("{}")
		}
		return json.Marshal(struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}{Type: "tool_use", ID: pt.ID, Name: pt.Name, Input: input})
	case ir.ServerToolUsePart:
		// Same empty-init discipline as tool_use: the wire
		// content_block_start carries "input":{} and the input arrives
		// via input_json_delta, as documented under
		// platform.claude.com/docs/en/build-with-claude/streaming — never
		// omitted, despite the omitempty on the shared wireBlock.
		input := pt.Input
		if len(input) == 0 || string(input) == "null" {
			input = json.RawMessage("{}")
		}
		return json.Marshal(struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}{Type: "server_tool_use", ID: pt.ID, Name: pt.Name, Input: input})
	default:
		raw, err := json.Marshal(blockFromPart(p))
		if err != nil {
			return nil, fmt.Errorf("anthropic: marshal content block: %w", err)
		}
		return raw, nil
	}
}

// encodeStreamDelta maps a delta payload onto its wire delta type.
func encodeStreamDelta(d ir.DeltaPayload) (wireStreamDelta, bool) {
	switch d.Kind {
	case ir.DeltaText:
		return wireStreamDelta{Type: "text_delta", Text: d.Text}, true
	case ir.DeltaThinking:
		return wireStreamDelta{Type: "thinking_delta", Thinking: d.Text}, true
	case ir.DeltaSignature:
		return wireStreamDelta{Type: "signature_delta", Signature: d.Text}, true
	case ir.DeltaToolInput:
		return wireStreamDelta{Type: "input_json_delta", PartialJSON: d.PartialJSON}, true
	default:
		return wireStreamDelta{}, false
	}
}

// wireEventName reports the SSE event name for a payload type.
func wireEventName(v any) string {
	switch v.(type) {
	case wireStartEvent:
		return "message_start"
	case wirePingEvent:
		return "ping"
	case wireBlockStartEvent:
		return "content_block_start"
	case wireBlockDeltaEvent:
		return "content_block_delta"
	case wireBlockStopEvent:
		return "content_block_stop"
	case wireMessageDeltaEvent:
		return "message_delta"
	case wireMessageStopEvent:
		return "message_stop"
	case wireErrorEvent:
		return "error"
	default:
		return ""
	}
}

// ---- encoder wire types ----
//
// Unlike the decoder's wireStreamEvent (a union whose `index` is always
// present), each encoder event gets its own struct so every field the
// fixture shows is emitted — and nothing else (message_stop must not carry
// a stray "index":0).

// wireStartMessage is the message snapshot inside message_start — and the
// non-streaming Message body (the official schema governs both: every
// member is required, and container/stop_details/diagnostics are explicit
// nulls unless the request created a container / the model refused / cache
// diagnostics were requested). Unlike wireResponse it emits
// stop_reason/stop_sequence as explicit nulls, as the fixture's wire shape
// requires.
type wireStartMessage struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []wireBlock      `json:"content"`
	StopReason   *ir.StopReason   `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Container    *json.RawMessage `json:"container"`
	StopDetails  *json.RawMessage `json:"stop_details"`
	Diagnostics  *json.RawMessage `json:"diagnostics"`
	Usage        wireUsage        `json:"usage"`
}

type wireStartEvent struct {
	Type    string           `json:"type"`
	Message wireStartMessage `json:"message"`
}

type wirePingEvent struct {
	Type string `json:"type"`
}

type wireBlockStartEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index"`
	ContentBlock json.RawMessage `json:"content_block"`
}

type wireBlockDeltaEvent struct {
	Type  string          `json:"type"`
	Index int             `json:"index"`
	Delta wireStreamDelta `json:"delta"`
}

type wireBlockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

// wireMessageDeltaDelta is the .delta object of message_delta;
// stop_sequence is always present (null when unused) per the fixture.
type wireMessageDeltaDelta struct {
	StopReason   ir.StopReason `json:"stop_reason"`
	StopSequence *string       `json:"stop_sequence"`
}

type wireMessageDeltaEvent struct {
	Type  string                `json:"type"`
	Delta wireMessageDeltaDelta `json:"delta"`
	Usage wireUsage             `json:"usage"`
}

type wireMessageStopEvent struct {
	Type string `json:"type"`
}

type wireErrorEvent struct {
	Type  string          `json:"type"`
	Error wireStreamError `json:"error"`
}
