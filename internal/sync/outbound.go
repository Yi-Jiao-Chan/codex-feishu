// Package sync reconciles public Codex content and its Feishu deliveries.
package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"codex-feishu/internal/cot"
	"codex-feishu/internal/feishu"
	"codex-feishu/internal/latency"
	"codex-feishu/internal/store"
)

type MessageGateway interface {
	SendCard(context.Context, string, string, string, string) (string, error)
	ReplyCard(context.Context, string, string, string) (string, error)
	UpdateCard(context.Context, string, string) error
}

type TopicMessageGateway interface {
	ReplyTopicCard(context.Context, string, string, string) (string, error)
}

type TopicResultGateway interface {
	ReplyTopicCardResult(context.Context, string, string, string) (feishu.TopicCardResult, error)
}

type MembershipGateway interface {
	MemberIDs(context.Context, string) ([]string, error)
}

type COTGateway interface {
	CreateCOT(context.Context, string, string, bool) (feishu.COTMessage, error)
	AppendCOT(context.Context, string, string, []feishu.COTEvent) error
	CompleteCOT(context.Context, string, string, string) error
}

// Outbound dispatches public cards. Optional notifications must have been
// scheduled at first observation. Membership is read outside SQL transactions;
// missing proof suppresses mentions while body delivery continues.
type Outbound struct {
	Store                 *store.Store
	Gateway               MessageGateway
	BeginWrite            func(context.Context, store.Binding) (context.Context, func(), error)
	Mentions              *store.MentionOptions
	Membership            MembershipGateway
	Readback              MessageReadbackGateway
	Latency               latency.Observer
	MinProgressIntervalMS int64
	Now                   func() time.Time // Clock at response receipt, not request start.
}

var errSharedTopicUnavailable = errors.New("source topic is unavailable for this group reply")

type DeliveryResult struct {
	AttemptID, Key, Kind, TurnID, State, MessageID string
}

// DispatchOne performs at most one remote write. An empty AttemptID means no
// currently dispatchable work. The journal is committed before invoking the
// gateway; a failed local confirmation leaves it frozen for startup recovery.
func (o Outbound) DispatchOne(ctx context.Context, host, thread string, nowMS int64) (DeliveryResult, error) {
	if o.Store == nil || o.Gateway == nil {
		return DeliveryResult{}, errors.New("outbound requires store and gateway")
	}
	var readbackErr error
	if result, err := o.ReconcileOne(ctx, host, thread, nowMS); result.AttemptID != "" {
		return result, err
	} else {
		// A failed GET has a persisted cooldown. It must not starve unrelated
		// ready documents; the original unknown target stays unclaimable.
		readbackErr = err
	}
	ready, err := o.Store.ReadyMirrorsAt(ctx, host, thread, nowMS)
	if err != nil {
		return DeliveryResult{}, err
	}
	for _, m := range ready {
		options := store.MentionOptions{}
		if o.Mentions != nil {
			options = *o.Mentions
			options.ChatID, options.MemberIDs = "", nil
			if options.Enabled && m.EventType != "" && m.RemoteID == "" && o.Membership != nil {
				binding, err := o.Store.Binding(ctx, host, thread)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return DeliveryResult{}, err
				}
				if err == nil {
					started := time.Now()
					members, err := o.Membership.MemberIDs(ctx, binding.ChatID)
					o.Latency.Record("delivery.membership", host, thread, m.TurnID, m.Key, time.Since(started), latency.Result(err))
					if err == nil {
						options.ChatID, options.MemberIDs = binding.ChatID, members
					}
				}
			}
		}
		claimAt := nowMS
		// Membership may paginate or wait on the network across a quiet-hours
		// boundary. Formal runtime supplies its clock; recheck at claim time.
		if o.Now != nil {
			if current := o.Now().UnixMilli(); current > claimAt {
				claimAt = current
			}
		}
		result, claimed, err := o.claimAndDispatch(ctx, host, thread, m, claimAt, options)
		if errors.Is(err, errSharedTopicUnavailable) {
			if readbackErr == nil {
				readbackErr = err
			}
			continue
		}
		if err != nil {
			return result, err
		}
		if claimed {
			return result, nil
		}
	}
	return DeliveryResult{}, readbackErr
}

