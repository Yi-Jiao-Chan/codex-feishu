package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex-feishu/internal/creation"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestCreationReceiverUsesStandaloneSelectOption(t *testing.T) {
	for _, tag := range []string{"select_static", "button"} {
		t.Run(tag, func(t *testing.T) {
			r, _ := receiverFixture(t)
			r.Config.Creation.Enabled = true
			called := false
			r.CreationAction = func(_ context.Context, user, chat, message, token string, revision int64, kind string, value, form map[string]any) error {
				called = true
				if user != "ou_operator" || chat != "chat" || message != "card" || token != "token" || revision != 3 || kind != "creation_browse" {
					t.Fatal("directory callback identity changed")
				}
				if tag == "select_static" && value["option"] != "/allowed/selected" || tag == "button" && value["option"] != nil {
					t.Fatal("callback choice did not come from the standalone select", value)
				}
				return nil
			}
			raw, err := json.Marshal(map[string]any{"event": map[string]any{
				"operator": map[string]any{"open_id": "ou_operator"},
				"context":  map[string]any{"open_chat_id": "chat", "open_message_id": "card"},
				"action":   map[string]any{"tag": tag, "option": "/allowed/selected", "value": map[string]any{"action": "creation_browse", "token": "token", "revision": 3, "option": "/forged"}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			var event callback.CardActionTriggerEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			response, err := r.Action(context.Background(), &event)
			if err != nil || !called || response.Toast == nil || response.Toast.Content != "正在打开目录…" {
				t.Fatal("directory selection was not claimed with specific feedback", err)
			}
			if event.Event.Action.Value["option"] != "/forged" || response.Card != nil {
				t.Fatal("receiver mutated ingress or raced the ordered card writer")
			}
		})
	}
}

func TestCreationReceiverRoutesEntrancesAndTopicFollowups(t *testing.T) {
	for _, tc := range []struct {
		name, chat, kind, text, root, platform string
		topicBinding, draft, receipt, guidance bool
	}{
		{name: "private ordinary", chat: "private", kind: "p2p", text: "task", draft: true},
		{name: "private slash new", chat: "private", kind: "p2p", text: "/new task", draft: true},
		{name: "entry group ordinary", chat: "oc_entry", kind: "group", text: "task", draft: true},
		{name: "bound group followup", chat: "chat", kind: "group", text: "task", receipt: true},
		{name: "bound group new", chat: "chat", kind: "group", text: "/new task", draft: true},
		{name: "bound topic followup", chat: "chat", kind: "group", text: "task", root: "root", platform: "platform-root", topicBinding: true, receipt: true},
		{name: "bound topic new", chat: "chat", kind: "group", text: "/new task", root: "root", platform: "platform-root", topicBinding: true, draft: true},
		{name: "workgroup main needs guidance", chat: "chat", kind: "group", text: "task", topicBinding: true, guidance: true},
		{name: "other topic needs guidance", chat: "chat", kind: "group", text: "task", root: "other-root", platform: "other-platform", topicBinding: true, guidance: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db := receiverFixture(t)
			r.Config.Creation.Enabled = true
			r.Config.Creation.AllowedRoots = []string{t.TempDir()}
			r.Config.Creation.EntryChatIDs = []string{"oc_entry", "chat"}
			r.Config.Creation.WorkgroupChatIDs = []string{"chat"}
			if tc.topicBinding {
				appFollowTopic(t, db, "root")
			}
			m := &creation.Manager{Store: db, Config: r.Config}
			r.Create = m.Receive
			var commands []InboundCommand
			r.Command = func(_ context.Context, in InboundCommand) error {
				commands = append(commands, in)
				return nil
			}
			e := receiverMessage(t, tc.chat, "ou_operator", "source", tc.kind, tc.kind == "group")
			body := tc.text
			if tc.kind == "group" {
				body = "@_user_1 " + body
			}
			raw, err := json.Marshal(map[string]string{"text": body})
			if err != nil {
				t.Fatal(err)
			}
			content := string(raw)
			e.Event.Message.Content = &content
			if tc.root != "" {
				e.Event.Message.RootId = &tc.root
				e.Event.Message.ThreadId = &tc.platform
			}
			for replay := 0; replay < 2; replay++ {
				if err := r.Message(context.Background(), e); err != nil {
					t.Fatal(err)
				}
			}
			var drafts int
			if err := db.DB.QueryRow(`SELECT COUNT(*) FROM creation_drafts`).Scan(&drafts); err != nil {
				t.Fatal(err)
			}
			receipts, err := db.Receipts(context.Background(), "thread")
			if err != nil {
				t.Fatal(err)
			}
			wantDrafts, wantReceipts := 0, 0
			if tc.draft {
				wantDrafts = 1
			}
			if tc.receipt {
				wantReceipts = 1
			}
			if drafts != wantDrafts || len(receipts) != wantReceipts {
				t.Fatalf("route duplicated or chose a different thread: drafts=%d receipts=%d", drafts, len(receipts))
			}
			if tc.guidance {
				if len(commands) != 2 || commands[0].RouteFeedback == "" || commands[0].ThreadID != "" || commands[0].SourceRootID != tc.root || commands[0].SourceThreadID != tc.platform {
					t.Fatal("unbound workgroup message guessed a topic or lost its reply identity")
				}
			} else if len(commands) != 0 {
				t.Fatal("creation/followup was also routed as a command")
			}
			if tc.draft {
				var body, root, platform string
				if err := db.DB.QueryRow(`SELECT body,source_root_id,source_thread_id FROM creation_drafts`).Scan(&body, &root, &platform); err != nil {
					t.Fatal(err)
				}
				if body != "task" || root != tc.root || platform != tc.platform {
					t.Fatal("creation draft lost its prefill or source topic")
				}
			}
		})
	}
}

func TestCreationReceiverOversizedTaskHasFeedbackInItsOriginalTopic(t *testing.T) {
	for _, topic := range []bool{false, true} {
		t.Run(map[bool]string{false: "private", true: "bound topic"}[topic], func(t *testing.T) {
			r, db := receiverFixture(t)
			r.Config.Creation.Enabled = true
			r.Config.Creation.AllowedRoots = []string{t.TempDir()}
			m := &creation.Manager{Store: db, Config: r.Config}
			r.Create = m.Receive
			chat, kind, root, platform := "private", "p2p", "root", "platform-root"
			if topic {
				appFollowTopic(t, db, root)
				chat, kind = "chat", "group"
			}
			in := receiverMessage(t, chat, "ou_operator", "oversized", kind, topic)
			body := "/new " + strings.Repeat("长", creation.MaxTaskRunes+1)
			if topic {
				body = "@_user_1 " + body
				in.Event.Message.RootId = &root
				in.Event.Message.ThreadId = &platform
			}
			raw, _ := json.Marshal(map[string]string{"text": body})
			content := string(raw)
			in.Event.Message.Content = &content
			var replies []InboundCommand
			r.Command = func(_ context.Context, feedback InboundCommand) error {
				replies = append(replies, feedback)
				return nil
			}
			if err := r.Message(context.Background(), in); err != nil {
				t.Fatal("oversized task caused ingress failure without feedback", err)
			}
			if len(replies) != 1 || !strings.Contains(replies[0].RouteFeedback, "4000") || replies[0].MessageID != "oversized" || replies[0].ChatID != chat || strings.Contains(replies[0].Text, "长") {
				t.Fatal("task size rejection was silent or retained the oversized body")
			}
			if topic && (replies[0].ThreadID != "thread" || replies[0].SourceRootID != root || replies[0].SourceThreadID != platform) {
				t.Fatal("task size feedback lost its original topic")
			}
			var drafts, receipts int
			if err := db.DB.QueryRow(`SELECT COUNT(*) FROM creation_drafts`).Scan(&drafts); err != nil {
				t.Fatal(err)
			}
			if err := db.DB.QueryRow(`SELECT COUNT(*) FROM m0_receipts`).Scan(&receipts); err != nil {
				t.Fatal(err)
			}
			if drafts != 0 || receipts != 0 {
				t.Fatal("oversized creation reached a draft or an existing native thread")
			}
		})
	}
}

func TestReceiverQuickStartAndTopicsInSameGroup(t *testing.T) {
	ctx := context.Background()
	r, db := receiverFixture(t)
	r.Config.Access.OwnerOpenID = "owner"
	r.Config.Creation.Enabled = true
	r.Config.Creation.TopicsEnabled = true
	r.Config.Creation.WorkgroupChatIDs = []string{"chat", "other-chat"}
	r.Config.Creation.QuickStartDirectory = t.TempDir()
	r.Config.Creation.AllowedRoots = []string{r.Config.Creation.QuickStartDirectory}
	m := &creation.Manager{Store: db, Config: r.Config}
	r.Create = m.Receive
	if _, err := db.DB.Exec(`INSERT INTO thread_observations(host_id,thread_id,origin,state) VALUES('host','dedicated-topic','new','eligible');
	 INSERT INTO create_intents(intent_id,host_id,thread_id,owner_id,name,members_json,state,chat_id,created_at)
	 VALUES ('topic-intent','host','dedicated-topic','owner','topic','[]','confirmed','chat',1);
	 INSERT INTO bindings(host_id,thread_id,intent_id,chat_id,follow_mode,root_message_id,platform_thread_id)
	 VALUES ('host','dedicated-topic','topic-intent','chat','topic','bound-root','bound-platform');`); err != nil {
		t.Fatal(err)
	}
	send := func(chat, id, root, platform, content string) {
		t.Helper()
		ev := receiverMessage(t, chat, "ou_operator", id, "group", true)
		ev.Event.Message.RootId, ev.Event.Message.ThreadId = &root, &platform
		body, _ := json.Marshal(map[string]string{"text": "@_user_1 " + content})
		wire := string(body)
		ev.Event.Message.Content = &wire
		if err := r.Message(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	send("chat", "main-input", "", "", "group question")
	send("chat", "topic-input", "bound-root", "bound-platform", "topic question")
	send("chat", "fallback-input", "other-root", "other-platform", "group context from topic")
	send("chat", "new-topic", "other-root", "other-platform", "/new independent task")
	send("chat", "quick-topic", "quick-root", "quick-platform", "/thread-session")
	send("chat", "existing-session-command", "bound-root", "bound-platform", "/thread-session")
	send("unlisted", "out-of-scope", "", "", "unauthorized group")
	for source, want := range map[string]string{"main-input": "thread", "topic-input": "dedicated-topic", "fallback-input": "thread"} {
		var thread string
		if err := db.DB.QueryRow(`SELECT thread_id FROM m0_receipts WHERE message_id=?`, source).Scan(&thread); err != nil || thread != want {
			t.Fatalf("unexpected session for %s: got %s, want %s (%v)", source, thread, want, err)
		}
	}
	var target string
	if err := db.DB.QueryRow(`SELECT existing_target FROM creation_drafts WHERE source_message_id='new-topic' AND state='draft'`).Scan(&target); err != nil || target != "topic" {
		t.Fatal("explicit /new did not create a fixed-target directory draft", err)
	}
	root, platform, err := db.InputSourceTopic(ctx, "host", "thread", "fallback-input")
	if err != nil || root != "other-root" || platform != "other-platform" {
		t.Fatal("fallback lost its topic", root, platform, err)
	}
	if _, err := db.DB.Exec(`INSERT INTO thread_observations(host_id,thread_id,origin,state) VALUES('host','other-topic','new','eligible');
	 INSERT INTO create_intents(intent_id,host_id,thread_id,owner_id,name,members_json,state,chat_id,created_at)
	 VALUES ('other-intent','host','other-topic','owner','topic','[]','confirmed','other-chat',1);
	 INSERT INTO bindings(host_id,thread_id,intent_id,chat_id,follow_mode,root_message_id,platform_thread_id)
	 VALUES ('host','other-topic','other-intent','other-chat','topic','existing-root','existing-platform');`); err != nil {
		t.Fatal(err)
	}
	send("other-chat", "cold-topic", "cold-root", "cold-platform", "quick topic question")
	send("other-chat", "first-group-input", "", "", "quick group question")
	for source, mode := range map[string]string{"cold-topic": "topic", "first-group-input": "group", "quick-topic": "topic"} {
		var target string
		err := db.DB.QueryRow(`SELECT w.follow_mode FROM creation_workflows w JOIN creation_drafts d ON d.draft_id=w.draft_id WHERE d.source_message_id=?`, source).Scan(&target)
		if err != nil || target != mode {
			t.Fatalf("quick start for %s: got %q, want %q (%v)", source, target, mode, err)
		}
	}
	var wrong int
	if err := db.DB.QueryRow(`SELECT COUNT(*) FROM creation_drafts WHERE source_message_id IN ('out-of-scope','existing-session-command')`).Scan(&wrong); err != nil || wrong != 0 {
		t.Fatalf("unauthorized or already-bound topic created a draft: %d %v", wrong, err)
	}
}

func TestReceiverOwnerMentionQuickStartsInUnlistedGroup(t *testing.T) {
	ctx := context.Background()
	r, db := receiverFixture(t)
	r.Config.Access.OwnerOpenID = "ou_owner"
	r.Config.Access.OperatorOpenIDs = append(r.Config.Access.OperatorOpenIDs, "ou_owner")
	r.Config.Creation.Enabled = true
	r.Config.Creation.QuickStartDirectory = t.TempDir()
	r.Config.Creation.AllowedRoots = []string{r.Config.Creation.QuickStartDirectory}
	manager := &creation.Manager{Store: db, Config: r.Config}
	r.Create = manager.Receive
	var feedback []string
	r.Command = func(_ context.Context, in InboundCommand) error {
		feedback = append(feedback, in.MessageID)
		return nil
	}
	for _, in := range []struct {
		id, user, body string
		mentioned      bool
	}{
		{"unlisted-operator", "ou_operator", "@_user_1 question", true},
		{"owner-no-mention", "ou_owner", "question", false},
		{"owner-new-command", "ou_owner", "@_user_1 /new task", true},
		{"owner-first-mention", "ou_owner", "@_user_1 question", true},
	} {
		event := receiverMessage(t, "new-unlisted-group", in.user, in.id, "group", in.mentioned)
		raw, _ := json.Marshal(map[string]string{"text": in.body})
		body := string(raw)
		event.Event.Message.Content = &body
		if err := r.Message(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	var source, mode string
	err := db.DB.QueryRow(`SELECT d.source_message_id,i.follow_mode FROM creation_workflows i JOIN creation_drafts d USING(draft_id)`).Scan(&source, &mode)
	if err != nil || source != "owner-first-mention" || mode != "group" {
		t.Fatal("first owner mention did not claim the new group session", source, mode, err)
	}
	var drafts int
	if err := db.DB.QueryRow(`SELECT COUNT(*) FROM creation_drafts`).Scan(&drafts); err != nil || drafts != 1 {
		t.Fatal("an unmentioned or out-of-scope input admitted creation", drafts, err)
	}
	for _, id := range feedback {
		if id == source {
			t.Fatal("successful quick start also sent the instruction help")
		}
	}
}
