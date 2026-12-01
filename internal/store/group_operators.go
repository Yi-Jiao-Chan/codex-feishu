package store

import (
	"context"
	"database/sql"

	"codex-feishu/internal/cards"
)

const groupOperatorSchema = `
CREATE TABLE IF NOT EXISTS group_operators (
 host_id TEXT NOT NULL REFERENCES deployment(host_id), app_id TEXT NOT NULL, chat_id TEXT NOT NULL,
 user_id TEXT NOT NULL, granted_by TEXT NOT NULL, granted_at_ms INTEGER NOT NULL CHECK(granted_at_ms>0),
 PRIMARY KEY(host_id,app_id,chat_id,user_id)
);
`

// GroupOperator grants task input in this chat only, including its topics.
func (s *Store) GroupOperator(ctx context.Context, host, app, chat, user string) (bool, error) {
	var allowed bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM group_operators
		WHERE host_id=? AND app_id=? AND chat_id=? AND user_id=?)`, host, app, chat, user).Scan(&allowed)
	return allowed, err
}

func grantGroupOperator(ctx context.Context, tx *sql.Tx, host, app, chat, user, owner string, nowMS int64) error {
	if chat == "" || !cards.ValidMentionID(user) || !cards.ValidMentionID(owner) || nowMS <= 0 {
		return ErrConflict
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO group_operators(host_id,app_id,chat_id,user_id,granted_by,granted_at_ms)
		VALUES(?,?,?,?,?,?) ON CONFLICT(host_id,app_id,chat_id,user_id) DO NOTHING`, host, app, chat, user, owner, nowMS)
	return err
}

// GroupQuickStartOperator checks a persisted quick start against its original
// group. Explicit creation and new or cross-chat targets require a global operator.
func (s *Store) GroupQuickStartOperator(ctx context.Context, d CreationDraft) (bool, error) {
	if !d.IsQuickStart() || d.SourceChatType != "group" || d.SourceChatID != d.TargetChatID ||
		d.ExistingTarget != d.FollowMode || (d.ExistingTarget != "group" && d.ExistingTarget != "topic") || d.WorkspaceMode != "local" {
		return false, nil
	}
	return s.GroupOperator(ctx, d.HostID, d.AppID, d.SourceChatID, d.CreatorID)
}
