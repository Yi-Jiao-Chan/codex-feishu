package cot

import (
	"errors"
	"maps"
	"sort"
)

// CloseSegment closes the wire run without ending the Codex turn. When the
// legacy budget is uncertain, CompleteCOT closes it without appending events.
func CloseSegment(doc Document, confirmed State, nowMS int64) (Batch, error) {
	if err := validateDocument(doc); err != nil {
		return Batch{}, err
	}
	if !confirmed.Started || confirmed.Finished || confirmed.EventCount < segmentBoundary ||
		confirmed.EventCount > SegmentHardLimit || nowMS <= 0 ||
		confirmed.ThreadID != doc.ThreadID || confirmed.TurnID != doc.TurnID {
		return Batch{}, errors.New("invalid COT rollover state")
	}
	const noticeID = "\x00segment-notice"
	// Five events for the notice and one for RUN_FINISHED.
	p := planner{doc: doc, now: nowMS, eventLimit: SegmentHardLimit - 6, Batch: Batch{State: confirmed}}
	p.State.ClosingSegment = true
	if confirmed.LegacyRecovery || confirmed.SegmentFinished {
		p.State.SegmentFinished = true
		return p.Batch, nil
	}
	p.State.Items = maps.Clone(confirmed.Items)
	if confirmed.SegmentNotice == nil {
		keys := make([]string, 0, len(p.State.Items))
		for key := range p.State.Items {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			item := p.State.Items[key]
			closed := p.closeMessage(key, nowMS, &item.Message) &&
				p.closeMessage("tool-note:"+key, nowMS, &item.Note) &&
				p.closeToolArguments(key, nowMS, &item.Tool)
			p.State.Items[key] = item
			if !closed {
				if p.State.EventCount < p.eventLimit {
					return p.Batch, nil
				}
				break
			}
		}
	}
	p.eventLimit = SegmentHardLimit
	notice := MessageState{Segment: confirmed.Segment}
	if confirmed.SegmentNotice != nil {
		notice = *confirmed.SegmentNotice
	}
	ok := p.message(noticeID, "本段进度已结束，后续进展见下一条。", nowMS, true, &notice)
	p.State.SegmentNotice = &notice
	if ok && p.emit("RUN_FINISHED", p.runContent("done"), nowMS) {
		p.State.SegmentFinished = true
	}
	return p.Batch, nil
}

func (p *planner) closeToolArguments(item string, nowMS int64, state *ToolState) bool {
	if !state.Started || state.Ended || state.Segment != p.State.Segment {
		return true
	}
	id := p.segmentID("tool", item, 0)
	if !state.Args {
		if !p.emit("TOOL_CALL_ARGS", map[string]any{"toolCallId": id, "delta": "{}"}, nowMS) {
			return false
		}
		state.Args = true
	}
	if !p.emit("TOOL_CALL_END", map[string]any{"toolCallId": id}, nowMS) {
		return false
	}
	state.Ended = true
	return true
}

// NextSegment keeps the acknowledged logical cursor and resets only the wire
// lifecycle. A legacy stream known to have exceeded the limit republishes one
// latest public progress item, since its previous delivery is not observable.
func (s State) NextSegment(doc Document) State {
	if s.LegacyRecovery && s.minimumEvents() > SegmentHardLimit {
		s.Items = maps.Clone(s.Items)
		for n := len(doc.Items) - 1; n >= 0; n-- {
			if item := doc.Items[n]; item.Kind == "message" {
				delete(s.Items, item.ID)
				break
			}
		}
	}
	s.Segment++
	s.EventCount = 0
	s.Started, s.ClosingSegment, s.SegmentFinished, s.LegacyRecovery = false, false, false, false
	s.SegmentNotice = nil
	return s
}

func (s State) minimumEvents() int {
	total := 1 // RUN_STARTED
	for _, i := range s.Items {
		for _, value := range []bool{i.Tool.Started, i.Tool.Args, i.Tool.Ended, i.Tool.Result != ""} {
			if value {
				total++
			}
		}
		for _, m := range []MessageState{i.Message, i.Note} {
			for _, value := range []bool{m.Started, m.Ended, m.ReasoningStarted, m.ReasoningEnded, m.Text != ""} {
				if value {
					total++
				}
			}
		}
	}
	return total
}
