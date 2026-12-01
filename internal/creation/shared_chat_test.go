package creation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"codex-feishu/internal/feishu"
	"codex-feishu/internal/store"
)

func TestScopedMemberCanStartAGroupSessionWithoutCreationCommands(t *testing.T) {
	h := newManagerHarness(t)
	h.m.Config.Creation.QuickStartDirectory = h.root
	h.m.Config.Access.OperatorOpenIDs = []string{"ou_owner", "ou_creator"}
	ctx := context.Background()
	owner := h.m.Config.Access.OwnerOpenID
	const chat, member = "oc_member_group", "ou_other"
	const host, app = "host", "app"
	_, _, err := h.s.ApplyLocalCommand(ctx, store.CommandRequest{
		HostID: host, AppID: app, UserID: owner, OwnerOpenID: owner, Operators: []string{owner},
		ChatID: chat, ChatType: "group", MessageID: "allow-member", Kind: "allow_group_operator", GroupOperatorOpenID: member,
	}, h.m.now())
	if err != nil {
		t.Fatal(err)
	}
	in := Inbound{MessageID: "grant-input", ChatType: "group", ChatID: chat, UserID: member, Mentioned: true}
	for _, text := range []string{"/new select directory", "/thread-session separate"} {
		in.Text = text
		if handled, err := h.m.Receive(ctx, in); err != nil || handled {
			t.Fatalf("scoped member could use explicit creation: handled=%t, err=%v", handled, err)
		}
	}
	other := in
	other.ChatID, other.Text = "oc_other_group", "question"
	if handled, err := h.m.Receive(ctx, other); err != nil || handled {
		t.Fatalf("ungranted group could create: handled=%t, err=%v", handled, err)
	}
	in.Text = "question in the granted group"
	for _, id := range []string{"grant-input", "grant-followup"} {
		in.MessageID = id
		if handled, err := h.m.Receive(ctx, in); err != nil || !handled {
			t.Fatal("granted group input was not retained", err)
		}
	}
	h.restart()
	h.tick()
	h.tick()
	b, err := h.s.BindingByChat(ctx, host, chat)
	if err != nil || len(h.n.starts) != 1 || len(h.n.adds) != 1 || h.g.groups != 0 {
		t.Fatal("scoped quick start failed across restart", err, h.order, h.notices)
	}
	receipts, err := h.s.Receipts(ctx, b.ThreadID)
	if err != nil || len(receipts) != 2 {
		t.Fatal("scoped quick start lost its queued inputs", err)
	}
}

func TestQuickStartSharesOneWorkflowAcrossConcurrentMentionsAndRestart(t *testing.T) {
	h := newManagerHarness(t)
	enableManagerTopics(h)
	h.m.Config.Creation.QuickStartDirectory = t.TempDir()
	h.m.Config.Creation.AllowedRoots = append(h.m.Config.Creation.AllowedRoots, h.m.Config.Creation.QuickStartDirectory)
	ctx := context.Background()
	const total = 8
	var wg sync.WaitGroup
	for j := 0; j < total; j++ {
		wg.Go(func() {
			in := Inbound{MessageID: fmt.Sprintf("source-%d", j), ChatType: "group", ChatID: "oc_workgroup", UserID: "ou_creator", Text: fmt.Sprintf("question %d", j)}
			for replay := 0; replay < 2; replay++ {
				if handled, err := h.m.Receive(ctx, in); err != nil || !handled {
					t.Errorf("quick input not retained: %t %v", handled, err)
				}
			}
		})
	}
	wg.Wait()
	if got := h.count(`SELECT COUNT(*) FROM creation_workflows`); got != 1 || h.g.groups != 0 || len(h.n.starts) != 0 {
		t.Fatal("ingress created duplicate workflows or did remote work", got)
	}
	h.restart()
	h.tick()
	h.tick()
	b, err := h.s.BindingByChat(ctx, "host", "oc_workgroup")
	if err != nil || len(h.n.starts) != 1 || h.n.starts[0].CWD != h.m.Config.Creation.QuickStartDirectory || h.g.groups != 0 || h.g.roots != 0 || len(h.n.adds) != 1 {
		t.Fatal("quick start changed destination, directory, or initial native submission", b, err, h.order)
	}
	if h.g.replies != 0 || h.g.updates != 0 || h.count(`SELECT COUNT(*) FROM creation_attempts WHERE step LIKE 'entry:%'`) != 0 {
		t.Fatal("healthy quick start published an extra creation card")
	}
	if got := h.count(`SELECT COUNT(*) FROM m0_receipts WHERE chat_id='oc_workgroup' AND thread_id=?`, b.ThreadID); got != total {
		t.Fatalf("concurrent messages were lost or duplicated: %d", got)
	}
}

