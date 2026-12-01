package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"codex-feishu/internal/rules"
	im "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestGroupAllowUsesStructuredMentionsAndScopesTaskInput(t *testing.T) {
	ctx := context.Background()
	r, db := receiverFixture(t)
	const owner, member, other = "ou_allow_owner", "ou_allow_member", "ou_allow_other"
	r.Config.Access.OwnerOpenID = owner
	r.Config.Access.OperatorOpenIDs = append(r.Config.Access.OperatorOpenIDs, owner)
	r.Command = (Commands{Store: db, Config: r.Config}).Handle
	defaults, err := rules.DefaultPolicy("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	defaults.QuietStart, defaults.QuietEnd = "23:00", "08:00"
	r.NotificationDefaults = &defaults
	allow := func(chat, user, message string, mentions ...string) {
		t.Helper()
		e := receiverMessage(t, chat, user, message, "group", true)
		raw := `{"text":"@_user_1 /allow @_user_2"}`
		e.Event.Message.Content = &raw
		data := []map[string]any{{"key": "@_user_1", "id": map[string]string{"open_id": r.BotID}}}
		for _, id := range mentions {
			data = append(data, map[string]any{"key": "@_user_2", "id": map[string]string{"open_id": id}})
		}
		wire, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(wire, &e.Event.Message.Mentions); err != nil {
			t.Fatal(err)
		}
		if err := r.Message(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	allow("chat", "ou_operator", "not-owner", member)
	allow("chat", owner, "typed-mention")
	allow("chat", owner, "multiple-mentions", member, other)
	assertGrant := func(chat, user string, want bool) {
		t.Helper()
		allowed, err := db.GroupOperator(ctx, "host", "app", chat, user)
		if err != nil || allowed != want {
			t.Fatalf("group permission = %t, want %t: %v", allowed, want, err)
		}
	}
	assertGrant("chat", member, false)
	allow("chat", owner, "owner-grant", member)
	allow("chat", owner, "owner-grant", member)
	allow("chat", member, "member-cannot-grant", other)
	assertGrant("chat", member, true)
	assertGrant("chat", other, false)
	assertGrant("different-chat", member, false)
	reply, err := db.CommandReply(ctx, "host", "app", "owner-grant")
	if err != nil || reply.Kind != "allow_group_operator" {
		t.Fatal("missing durable grant reply", err)
	}

	topic := receiverMessage(t, "chat", member, "topic-input", "group", true)
	root, platform := "topic-root", "topic-platform"
	topic.Event.Message.RootId, topic.Event.Message.ThreadId = &root, &platform
	for _, e := range []*im.P2MessageReceiveV1{
		receiverMessage(t, "chat", member, "group-input", "group", true),
		topic,
		receiverMessage(t, "chat", member, "ambient-input", "group", false),
		receiverMessage(t, "different-chat", member, "other-group-input", "group", true),
		receiverMessage(t, "chat", other, "outsider-input", "group", true),
	} {
		if err := r.Message(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	control := receiverMessage(t, "chat", member, "group-control", "group", true)
	text := `{"text":"@_user_1 /stop"}`
	control.Event.Message.Content = &text
	if err := r.Message(ctx, control); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommandReply(ctx, "host", "app", "group-control"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("scoped member reached control command: %v", err)
	}
	policy, err := db.NotificationPolicy(ctx, "app", member)
	if err != nil || policy.QuietStart != defaults.QuietStart || policy.QuietEnd != defaults.QuietEnd {
		t.Fatal("member input did not inherit notification settings", err)
	}
	if _, err := db.NotificationPolicy(ctx, "app", other); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("unauthorized input created a notification policy", err)
	}
	receipts, err := db.ReceiptsForDeployment(ctx, "host", "thread")
	if err != nil || len(receipts) != 2 {
		t.Fatal("unexpected task input count", len(receipts), err)
	}
	for _, receipt := range receipts {
		if receipt.SenderID != member {
			t.Fatal("receipt did not persist the authenticated sender")
		}
	}
	var gotRoot, gotPlatform string
	err = db.DB.QueryRowContext(ctx, `SELECT root_message_id,platform_thread_id FROM input_source_topics
		JOIN m0_receipts ON id=receipt_id WHERE app_id='app' AND message_id='topic-input'`).Scan(&gotRoot, &gotPlatform)
	if err != nil || gotRoot != root || gotPlatform != platform {
		t.Fatal("topic input did not preserve its original reply target", err)
	}
}