// claimAndDispatch owns one candidate's write lease from its durable claim
// through the single gateway operation and its local result save. A lease is
// intentionally acquired per candidate so a later candidate cannot reuse a
// grant that covered an earlier write.
func (o Outbound) claimAndDispatch(ctx context.Context, host, thread string, m store.Mirror, claimAt int64, options store.MentionOptions) (result DeliveryResult, claimed bool, err error) {
	started := time.Now()
	var stage string
	defer func() {
		if stage == "" {
			return
		}
		outcome := "unknown"
		if err == nil {
			switch result.State {
			case "confirmed", "rejected", "deferred", "unknown":
				outcome = result.State
			}
		}
		o.Latency.Record(stage+".finished", host, thread, m.TurnID, m.Key, time.Since(started), outcome)
	}()
	binding, err := o.Store.Binding(ctx, host, thread)
	if err != nil {
		return DeliveryResult{}, false, err
	}
	if binding.RepairRequired {
		return DeliveryResult{}, false, store.ErrTargetRepair
	}
	target := binding
	if binding.FollowMode != "topic" && m.ParentMessageID != "" {
		root, platformThread, err := o.Store.InputSourceTopic(ctx, host, thread, m.ParentMessageID)
		if err != nil {
			return DeliveryResult{}, false, err
		}
		if root != "" {
			target.FollowMode, target.RootMessageID, target.PlatformThreadID = "topic", root, platformThread
		}
	}
	if target.FollowMode == "topic" {
		if _, ok := o.Gateway.(TopicMessageGateway); !ok {
			return DeliveryResult{}, false, errors.New("topic reply gateway unavailable")
		}
	}
	if _, nativeCOT, err := cot.Parse(m.Card); err != nil {
		return DeliveryResult{}, false, err
	} else if nativeCOT {
		if _, ok := o.Gateway.(COTGateway); !ok {
			return DeliveryResult{}, false, errors.New("native progress gateway unavailable")
		}
	}
	leaseCtx := ctx
	release := func() {}
	if o.BeginWrite != nil {
		binding, err := o.Store.Binding(ctx, host, thread)
		if err != nil {
			return DeliveryResult{}, false, err
		}
		leaseCtx, release, err = o.BeginWrite(ctx, binding)
		if err != nil {
			if release != nil {
				release()
			}
			return DeliveryResult{}, false, err
		}
		if leaseCtx == nil {
			if release != nil {
				release()
			}
			return DeliveryResult{}, false, errors.New("outbound write lease unavailable")
		}
		if release == nil {
			return DeliveryResult{}, false, errors.New("outbound write lease unavailable")
		}
	}
	defer release()
	if err := leaseCtx.Err(); err != nil {
		return DeliveryResult{}, false, err
	}
	if target.FollowMode == "topic" {
		reader, _ := o.Gateway.(TopicRootReader)
		if reader == nil {
			reader = o.Readback
		}
		if err := VerifyTopicRoot(leaseCtx, reader, target); err != nil {
			if binding.FollowMode != "topic" {
				return DeliveryResult{}, false, errors.Join(errSharedTopicUnavailable, err)
			}
			if errors.Is(err, ErrTopicRootGone) {
				if persistErr := o.Store.MarkBindingRepair(leaseCtx, host, thread, "topic_root_unavailable"); persistErr != nil {
					return DeliveryResult{}, false, persistErr
				}
			}
			return DeliveryResult{}, false, err
		}
	}
	// Authorization and the topic-root GET can cross a quiet-hours boundary.
	// Recompute notification time after both, before freezing the wire card.
	if o.Now != nil {
		claimAt = max(claimAt, o.Now().UnixMilli())
	}
	a, claimed, err := o.Store.ClaimMirrorWithMentions(leaseCtx, host, thread, m.Key, m.Revision, claimAt, options, o.MinProgressIntervalMS)
	if err != nil || !claimed {
		return DeliveryResult{}, claimed, err
	}
	stage = deliveryLatencyStage(m.Kind, a.Operation, a.COTStep)
	o.Latency.Record(stage+".claimed", host, thread, m.TurnID, m.Key, time.Since(started), "ok")
	result = DeliveryResult{AttemptID: a.ID, Key: m.Key, Kind: m.Kind, TurnID: m.TurnID}
	// A lease may be revoked after the durable claim. Keep the attempt
	// dispatching for conservative recovery, but never issue the gateway call.
	if err := leaseCtx.Err(); err != nil {
		result.State = "unknown"
		return result, true, err
	}
	var remoteID string
	var sendErr error
	var topicThreadID string
	cotID := a.COTID
	rpcStarted := time.Now()
	if a.COTStep != "" {
		gateway := o.Gateway.(COTGateway)
		switch a.COTStep {
		case "create":
			response, err := gateway.CreateCOT(leaseCtx, a.ChatID, a.ParentMessageID, a.FollowMode == "topic")
			remoteID, cotID, sendErr = response.MessageID, response.COTID, err
			if err == nil && (remoteID == "" || cotID == "") {
				sendErr = &feishu.Unknown{Operation: "native progress identity incomplete"}
			}
		case "append":
			var events []feishu.COTEvent
			if json.Unmarshal([]byte(a.COTEvents), &events) != nil {
				sendErr = errors.New("invalid frozen progress events")
			} else {
				sendErr = gateway.AppendCOT(leaseCtx, a.TargetMessageID, a.COTID, events)
			}
			remoteID = a.TargetMessageID
		case "complete":
			doc, _, err := cot.Parse(a.Card)
			var next cot.State
			if err == nil {
				err = json.Unmarshal([]byte(a.COTState), &next)
			}
			if err != nil {
				sendErr = err
			} else {
				reason := "error"
				if doc.Status == "completed" || next.ClosingSegment {
					reason = "done"
				}
				sendErr = gateway.CompleteCOT(leaseCtx, a.TargetMessageID, a.COTID, reason)
			}
			remoteID = a.TargetMessageID
		default:
			sendErr = errors.New("unsupported frozen progress operation")
		}
	} else {
		switch a.Operation {
		case "send":
			remoteID, sendErr = o.Gateway.SendCard(leaseCtx, "chat_id", a.ChatID, a.Card, a.ID)
		case "reply":
			if a.FollowMode == "topic" {
				if gateway, ok := o.Gateway.(TopicResultGateway); ok {
					response, err := gateway.ReplyTopicCardResult(leaseCtx, a.ParentMessageID, a.Card, a.ID)
					remoteID, sendErr = response.MessageID, err
					if err == nil && response.MessageID != "" && response.ThreadID != "" {
						topicThreadID = response.ThreadID
					}
				} else {
					remoteID, sendErr = o.Gateway.(TopicMessageGateway).ReplyTopicCard(leaseCtx, a.ParentMessageID, a.Card, a.ID)
				}
			} else {
				remoteID, sendErr = o.Gateway.ReplyCard(leaseCtx, a.ParentMessageID, a.Card, a.ID)
			}
		case "update":
			sendErr = o.Gateway.UpdateCard(leaseCtx, a.TargetMessageID, a.Card)
			remoteID = a.TargetMessageID
		default:
			// Schema constraints and ClaimMirror make this unreachable.
			sendErr = errors.New("unsupported persisted outbound operation")
		}
	}
	o.Latency.Record(stage+".rpc", host, thread, m.TurnID, m.Key, time.Since(rpcStarted), latency.Result(sendErr))
	if binding.FollowMode != "topic" && topicThreadID != "" && topicThreadID != a.PlatformThreadID {
		sendErr = &feishu.Unknown{Operation: "topic reply returned a different thread"}
	}
	if binding.FollowMode == "topic" && topicThreadID != "" {
		if persistErr := o.Store.RecordBindingPlatformThread(leaseCtx, host, thread, topicThreadID); persistErr != nil {
			if errors.Is(persistErr, store.ErrConflict) {
				if markErr := o.Store.MarkBindingRepair(leaseCtx, host, thread, "topic_identity_conflict"); markErr != nil {
					return result, true, markErr
				}
			}
			result.State = "unknown"
			return result, true, persistErr
		}
	}
	var limited *feishu.RateLimited
	if errors.As(sendErr, &limited) {
		clock := o.Now
		if clock == nil {
			clock = time.Now
		}
		receivedAt := clock().UnixMilli()
		if receivedAt < claimAt {
			receivedAt = claimAt
		}
		delay := limited.RetryAfter.Milliseconds()
		if delay < 1000 {
			delay = 1000
		}
		if err := o.Store.DeferMirrorAttempt(leaseCtx, a.ID, receivedAt, delay); err != nil {
			result.State = "unknown"
			return result, true, err
		}
		result.State = "deferred"
		return result, true, nil
	}
	result.State = "confirmed"
	var rejected *feishu.Rejected
	if sendErr != nil || remoteID == "" {
		result.State, remoteID = "unknown", ""
		if errors.As(sendErr, &rejected) {
			result.State = "rejected"
		}
	}
	if binding.FollowMode == "topic" && feishu.TopicTargetRejected(sendErr) {
		if err := o.Store.MarkBindingRepair(leaseCtx, host, thread, "topic_target_rejected"); err != nil {
			return result, true, err
		}
	}
	var finishErr error
	if a.COTStep != "" {
		finishErr = o.Store.FinishCOTAttempt(leaseCtx, a.ID, result.State, remoteID, cotID)
	} else if result.State == "rejected" && rejected != nil {
		finishErr = o.Store.FinishRejectedMirrorAttempt(leaseCtx, a.ID, store.MirrorRejection{Code: rejected.Code, HTTPStatus: rejected.HTTPStatus, RequestID: rejected.RequestID})
	} else {
		finishErr = o.Store.FinishMirrorAttempt(leaseCtx, a.ID, result.State, remoteID)
	}
	if finishErr != nil {
		// The gateway may already have accepted the operation. Never
		// turn a failed local commit into another remote request.
		result.State = "unknown"
		return result, true, finishErr
	}
	result.MessageID = remoteID
	return result, true, nil
}

// Labels come only from the persisted operation enums, never document content.
func deliveryLatencyStage(kind, operation, cotStep string) string {
	switch kind {
	case "human", "progress", "final":
	default:
		kind = "unknown"
	}
	if cotStep != "" {
		switch cotStep {
		case "create":
			operation = "cot_create"
		case "append":
			operation = "cot_append"
		case "complete":
			operation = "cot_complete"
		default:
			operation = "unknown"
		}
	} else {
		switch operation {
		case "send", "reply", "update":
		default:
			operation = "unknown"
		}
	}
	return "delivery." + kind + "." + operation
}
