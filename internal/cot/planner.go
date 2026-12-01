package cot

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"codex-feishu/internal/feishu"
)

const (
	SegmentSoftLimit = 900
	SegmentHardLimit = 1000
	segmentBoundary  = SegmentSoftLimit - feishu.MaxCOTEvents
)

// State describes only confirmed event effects. Callers freeze Batch.Events and
// Batch.State together before dispatch, and install State only on confirmation.
type State struct {
	ThreadID        string               `json:"thread_id,omitempty"`
	TurnID          string               `json:"turn_id,omitempty"`
	Started         bool                 `json:"started"`
	DocumentVersion int                  `json:"document_version,omitempty"`
	Finished        bool                 `json:"finished"`
	LastTimestampMS int64                `json:"last_timestamp_ms,omitempty"`
	Items           map[string]ItemState `json:"items,omitempty"`
	Segment         int                  `json:"segment,omitempty"`
	EventCount      int                  `json:"event_count,omitempty"`
	ClosingSegment  bool                 `json:"closing_segment,omitempty"`
	SegmentFinished bool                 `json:"segment_finished,omitempty"`
	LegacyRecovery  bool                 `json:"legacy_recovery,omitempty"`
	SegmentNotice   *MessageState        `json:"segment_notice,omitempty"`
}

type ItemState struct {
	Kind    string       `json:"kind"`
	Message MessageState `json:"message,omitempty"`
	Note    MessageState `json:"note,omitempty"`
	Tool    ToolState    `json:"tool,omitempty"`
}

// Text is the confirmed public prefix for this generation. Generations make
// non-prefix corrections explicit; native reasoning events cannot replace text.
type MessageState struct {
	ReasoningStarted bool   `json:"reasoning_started"`
	ReasoningEnded   bool   `json:"reasoning_ended"`
	Generation       int    `json:"generation,omitempty"`
	Started          bool   `json:"started"`
	Ended            bool   `json:"ended"`
	Text             string `json:"text,omitempty"`
	Segment          int    `json:"segment,omitempty"`
}

type ToolState struct {
	Started bool   `json:"started"`
	Args    bool   `json:"args"`
	Ended   bool   `json:"ended"`
	Title   string `json:"title,omitempty"`
	Result  string `json:"result,omitempty"`
	Segment int    `json:"segment,omitempty"`
}

type Batch struct {
	Events   []feishu.COTEvent `json:"events"`
	State    State             `json:"state"`
	CaughtUp bool              `json:"caught_up"`
	Rollover bool              `json:"-"`
}

type planner struct {
	doc        Document
	now        int64
	eventLimit int
	Batch
}

