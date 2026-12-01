package store

import (
	"context"
	"database/sql"
	"errors"
)

const SharedChatCreationSchema = `
DROP TRIGGER IF EXISTS bindings_no_mixed_insert;
DROP TRIGGER IF EXISTS bindings_no_mixed_update;
CREATE TABLE IF NOT EXISTS creation_target_claims (
 host_id TEXT NOT NULL, chat_id TEXT NOT NULL, root_message_id TEXT NOT NULL,
 draft_id TEXT NOT NULL UNIQUE REFERENCES creation_drafts(draft_id),
 PRIMARY KEY(host_id,chat_id,root_message_id)
);
CREATE INDEX IF NOT EXISTS creation_quick_waiting ON creation_drafts(host_id,app_id,source_chat_id,created_at_ms)
 WHERE view='quick-wait' AND state='creating';
CREATE TABLE IF NOT EXISTS input_source_topics (
 receipt_id TEXT PRIMARY KEY REFERENCES m0_receipts(id) ON DELETE CASCADE,
 root_message_id TEXT NOT NULL CHECK(root_message_id<>''),
 platform_thread_id TEXT NOT NULL CHECK(platform_thread_id<>'')
);
`

func (d CreationDraft) IsQuickStart() bool {
	return d.View == "quick-start" || d.View == "quick-wait"
}

var ErrCreationTargetClaimed = errors.New("this group or topic already has a session or a pending creation")

func claimExistingCreationTarget(ctx context.Context, tx *sql.Tx, d CreationDraft, i *CreationIntent) error {
	if d.SourceChatType != "group" || d.TargetChatID != d.SourceChatID || d.FollowMode != d.ExistingTarget {
		return ErrConflict
	}
	var root string
	switch d.ExistingTarget {
	case "group":
		i.RootMessageID = d.SourceMessageID // First input is already in the destination chat.
	case "topic":
		root = d.SourceRootID
		if root == "" || d.SourceThreadID == "" {
			return ErrConflict
		}
		i.RootMessageID, i.PlatformThreadID = root, d.SourceThreadID
	default:
		return ErrConflict
	}
	n, err := tx.ExecContext(ctx, `INSERT INTO creation_target_claims(host_id,chat_id,root_message_id,draft_id)
	 SELECT ?,?,?,? WHERE NOT EXISTS(
	  SELECT 1 FROM bindings WHERE host_id=? AND chat_id=? AND follow_mode=?
	   AND (?='' OR root_message_id=? OR platform_thread_id=?)
	 ) ON CONFLICT(host_id,chat_id,root_message_id) DO NOTHING`,
		d.HostID, d.SourceChatID, root, d.ID, d.HostID, d.SourceChatID, d.ExistingTarget, root, root, d.SourceThreadID)
	if err != nil {
		return err
	}
	if affected, _ := n.RowsAffected(); affected != 1 {
		return ErrCreationTargetClaimed
	}
	i.ChatID = d.SourceChatID
	return nil
}

const creationSourceExists = `EXISTS(SELECT 1 FROM creation_drafts WHERE host_id=? AND app_id=? AND source_message_id=?)`

func (s *Store) HasCreationSource(ctx context.Context, host, app, message string) (bool, error) {
	var exists bool
	err := s.DB.QueryRowContext(ctx, "SELECT "+creationSourceExists, host, app, message).Scan(&exists)
	return exists, err
}

