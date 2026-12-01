// Package store journals remote writes before they leave this process.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	_ "modernc.org/sqlite"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

type Store struct{ DB *sql.DB }

func ID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func Open(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("database must be absolute")
	}
	// Check an existing schema before chmod, journal-mode changes or migrations.
	// M0 needs a reviewed adoption so formal discovery cannot discard its route
	// and replay old conversation cards into a newly created group.
	if err := checkOpenSchema(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	// Create restrictively before SQLite opens sidecars (umask also set by CLI).
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err = migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func checkOpenSchema(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errors.New("existing database unavailable")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	// Read live WAL rather than immutable=1's possibly stale main file. SQLite
	// may create reader sidecars; no rows, schema, mode or permissions change.
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return errors.New("existing database unavailable")
	}
	defer db.Close()
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return errors.New("existing database unavailable")
	}
	if version == 1 {
		return ErrLegacyAdoptionRequired
	}
	if version > SchemaVersion {
		return errors.New("database schema is newer than this binary")
	}
	return nil
}
func (s *Store) Close() error { return s.DB.Close() }

// Begin returns false for every replay, including requests whose response was lost.
func (s *Store) Begin(ctx context.Context, key, kind string) (bool, error) {
	r, err := s.DB.ExecContext(ctx, "INSERT OR IGNORE INTO m0_operations(key,kind,state,created_at) VALUES(?,?,'sending',?)", key, kind, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
func (s *Store) Finish(ctx context.Context, key, state, id string) error {
	r, err := s.DB.ExecContext(ctx, "UPDATE m0_operations SET state=?,remote_id=? WHERE key=?", state, id, key)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("operation journal missing")
	}
	return nil
}
func (s *Store) Operation(ctx context.Context, key string) (state, id string, err error) {
	err = s.DB.QueryRowContext(ctx, "SELECT state,remote_id FROM m0_operations WHERE key=?", key).Scan(&state, &id)
	return
}
func (s *Store) Bind(ctx context.Context, thread, chat string) error {
	_, err := s.DB.ExecContext(ctx, "INSERT INTO m0_bindings(thread_id,chat_id) VALUES(?,?) ON CONFLICT(thread_id) DO NOTHING", thread, chat)
	if err != nil {
		return err
	}
	var bound string
	err = s.DB.QueryRowContext(ctx, "SELECT chat_id FROM m0_bindings WHERE thread_id=?", thread).Scan(&bound)
	if err == nil && bound != chat {
		return errors.New("thread already bound elsewhere")
	}
	return err
}

type Receipt struct {
	ID, AppID, MessageID, ThreadID, ChatID, Body, ClientID, QueueID, State, CardID, ActionToken, ReplyMessageID string
	SourceRootID, SourceThreadID, SenderID                                                                      string
}

func (r Receipt) ReplyID() string {
	if r.ReplyMessageID != "" {
		return r.ReplyMessageID
	}
	return r.MessageID
}

func (s *Store) Claim(ctx context.Context, r Receipt) (Receipt, bool, error) {
	r.ID = ID()
	r.ClientID = "cfb-" + r.ID
	r.ActionToken = ID()
	r.State = "received"
	result, err := s.DB.ExecContext(ctx, "INSERT OR IGNORE INTO m0_receipts(id,app_id,message_id,thread_id,chat_id,body,client_id,state,action_token,sender_id) VALUES(?,?,?,?,?,?,?,?,?,?)", r.ID, r.AppID, r.MessageID, r.ThreadID, r.ChatID, r.Body, r.ClientID, r.State, r.ActionToken, r.SenderID)
	if err != nil {
		return r, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return r, false, err
	}
	return r, n == 1, nil
}
func (s *Store) SaveReceipt(ctx context.Context, r Receipt) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE m0_receipts SET queue_id=?,state=?,card_id=? WHERE id=?", r.QueueID, r.State, r.CardID, r.ID)
	return err
}
func (s *Store) ByToken(ctx context.Context, token string) (Receipt, error) {
	var r Receipt
	err := s.DB.QueryRowContext(ctx, "SELECT id,app_id,message_id,thread_id,chat_id,body,client_id,queue_id,state,card_id,action_token FROM m0_receipts WHERE action_token=?", token).Scan(&r.ID, &r.AppID, &r.MessageID, &r.ThreadID, &r.ChatID, &r.Body, &r.ClientID, &r.QueueID, &r.State, &r.CardID, &r.ActionToken)
	return r, err
}
func (s *Store) Receipts(ctx context.Context, thread string) ([]Receipt, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT id,app_id,message_id,thread_id,chat_id,body,client_id,queue_id,state,card_id,action_token FROM m0_receipts WHERE thread_id=?", thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Receipt
	for rows.Next() {
		var r Receipt
		if err = rows.Scan(&r.ID, &r.AppID, &r.MessageID, &r.ThreadID, &r.ChatID, &r.Body, &r.ClientID, &r.QueueID, &r.State, &r.CardID, &r.ActionToken); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