// Plan converts a complete safe snapshot to at most 50 ordered events. It is
// pure: the supplied confirmed state is never mutated. Timestamps are local
// observation/order metadata, not inferred native tool execution times.
func Plan(doc Document, confirmed State, nowMS int64) (Batch, error) {
	if err := validateDocument(doc); err != nil {
		return Batch{}, err
	}
	if nowMS <= 0 || confirmed.LastTimestampMS < 0 || confirmed.LastTimestampMS == math.MaxInt64 ||
		(confirmed.ThreadID != "" && confirmed.ThreadID != doc.ThreadID) ||
		(confirmed.TurnID != "" && confirmed.TurnID != doc.TurnID) ||
		(confirmed.Started && (confirmed.ThreadID == "" || confirmed.TurnID == "")) ||
		(confirmed.Finished && !confirmed.Started) {
		return Batch{}, errors.New("invalid confirmed COT state")
	}
	if confirmed.Started {
		version := confirmed.DocumentVersion
		if version == 0 {
			version = LegacyVersion // Pre-versioning ACKs keep their original rendering.
		}
		if version != doc.Version {
			return Batch{}, errors.New("COT presentation version changed after confirmation")
		}
	}
	if confirmed.EventCount < 0 || confirmed.EventCount > SegmentHardLimit || confirmed.Segment < 0 || confirmed.ClosingSegment || confirmed.SegmentFinished {
		return Batch{}, errors.New("invalid active COT segment")
	}
	p := planner{doc: doc, now: nowMS, eventLimit: SegmentSoftLimit, Batch: Batch{State: confirmed}}
	p.State.ThreadID, p.State.TurnID = doc.ThreadID, doc.TurnID
	if doc.Version == Version {
		p.State.DocumentVersion = Version
	}
	p.State.Items = make(map[string]ItemState, len(confirmed.Items))
	for id, value := range confirmed.Items {
		p.State.Items[id] = value
	}
	// A completed platform lifecycle is never reopened by a corrected history
	// scan. Final answer corrections continue through the normal reply channel.
	if p.State.Finished {
		p.CaughtUp = true
		return p.Batch, nil
	}
	if !p.State.Started {
		ts := nowMS
		if len(doc.Items) > 0 {
			ts = doc.Items[0].TimestampMS
		}
		if !p.emit("RUN_STARTED", p.runContent(""), ts) {
			return Batch{}, errors.New("cannot encode COT run start")
		}
		p.State.Started = true
	}
	terminal := doc.Status != "inProgress"
	seen := make(map[string]bool, len(doc.Items))
	for index, item := range doc.Items {
		seen[item.ID] = true
		state := p.State.Items[item.ID]
		if state.Kind != "" && state.Kind != item.Kind {
			return Batch{}, errors.New("COT item changed kind")
		}
		open := (state.Message.Segment == p.State.Segment && state.Message.ReasoningStarted && !state.Message.ReasoningEnded) ||
			(state.Note.Segment == p.State.Segment && state.Note.ReasoningStarted && !state.Note.ReasoningEnded) ||
			(state.Tool.Segment == p.State.Segment && state.Tool.Started && !state.Tool.Ended)
		firstEvent, eventCount, timestamp := len(p.Events), p.State.EventCount, p.State.LastTimestampMS
		state.Kind = item.Kind
		complete := false
		if item.Kind == "message" {
			complete = p.message(item.ID, item.Text, item.TimestampMS, terminal || index < len(doc.Items)-1, &state.Message)
		} else {
			complete = p.tool(item, terminal, &state)
		}
		if !complete && !open && p.State.EventCount >= SegmentSoftLimit {
			// Keep a newly started item together when the segment is full.
			// An already streaming item can resume from its confirmed prefix.
			p.Events = p.Events[:firstEvent]
			p.State.EventCount, p.State.LastTimestampMS = eventCount, timestamp
			p.Rollover = true
			return p.Batch, nil
		}
		p.State.Items[item.ID] = state
		if !complete {
			if len(p.Events) == 0 {
				if p.State.EventCount >= SegmentSoftLimit {
					p.Rollover = true
					return p.Batch, nil
				}
				return Batch{}, errors.New("cannot encode COT item event")
			}
			return p.Batch, nil
		}
	}
	if terminal {
		p.eventLimit = SegmentHardLimit - 1
		// Legacy phase-less messages may disappear from process history when
		// selected as the final reply. Close any already-visible open entities;
		// an absent tool is never invented as successful during this closure.
		if !p.closeAbsent(seen) && p.State.EventCount < p.eventLimit {
			return p.Batch, nil
		}
		p.eventLimit = SegmentHardLimit
		event, content := "RUN_FINISHED", p.runContent("done")
		if doc.Status == "interrupted" {
			content = p.runContent("interrupted")
		} else if doc.Status == "failed" {
			event, content = "RUN_ERROR", map[string]any{"message": "本轮执行失败，请在 Codex App 查看详情。", "code": "NATIVE_TURN_FAILED"}
		}
		if !p.emit(event, content, nowMS) {
			return p.Batch, nil
		}
		p.State.Finished = true
	}
	p.CaughtUp = true
	return p.Batch, nil
}

func (p *planner) runContent(status string) map[string]any {
	threadScope := p.doc
	threadScope.TurnID = ""
	c := map[string]any{"threadId": StableID(threadScope, "thread", "", 0), "runId": p.segmentID("run", "", 0)}
	if status != "" {
		c["status"] = status
	}
	return c
}

func (p *planner) closeAbsent(seen map[string]bool) bool {
	var ids []string
	for id := range p.State.Items {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		state := p.State.Items[id]
		if state.Note.ReasoningStarted && !state.Note.ReasoningEnded {
			complete := p.closeMessage("tool-note:"+id, p.now, &state.Note)
			p.State.Items[id] = state
			if !complete {
				return false
			}
		}
		if state.Kind == "message" && state.Message.ReasoningStarted && !state.Message.ReasoningEnded {
			complete := p.closeMessage(id, p.now, &state.Message)
			p.State.Items[id] = state
			if !complete {
				return false
			}
		} else if state.Kind == "tool" && state.Tool.Started && state.Tool.Result == "" {
			item := Item{ID: id, Kind: "tool", Title: state.Tool.Title, Status: "unknown", TimestampMS: p.now}
			complete := p.tool(item, true, &state)
			p.State.Items[id] = state
			if !complete {
				return false
			}
		}
		p.State.Items[id] = state
	}
	return true
}