// ReceiveQuickStart commits the first intent in the same transaction as its
// input. Other messages arriving before binding are retained as follow-ups.
func (s *Store) ReceiveQuickStart(ctx context.Context, d CreationDraft, i CreationIntent, emptyTopicPrompt string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var received bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM m0_receipts WHERE app_id=? AND message_id=?)
	 OR EXISTS(SELECT 1 FROM command_replies WHERE app_id=? AND message_id=?)`, d.AppID, d.SourceMessageID, d.AppID, d.SourceMessageID).Scan(&received)
	if err != nil || received {
		return err
	}
	d, fresh, err := receiveCreationDraft(ctx, tx, d)
	if err != nil || !fresh {
		return err
	}
	if d.WorkspaceMode != "local" || (d.ExistingTarget != "group" && d.ExistingTarget != "topic") {
		return ErrConflict
	}
	followupState := "creating"
	if d.ExistingTarget == "topic" && d.Body == "" {
		// Only the command that wins the claim needs the startup input.
		d.Body, followupState = emptyTopicPrompt, "created"
	}
	_, _, err = claimCreationIntentTx(ctx, tx, d, i, d.CreatedAtMS)
	switch {
	case errors.Is(err, ErrCreationTargetClaimed):
		_, err = tx.ExecContext(ctx, `UPDATE creation_drafts SET state=?,view='quick-wait' WHERE draft_id=?`, followupState, d.ID)
	case err == nil:
		_, err = tx.ExecContext(ctx, `UPDATE creation_drafts SET view='quick-start' WHERE draft_id=?`, d.ID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

const quickStartBindingMatch = `b.host_id=d.host_id AND b.chat_id=d.source_chat_id AND b.follow_mode=d.existing_target
 AND (b.follow_mode='group' OR (b.root_message_id=d.source_root_id AND (b.platform_thread_id='' OR b.platform_thread_id=d.source_thread_id)))`

// A follow-up can be admitted only after its session's first queue write is
// confirmed. The draft remains pending across daemon and bridge restarts.
func (s *Store) QuickStartFollowers(ctx context.Context, host, app string) ([]CreationDraft, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+creationDraftColumns+` FROM creation_drafts d
	 WHERE d.host_id=? AND d.app_id=? AND d.view='quick-wait' AND d.state='creating'
	 AND EXISTS(SELECT 1 FROM bindings b LEFT JOIN creation_workflows w ON w.intent_id=b.intent_id
	   WHERE `+quickStartBindingMatch+`
	   AND b.repair_required=0 AND (w.intent_id IS NULL OR w.state='confirmed'))
	 ORDER BY d.created_at_ms,d.rowid LIMIT 64`, host, app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CreationDraft
	for rows.Next() {
		d, err := scanCreationDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) MaterializeQuickStartFollower(ctx context.Context, d CreationDraft) (string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var thread string
	err = tx.QueryRowContext(ctx, `SELECT b.thread_id FROM creation_drafts d JOIN bindings b ON `+quickStartBindingMatch+`
	 LEFT JOIN creation_workflows w ON w.intent_id=b.intent_id
	 WHERE d.draft_id=? AND d.host_id=? AND d.app_id=? AND d.view='quick-wait' AND d.state='creating'
	 AND b.repair_required=0 AND (w.intent_id IS NULL OR w.state='confirmed')`, d.ID, d.HostID, d.AppID).Scan(&thread)
	if err != nil {
		return "", err
	}
	scope := SubmissionScope{HostID: d.HostID, AppID: d.AppID, ThreadID: thread}
	chat, err := submissionBinding(ctx, tx, scope)
	if err != nil {
		return "", err
	}
	var seen int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM m0_receipts WHERE app_id=? AND message_id=?`, d.AppID, d.SourceMessageID).Scan(&seen); err != nil {
		return "", err
	}
	if seen == 0 {
		state := "received"
		if len(d.Attachments) > 0 {
			state = "collecting"
		}
		r, _, err := claimInputTx(ctx, tx, scope, chat, d.SourceMessageID, d.Body, state, d.CreatorID)
		if err != nil {
			return "", err
		}
		if d.ExistingTarget == "group" {
			if err := recordInputSourceTopicTx(ctx, tx, r.ID, d.SourceRootID, d.SourceThreadID); err != nil {
				return "", err
			}
		}
		if err := stageWorktreeRestoreGrantTx(ctx, tx, scope, r.ID); err != nil {
			return "", err
		}
		if err := stageInputContinueTx(ctx, tx, scope, r); err != nil {
			return "", err
		}
		if len(d.Attachments) > 0 {
			if err := sealCreationAttachmentsTx(ctx, tx, d, r, d.SourceMessageID, d.CreatedAtMS, scope); err != nil {
				return "", err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE creation_drafts SET state='created',body='',attachments_json='[]' WHERE draft_id=?`, d.ID); err != nil {
		return "", err
	}
	return thread, tx.Commit()
}

func recordInputSourceTopicTx(ctx context.Context, tx *sql.Tx, receipt, root, platformThread string) error {
	if root == "" || platformThread == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO input_source_topics(receipt_id,root_message_id,platform_thread_id) VALUES(?,?,?)`, receipt, root, platformThread)
	return err
}

func (s *Store) InputSourceTopic(ctx context.Context, host, thread, parent string) (string, string, error) {
	return inputSourceTopic(ctx, s.DB, host, thread, parent)
}

func (s *Store) IsSharedGroupCreation(ctx context.Context, b Binding) (bool, error) {
	var found bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM creation_target_claims c
	 JOIN creation_workflows w ON w.draft_id=c.draft_id
	 WHERE c.host_id=? AND c.chat_id=? AND c.root_message_id='' AND w.intent_id=?)`, b.HostID, b.ChatID, b.IntentID).Scan(&found)
	return found, err
}

func inputSourceTopic(ctx context.Context, q submissionQuerier, host, thread, parent string) (root, platformThread string, err error) {
	err = q.QueryRowContext(ctx, `SELECT t.root_message_id,t.platform_thread_id FROM input_source_topics t
	 JOIN m0_receipts r ON r.id=t.receipt_id JOIN deployment d ON d.app_id=r.app_id
	 WHERE d.host_id=? AND r.thread_id=? AND r.message_id=?`, host, thread, parent).Scan(&root, &platformThread)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}
