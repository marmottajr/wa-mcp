// Package raw stores the RAW data (source of truth, §3.4): raw_events (zstd) and history sync blobs.
// No interpretation of the content happens here: message text is never read,
// so it can never trigger actions (anti prompt-injection requirement).
package raw

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/wa"
)

const ParserVersion = 1

type Store struct {
	DB          *sql.DB
	RawDir      string // /data/raw
	Newsletters bool   // archive.newsletters
	enc         *zstd.Encoder
}

func New(db *sql.DB, rawDir string, newsletters bool) (*Store, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, err
	}
	return &Store{DB: db, RawDir: rawDir, Newsletters: newsletters, enc: enc}, nil
}

// Excluded: status/stories NEVER enter the archive (owner decision); newsletters per config.
func (s *Store) Excluded(chatJID string) bool {
	if chatJID == "status@broadcast" {
		return true
	}
	if strings.HasSuffix(chatJID, "@newsletter") && !s.Newsletters {
		return true
	}
	return false
}

// naturalKey: dedupe key stable across redeliveries (kill -9 / library retry).
func naturalKey(ev wa.Event) string {
	switch ev.Kind {
	case wa.EvUndecryptable:
		return fmt.Sprintf("%s|%s|%s|%s", ev.Kind, ev.ChatJID, ev.SenderJID, ev.WAMessageID)
	case wa.EvMessage:
		// A group message can arrive as TWO events with the same id: the sender key distribution
		// (SKDM) and the content. Keying only on (chat, sender, id) made the second one be discarded as a
		// «redelivery» and the message was lost. The adapter appends a content marker (DedupeSuffix): redeliveries
		// of the same event are still deduplicated, events with different content and the same id are both stored
		// (ingestion merges by id).
		return fmt.Sprintf("%s|%s|%s|%s|%s", ev.Kind, ev.ChatJID, ev.SenderJID, ev.WAMessageID, ev.DedupeSuffix)
	}
	h := sha256.Sum256(ev.Payload)
	return fmt.Sprintf("%s|%s|%s", ev.Kind, ev.Subtype, hex.EncodeToString(h[:]))
}

// SaveEvent stores a data event. Returns (inserted, err). Idempotent.
func (s *Store) SaveEvent(ctx context.Context, ev wa.Event) (bool, error) {
	if s.Excluded(ev.ChatJID) {
		return false, nil
	}
	kind := string(ev.Kind)
	if ev.Kind == wa.EvOther && ev.Subtype != "" {
		kind = "other:" + strings.TrimPrefix(ev.Subtype, "*events.")
	}
	k := sha256.Sum256([]byte(naturalKey(ev)))
	var ets any
	if !ev.EventTS.IsZero() {
		ets = ev.EventTS.UnixMilli()
	}
	var procErr any
	if ev.Kind == wa.EvUndecryptable {
		procErr = "undecryptable"
	}
	r, err := execRetry(ctx, s.DB, `INSERT OR IGNORE INTO raw_events
		(kind, wa_message_id, chat_jid, sender_jid, event_ts, received_ts, payload, payload_format, payload_sha256, parser_version, process_error)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		kind, nullStr(ev.WAMessageID), nullStr(ev.ChatJID), nullStr(ev.SenderJID), ets, time.Now().UnixMilli(),
		s.enc.EncodeAll(ev.Payload, nil), ev.PayloadFormat+"+zstd", hex.EncodeToString(k[:]), ParserVersion, procErr)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

// SaveHistory persists the raw blob (zstd) BEFORE any processing and records the batch.
func (s *Store) SaveHistory(ctx context.Context, ev wa.Event) (bool, error) {
	sum := sha256.Sum256(ev.Payload)
	sha := hex.EncodeToString(sum[:])
	now := time.Now()
	rel := filepath.Join("history", now.UTC().Format("2006"), now.UTC().Format("01"), sha+".pb.zst")
	abs := filepath.Join(s.RawDir, rel)
	if _, err := os.Stat(abs); err != nil {
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			return false, err
		}
		tmp := abs + ".tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o440)
		if err != nil {
			return false, err
		}
		if _, err := f.Write(s.enc.EncodeAll(ev.Payload, nil)); err != nil {
			f.Close()
			return false, err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return false, err
		}
		f.Close()
		if err := os.Rename(tmp, abs); err != nil {
			return false, err
		}
	}
	r, err := execRetry(ctx, s.DB, `INSERT OR IGNORE INTO history_sync_batches
		(sync_type, chunk_order, progress, blob_path, blob_sha256, conversations, messages, received_ts) VALUES (?,?,?,?,?,?,?,?)`,
		ev.HistoryType, ev.HistoryChunk, ev.HistoryProgress, rel, sha, ev.HistoryConvs, ev.HistoryMsgs, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// execRetry: raw data must never be lost because the writer is busy (busy_timeout exhausted).
func execRetry(ctx context.Context, db *sql.DB, q string, args ...any) (sql.Result, error) {
	var err error
	for i := 0; i < 6; i++ {
		var r sql.Result
		r, err = db.ExecContext(ctx, q, args...)
		if err == nil || !(strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked")) {
			return r, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(i+1) * 500 * time.Millisecond):
		}
	}
	return nil, err
}