func (p *planner) segmentID(kind, item string, generation int) string {
	doc := p.doc
	if p.State.Segment > 0 {
		kind = fmt.Sprintf("%s:%d", kind, p.State.Segment)
	}
	return StableID(doc, kind, item, generation)
}

func (p *planner) emit(kind string, content map[string]any, observedMS int64) bool {
	if len(p.Events) >= feishu.MaxCOTEvents || p.State.EventCount >= p.eventLimit || p.State.LastTimestampMS == math.MaxInt64 {
		return false
	}
	ts := max(observedMS, p.State.LastTimestampMS+1)
	encoded, err := json.Marshal(content)
	if err != nil {
		return false
	}
	e := feishu.COTEvent{EventType: kind, Content: string(encoded), Timestamp: ts}
	wire, err := json.Marshal(e)
	if err != nil || len(wire) > feishu.MaxCOTEventBytes {
		return false
	}
	p.Events = append(p.Events, e)
	p.State.LastTimestampMS = ts
	p.State.EventCount++
	return true
}

func (p *planner) message(itemID, text string, ts int64, final bool, state *MessageState) bool {
	if state.Generation < 0 || !utf8.ValidString(state.Text) || state.Ended && !state.Started {
		return false
	}
	target := messageTarget(text, state.Generation)
	if state.Segment != p.State.Segment {
		if target == state.Text {
			return true
		}
		previous := *state
		*state = MessageState{Generation: previous.Generation, Segment: p.State.Segment, Text: previous.Text}
		if !strings.HasPrefix(target, previous.Text) {
			state.Generation++
			state.Text = ""
			target = messageTarget(text, state.Generation)
		}
	}
	if state.Started && (!strings.HasPrefix(target, state.Text) || state.Ended && target != state.Text) {
		if !p.closeMessage(itemID, ts, state) {
			return false
		}
		*state = MessageState{Generation: state.Generation + 1, Segment: p.State.Segment}
		target = messageTarget(text, state.Generation)
	}
	id := p.segmentID("message", itemID, state.Generation)
	if !state.ReasoningStarted {
		if !p.emit("REASONING_START", map[string]any{"messageId": id}, ts) {
			return false
		}
		state.ReasoningStarted = true
	}
	if !state.Started {
		if !p.emit("REASONING_MESSAGE_START", map[string]any{"messageId": id, "role": "reasoning"}, ts) {
			return false
		}
		state.Started = true
	}
	for len(state.Text) < len(target) {
		rest := target[len(state.Text):]
		chunk := p.textChunk("REASONING_MESSAGE_CONTENT", "messageId", id, "delta", rest, ts)
		if chunk == "" {
			return false
		}
		state.Text += chunk
	}
	if final || state.Ended {
		return p.closeMessage(itemID, ts, state)
	}
	return true
}

func (p *planner) closeMessage(itemID string, ts int64, state *MessageState) bool {
	if state.Segment != p.State.Segment {
		return true
	}
	id := p.segmentID("message", itemID, state.Generation)
	if state.Started && !state.Ended {
		if !p.emit("REASONING_MESSAGE_END", map[string]any{"messageId": id}, ts) {
			return false
		}
		state.Ended = true
	}
	if state.ReasoningStarted && !state.ReasoningEnded {
		if !p.emit("REASONING_END", map[string]any{"messageId": id}, ts) {
			return false
		}
		state.ReasoningEnded = true
	}
	return true
}

func messageTarget(text string, generation int) string {
	if generation > 0 {
		return "公开进度已更正：\n" + text
	}
	return text
}

