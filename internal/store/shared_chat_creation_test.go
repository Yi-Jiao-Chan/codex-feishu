package store

import (
	"context"
	"testing"
)

func TestQuickStartSourceStaysWithItsFirstAdmission(t *testing.T) {
	ctx := context.Background()
	s, _, group, _ := submissionStore(t)
	for _, first := range []string{"creation", "group"} {
		t.Run(first, func(t *testing.T) {
			in := Receipt{AppID: group.AppID, ThreadID: group.ThreadID, ChatID: "chat", MessageID: first, Body: "original question"}
			draft := CreationDraft{
				HostID: group.HostID, AppID: group.AppID, SourceMessageID: first, CreatorID: "owner",
				SourceChatID: "chat", SourceChatType: "group", SourceRootID: "root-" + first, SourceThreadID: "platform-" + first,
				Body: in.Body, Directory: "/project", ExistingTarget: "topic", FollowMode: "topic", TargetChatID: "chat",
				CreatedAtMS: 100, ExpiresAtMS: 200, WorkspaceMode: "local",
			}
			start := func() {
				t.Helper()
				if err := s.ReceiveQuickStart(ctx, draft, CreationIntent{OwnerID: "owner"}, "ready"); err != nil {
					t.Fatal(err)
				}
			}
			if first == "creation" {
				start()
				if _, fresh, err := s.ReceiveSubmissionInput(ctx, group, in); err != nil || fresh {
					t.Fatal("replay from a pending topic creation entered the group session", fresh, err)
				}
				attachment := AttachmentInput{Scope: group, ChatID: in.ChatID, SenderID: draft.CreatorID, MessageID: in.MessageID, Body: in.Body,
					Parts: []AttachmentPart{{Kind: "file", ResourceKey: "synthetic-file", Name: "note.txt"}}}
				if _, fresh, err := s.ReceiveAttachmentInput(ctx, attachment, 4, 2); err != nil || fresh {
					t.Fatal("replayed resource submission entered the group session", fresh, err)
				}
				return
			}
			if _, fresh, err := s.ReceiveSubmissionInput(ctx, group, in); err != nil || !fresh {
				t.Fatal("group fixture did not admit the input", fresh, err)
			}
			start()
			if exists, err := s.HasCreationSource(ctx, group.HostID, group.AppID, in.MessageID); err != nil || exists {
				t.Fatal("already-admitted group input was used to start a topic session", exists, err)
			}
		})
	}
}