func TestExistingTopicNewConfirmsDirectoryAndKeepsGroupBinding(t *testing.T) {
	h := newManagerHarness(t)
	enableManagerTopics(h)
	h.m.Config.Creation.QuickStartDirectory = h.root
	ctx := context.Background()
	in := Inbound{MessageID: "group-input", ChatType: "group", ChatID: "oc_workgroup", UserID: "ou_creator", Text: "group question"}
	if handled, err := h.m.Receive(ctx, in); err != nil || !handled {
		t.Fatal("quick group not handled", err)
	}
	h.tick()
	group, err := h.s.BindingByChat(ctx, "host", in.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	root, platform, deleted := "user-topic-root", "user-topic-thread", false
	h.g.cards = make(map[string]feishu.CardMessage)
	h.g.cards[root] = feishu.CardMessage{ID: root, ChatID: in.ChatID, ThreadID: &platform, Deleted: &deleted}
	in.Bound, in.Topic, in.RootID, in.PlatformThreadID = true, true, root, platform
	in.MessageID, in.Text = "topic-input", "/new independent work"
	for _, message := range []string{"topic-input", "competing-topic-input"} {
		in.MessageID = message
		if handled, err := h.m.Receive(ctx, in); err != nil || !handled {
			t.Fatal("topic /new not handled", err)
		}
	}
	manual := t.TempDir()
	h.m.Config.Creation.AllowedRoots = append(h.m.Config.Creation.AllowedRoots, manual)
	h.tick()
	if len(h.n.starts) != 1 {
		t.Fatal("/new auto-started without directory confirmation")
	}
	for _, message := range []string{"topic-input", "competing-topic-input"} {
		d := h.draft(message)
		if d.ExistingTarget != "topic" || d.CardID == "" || d.State != "draft" {
			t.Fatal("topic creation did not get a locked, editable draft")
		}
		if err := h.action(d, "creation_submit", localCreationForm(map[string]any{"creation_directory": manual, "creation_mode": "group", "creation_target": "other-chat"})); err != nil {
			t.Fatal(err)
		}
	}
	h.tick()
	topic, err := h.s.BindingByTarget(ctx, "host", in.ChatID, root, platform)
	if err != nil || topic.ThreadID == group.ThreadID || topic.RootMessageID != root || topic.PlatformThreadID != platform || h.g.roots != 0 || h.g.groups != 0 || len(h.n.starts) != 2 || h.n.starts[1].CWD != filepath.Clean(manual) {
		t.Fatal("explicit creation did not attach precisely one new session to the current topic", topic, err, h.order, h.notices)
	}
	for _, message := range []string{"topic-input", "competing-topic-input"} {
		d := h.draft(message)
		if d.State == "draft" && d.ErrorCode != "target-claimed" {
			t.Fatal("losing confirmation did not get an explicit conflict", d.ErrorCode)
		}
	}
}

func TestQuickStartUsesTheCurrentTopic(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
		hasGroup         bool
	}{
		{name: "first mention without group session", text: "answer in this topic", want: "answer in this topic"},
		{name: "command separates an existing group session", text: "/thread-session topic task", want: "topic task", hasGroup: true},
		{name: "command alone starts a durable session", text: "/thread-session", want: emptyTopicStartPrompt, hasGroup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newManagerHarness(t)
			enableManagerTopics(h)
			h.m.Config.Creation.QuickStartDirectory = h.root
			ctx := context.Background()
			in := Inbound{ChatType: "group", ChatID: "oc_workgroup", UserID: "ou_creator"}
			if tc.hasGroup {
				first := in
				first.MessageID, first.Text = "group-first", "group task"
				if handled, err := h.m.Receive(ctx, first); !handled || err != nil {
					t.Fatal("group session setup failed", handled, err)
				}
				h.tick()
			}

			root, platform, deleted := "existing-topic-root", "existing-topic-platform", false
			if h.g.cards == nil {
				h.g.cards = make(map[string]feishu.CardMessage)
			}
			h.g.cards[root] = feishu.CardMessage{ID: root, ChatID: in.ChatID, ThreadID: &platform, Deleted: &deleted}
			in.Bound, in.Topic, in.RootID, in.PlatformThreadID = tc.hasGroup, true, root, platform
			in.MessageID, in.Text = "topic-first", tc.text
			if handled, err := h.m.Receive(ctx, in); !handled || err != nil {
				t.Fatal("first topic input not accepted", handled, err)
			}

			const followers = 4
			var wg sync.WaitGroup
			for j := 0; j < followers; j++ {
				wg.Go(func() {
					next := in
					next.MessageID, next.Text = fmt.Sprintf("topic-follow-%d", j), fmt.Sprintf("follow-up %d", j)
					if tc.hasGroup {
						next.Text = "/thread-session " + next.Text
					}
					for range 2 {
						if handled, err := h.m.Receive(ctx, next); !handled || err != nil {
							t.Errorf("topic follow-up not retained: %t %v", handled, err)
						}
					}
				})
			}
			wg.Wait()

			if tc.hasGroup {
				blank := in
				blank.MessageID, blank.Text = "redundant-start", "/thread-session"
				if handled, err := h.m.Receive(ctx, blank); !handled || err != nil {
					t.Fatal("concurrent bare topic command did not reuse pending creation", handled, err)
				}
			}

			h.restart()
			h.tick()
			topic, err := h.s.BindingByTopic(ctx, "host", in.ChatID, root, platform)
			if err != nil || topic.RootMessageID != root || topic.PlatformThreadID != platform {
				t.Fatal("did not create a binding for the original topic", topic, err)
			}
			group, err := h.s.BindingByChat(ctx, "host", in.ChatID)
			if tc.hasGroup && (err != nil || group.ThreadID == topic.ThreadID) || !tc.hasGroup && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("topic quick start changed the group session", group, err)
			}
			wantStarts := 1
			if tc.hasGroup {
				wantStarts++
			}
			if len(h.n.starts) != wantStarts || h.n.starts[wantStarts-1].CWD != h.root || h.n.adds[wantStarts-1].body != tc.want || h.g.roots != 0 || h.g.groups != 0 {
				t.Fatal("topic quick start created duplicate or replacement destinations, or sent the wrong input", h.order)
			}
			if h.g.replies != 0 || h.g.updates != 0 {
				t.Fatal("topic quick start published an extra creation card")
			}
			if got := h.count(`SELECT COUNT(*) FROM m0_receipts WHERE thread_id=?`, topic.ThreadID); got != 1+followers {
				t.Fatalf("topic-specific follow-ups lost or duplicated: %d", got)
			}
			if tc.hasGroup {
				if handled, err := h.m.Receive(ctx, in); !handled || err != nil {
					t.Fatal("replayed command was not deduplicated", handled, err)
				}
				in.MessageID = "new-command-after-creation"
				if handled, err := h.m.Receive(ctx, in); !handled || !errors.Is(err, ErrTopicAlreadyBound) {
					t.Fatal("command did not report already-bound topic", handled, err)
				}
			}
		})
	}
}