// textChunk budgets the actual doubly encoded wire event, including JSON HTML
// escaping and UTF-8. Only the accepted prefix is recorded in confirmed state.
func (p *planner) textChunk(kind, idField, id, textField, text string, ts int64) string {
	if len(p.Events) >= feishu.MaxCOTEvents || p.State.EventCount >= p.eventLimit {
		return ""
	}
	runes := []rune(text)
	lo, hi := 0, min(len(runes), feishu.MaxCOTEventBytes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		content, _ := json.Marshal(map[string]any{idField: id, textField: string(runes[:mid])})
		event, _ := json.Marshal(feishu.COTEvent{EventType: kind, Content: string(content), Timestamp: max(ts, p.State.LastTimestampMS+1)})
		if len(event) <= feishu.MaxCOTEventBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 {
		return ""
	}
	chunk := string(runes[:lo])
	if !p.emit(kind, map[string]any{idField: id, textField: chunk}, ts) {
		return ""
	}
	return chunk
}

func (p *planner) tool(item Item, terminal bool, state *ItemState) bool {
	status := item.Status
	if terminal && status == "inProgress" || state.Tool.Result != "" && status == "inProgress" {
		status = "unknown"
	}
	// An unavailable or declined item is not evidence that an invocation began.
	// Keep it visible as a public note without inflating native tool-call counts.
	if !state.Tool.Started && (status == "unknown" || status == "declined") {
		note := toolResult(item.Title, status)
		if p.doc.Version == Version {
			note = item.Title
			if status == "declined" {
				note += " · 已拒绝"
			}
		}
		return p.message("tool-note:"+item.ID, note, item.TimestampMS, true, &state.Note)
	}
	const summaryPrefix = "工具动作摘要更新："
	// Note.Text is the acknowledged public summary, including any correction
	// generation prefix. Keep reconciling it when the title returns to the
	// original TOOL_CALL_START title; that immutable label is not the latest note.
	// A later generation also retains earlier note history when a batch ends
	// before any correction text is acknowledged. Reconcile that empty note too.
	hasSummary := state.Note.Generation > 0 || strings.HasPrefix(strings.TrimPrefix(state.Note.Text, messageTarget("", 1)), summaryPrefix)
	syncSummary := status == "inProgress" && (hasSummary || state.Tool.Started && state.Tool.Title != item.Title)
	if state.Note.ReasoningStarted && !state.Note.ReasoningEnded && !syncSummary {
		if !p.closeMessage("tool-note:"+item.ID, item.TimestampMS, &state.Note) {
			return false
		}
	}
	title := state.Tool.Title
	if title == "" {
		title = item.Title
	}
	var content map[string]any
	var result string
	if status != "inProgress" {
		result = toolResult(item.Title, status)
		content = map[string]any{"role": "tool", "content": result}
		if p.doc.Version == Version {
			content = p.detailedToolResult(item, status, title)
			// Keep logical result comparison stable across physical messages.
			encoded, _ := json.Marshal(content)
			result = string(encoded)
		}
	}
	newSegment := state.Tool.Started && state.Tool.Segment != p.State.Segment
	if newSegment {
		if status == "inProgress" {
			if syncSummary {
				return p.message("tool-note:"+item.ID, summaryPrefix+item.Title, item.TimestampMS, true, &state.Note)
			}
			return true
		}
		if state.Tool.Result == result {
			return true
		}
	}
	id := p.segmentID("tool", item.ID, 0)
	if !state.Tool.Started || newSegment {
		icon := item.Icon
		if icon == "" {
			icon = "default"
		}
		wireTitle := title
		if p.doc.Version == LegacyVersion && status == "failed" {
			wireTitle += " · 执行失败"
		}
		name := wireTitle
		if p.doc.Version == Version {
			name = item.ToolName
			if name == "" {
				name = "tool"
			}
		}
		if !p.emit("TOOL_CALL_START", map[string]any{"toolCallId": id, "toolCallName": name, "title": wireTitle, "icon": icon}, item.TimestampMS) {
			return false
		}
		state.Tool.Started, state.Tool.Title, state.Tool.Segment = true, title, p.State.Segment
		state.Tool.Args, state.Tool.Ended = false, false
	}
	// END ends parameter streaming; RESULT alone confirms terminal display.
	if !p.closeToolArguments(item.ID, item.TimestampMS, &state.Tool) {
		return false
	}
	if status == "inProgress" {
		if state.Tool.Title != item.Title || hasSummary {
			return p.message("tool-note:"+item.ID, summaryPrefix+item.Title, item.TimestampMS, true, &state.Note)
		}
		return true
	}
	if state.Tool.Result != result {
		content["messageId"], content["toolCallId"] = p.segmentID("result", item.ID, 0), id
		if !p.emit("TOOL_CALL_RESULT", content, item.TimestampMS) {
			return false
		}
		state.Tool.Result = result
	}
	return true
}

func toolResult(title, status string) string {
	switch status {
	case "completed":
		return title + " · 已完成（仅同步状态，原始输出未同步）"
	case "failed":
		return title + " · 执行失败，请在 Codex App 查看详情（原始输出未同步）"
	case "declined":
		return title + " · 已拒绝，未确认执行"
	default:
		return title + " · 状态待核验，未确认执行或成功"
	}
}