func TestQuickStartOwnerUnlistedTopicSurvivesRestart(t *testing.T) {
	h := newManagerHarness(t)
	enableManagerTopics(h)
	h.m.Config.Creation.QuickStartDirectory = h.root
	h.m.Config.Access.OperatorOpenIDs = append(h.m.Config.Access.OperatorOpenIDs, "ou_owner")
	h.g.cards = map[string]feishu.CardMessage{}
	ctx := context.Background()
	root, platform, deleted := "human-root", "human-platform", false
	h.g.cards[root] = feishu.CardMessage{ID: root, ChatID: "new-unlisted-group", ThreadID: &platform, Deleted: &deleted}
	for _, message := range []string{"first", "follower"} {
		in := Inbound{MessageID: message, ChatID: "new-unlisted-group", ChatType: "group", UserID: "ou_owner", Text: "question",
			RootID: root, PlatformThreadID: platform, Topic: true, Mentioned: true}
		if handled, err := h.m.Receive(ctx, in); err != nil || !handled {
			t.Fatal("owner's mention was not admitted in the new topic", handled, err)
		}
	}
	h.restart()
	h.tick()
	topic, err := h.s.BindingByTopic(ctx, "host", "new-unlisted-group", root, platform)
	if err != nil || len(h.n.starts) != 1 || h.n.starts[0].CWD != h.root || len(h.n.adds) != 1 {
		t.Fatal("new topic did not start in the quick-start directory after restart", topic, h.order, err)
	}
	if got := h.count(`SELECT COUNT(*) FROM m0_receipts WHERE thread_id=?`, topic.ThreadID); got != 2 {
		t.Fatal("topic follow-up was not retained across restart", got)
	}
}

func TestQuickStartOnlyPublishesAnEntryCardOnFailure(t *testing.T) {
	h := newManagerHarness(t)
	h.m.Config.Creation.QuickStartDirectory = h.root
	h.m.Native = nil
	ctx := context.Background()
	in := Inbound{MessageID: "quick", ChatID: "oc_entry", ChatType: "group", UserID: "ou_creator", Text: "question"}
	if handled, err := h.m.Receive(ctx, in); !handled || err != nil {
		t.Fatal("quick start not admitted", handled, err)
	}
	h.tick()
	d := h.draft("quick")
	if err := h.s.SetCreationError(ctx, d.ID, "input-collecting"); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.g.replies != 0 {
		t.Fatal("pending quick start published a status card")
	}
	if err := h.s.SetCreationError(ctx, d.ID, "target-membership"); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.g.replies != 1 || h.draft("quick").CardID == "" {
		t.Fatal("quick start hid the failure feedback")
	}
}
