package codexdesktop

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const schema = `
PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS bindings (origin TEXT PRIMARY KEY,thread TEXT NOT NULL,revision INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS binding_threads (origin TEXT NOT NULL,thread TEXT NOT NULL,PRIMARY KEY(origin,thread));
INSERT OR IGNORE INTO binding_threads SELECT origin,thread FROM bindings;
CREATE TABLE IF NOT EXISTS fallbacks (origin TEXT PRIMARY KEY,thread TEXT NOT NULL UNIQUE,FOREIGN KEY(origin,thread) REFERENCES binding_threads(origin,thread) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS inbox (app TEXT,tenant TEXT,message TEXT,source TEXT NOT NULL,key TEXT NOT NULL,platform TEXT NOT NULL,body TEXT NOT NULL,state TEXT NOT NULL,bound_thread TEXT NOT NULL DEFAULT '',bound_revision INTEGER NOT NULL DEFAULT 0,after_binding TEXT NOT NULL DEFAULT '',PRIMARY KEY(app,tenant,message));
CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY,origin TEXT NOT NULL,source TEXT NOT NULL,platform TEXT NOT NULL,thread TEXT NOT NULL,revision INTEGER NOT NULL,prompt TEXT NOT NULL,client_message TEXT NOT NULL UNIQUE,turn TEXT NOT NULL DEFAULT '',state TEXT NOT NULL,owner TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS outbox (id TEXT PRIMARY KEY,job TEXT NOT NULL,kind TEXT NOT NULL,source TEXT NOT NULL,platform TEXT NOT NULL,body TEXT NOT NULL,state TEXT NOT NULL DEFAULT 'ready',message TEXT NOT NULL DEFAULT '',first_attempt INTEGER NOT NULL DEFAULT 0,next_attempt INTEGER NOT NULL DEFAULT 0,UNIQUE(job,kind));
`

// Jobs from the Desktop IPC transport continue on the queue transport. Their
// client message IDs already identify the Desktop turn, so nothing is resent.
// After a message enters Codex's queue, Codex orders the conversation; only
// one message per conversation can be between "submitting" and "queued".
// Creations sent before send times were recorded get a full ten minutes to be
// found from now.
const transportMigration = `
UPDATE jobs SET state='queued',owner='' WHERE state='claimed';
UPDATE jobs SET state='submit_unknown' WHERE state IN ('dispatch','uncertain');
UPDATE jobs SET state='running' WHERE state='waiting';
UPDATE jobs SET submitted=CAST(strftime('%s','now') AS INTEGER) WHERE submitted=0 AND state IN ('create_sending','create_verifying','create_uncertain');
DROP INDEX IF EXISTS active_thread;
CREATE UNIQUE INDEX IF NOT EXISTS submitting_thread ON jobs(thread) WHERE state IN ('submitting','submit_unknown');
`

const currentBinding = `SELECT b.thread,b.revision,COALESCE(f.handoff_from,'') FROM bindings b
LEFT JOIN fallbacks f ON f.origin=b.origin AND f.thread=b.thread WHERE b.origin=?`

type store struct{ db *sql.DB }
type job struct {
	Delegation                                                                      string // Optional private dispatch being followed, never a submission target.
	ID, Origin, Source, Platform, Thread, Prompt, ClientMessage, Turn, State, Error string
	Revision                                                                        int
	Submitted                                                                       int64
}

func openStore(path string) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	s, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := s.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || !s.Mode().IsRegular() || s.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("unsafe-state-file")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	for _, column := range []struct{ table, name, definition string }{{"fallbacks", "handoff_from", "TEXT NOT NULL DEFAULT ''"}, {"inbox", "handoff_from", "TEXT NOT NULL DEFAULT ''"}, {"inbox", "media", "TEXT NOT NULL DEFAULT '[]'"}, {"jobs", "media", "TEXT NOT NULL DEFAULT '[]'"}, {"jobs", "creation_seen", "TEXT NOT NULL DEFAULT ''"}, {"jobs", "submitted", "INTEGER NOT NULL DEFAULT 0"}, {"jobs", "delegation", "TEXT NOT NULL DEFAULT ''"}} {
		table := column.table
		rows, e := db.Query("PRAGMA table_info(" + table + ")")
		if e != nil {
			db.Close()
			return nil, e
		}
		found := false
		for rows.Next() {
			var cid, nn, pk int
			var name, typ string
			var def any
			if e = rows.Scan(&cid, &name, &typ, &nn, &def, &pk); e != nil {
				break
			}
			if name == column.name {
				found = true
			}
		}
		rows.Close()
		if e != nil {
			db.Close()
			return nil, e
		}
		if !found {
			if _, e = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column.name + " " + column.definition); e != nil {
				db.Close()
				return nil, e
			}
		}
	}
	if _, err = db.Exec(transportMigration); err != nil {
		db.Close()
		return nil, err
	}
	// Retire old progress notifications when upgrading; history remains intact.
	if _, err = db.Exec(`UPDATE outbox SET state='skipped' WHERE kind IN ('accepted','running') AND state='ready'`); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db}, nil
}
func originKey(o core.ConversationOrigin) string {
	b, _ := json.Marshal([]string{o.AppID, o.Tenant, o.ChatID, o.Actor})
	return string(b)
}
func marshal(v any) string { b, _ := json.Marshal(v); return string(b) }
func (s *store) bind(key, thread string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = bindTx(tx, key, thread); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *store) ingest(p core.Platform, msg *core.Message) error {
	o := *msg.ConversationOrigin
	source := marshal(o)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing, body, key, state, media string
	err = tx.QueryRow(`SELECT source,body,key,state,media FROM inbox WHERE app=? AND tenant=? AND message=?`, o.AppID, o.Tenant, o.MessageID).Scan(&existing, &body, &key, &state, &media)
	if err == nil {
		// A pairing message may be redelivered after the temporary SDK listener
		// exits. Its identity is a tombstone: the code must never become a prompt.
		if state == "paired" && existing == source && key == originKey(o) {
			return nil
		}
		if existing != source || body != msg.Content || key != originKey(o) || !sameMediaReferences(media, marshalMedia(msg.Media)) {
			return fmt.Errorf("duplicate-message-conflict")
		}
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	var boundThread, handoffFrom string
	var boundRevision int
	err = tx.QueryRow(currentBinding, originKey(o)).Scan(&boundThread, &boundRevision, &handoffFrom)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	// A quickly following message observes an earlier queued binding command,
	// while unrelated later Web switches cannot retarget an accepted message.
	rows, err := tx.Query(`SELECT message,body,state FROM inbox WHERE app=? AND tenant=? AND key=? AND state IN ('ready','creating') ORDER BY rowid`, o.AppID, o.Tenant, originKey(o))
	if err != nil {
		return err
	}
	afterBinding := ""
	for rows.Next() {
		var id, body, previousState string
		if err = rows.Scan(&id, &body, &previousState); err != nil {
			rows.Close()
			return err
		}
		fields := strings.Fields(body)
		if len(fields) > 0 && (strings.EqualFold(fields[0], "/bind") || strings.EqualFold(fields[0], "/switch") || strings.EqualFold(fields[0], "/fallback")) {
			afterBinding = id
		}
		if boundThread == "" && !strings.HasPrefix(strings.TrimSpace(msg.Content), "/") && (previousState == "creating" || !strings.HasPrefix(strings.TrimSpace(body), "/")) {
			afterBinding = id
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO inbox(app,tenant,message,source,key,platform,body,state,bound_thread,bound_revision,after_binding,media,handoff_from) VALUES(?,?,?,?,?,?,?,'ready',?,?,?,?,?)`, o.AppID, o.Tenant, o.MessageID, source, originKey(o), p.Name(), msg.Content, boundThread, boundRevision, afterBinding, marshalMedia(msg.Media), handoffFrom)
	if err != nil {
		return err
	}
	if _, ok := p.(core.ConversationReactor); ok {
		if err = s.output(tx, "ingress:"+o.AppID+":"+o.Tenant+":"+o.MessageID, "reaction", source, p.Name(), "MUSCLE"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func scanJob(row interface{ Scan(...any) error }) (job, error) {
	var j job
	err := row.Scan(&j.ID, &j.Origin, &j.Source, &j.Platform, &j.Thread, &j.Revision, &j.Prompt, &j.ClientMessage, &j.Turn, &j.State, &j.Error, &j.Submitted, &j.Delegation)
	return j, err
}

const jobCols = `id,origin,source,platform,thread,revision,prompt,client_message,turn,state,error,submitted,delegation`

// claim takes the oldest message of a conversation for submission. Messages of
// one conversation enter Codex's queue in the order Brodge received them.
func (s *store) claim(skip map[string]bool) (job, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return job{}, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT ` + jobCols + ` FROM jobs j WHERE state='queued' AND NOT EXISTS(SELECT 1 FROM jobs prior WHERE prior.thread=j.thread AND (prior.state IN ('submitting','submit_unknown') OR (prior.state='queued' AND prior.rowid<j.rowid))) ORDER BY rowid`)
	if err != nil {
		return job{}, err
	}
	var j job
	found := false
	for rows.Next() && !found {
		if j, err = scanJob(rows); err != nil {
			rows.Close()
			return j, err
		}
		found = !skip[j.ID]
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return j, err
	}
	if !found {
		return j, sql.ErrNoRows
	}
	j.Submitted = time.Now().Unix()
	result, err := tx.Exec(`UPDATE jobs SET state='submitting',submitted=?,error='' WHERE id=? AND state='queued'`, j.Submitted, j.ID)
	if err != nil {
		return j, err
	}
	n, _ := result.RowsAffected()
	if n != 1 {
		return j, fmt.Errorf("claim-lost")
	}
	j.State = "submitting"
	return j, tx.Commit()
}
func (s *store) recover() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Brodge stopped while preparing a draft, before any key was sent.
	rows, err := tx.Query(`SELECT ` + jobCols + ` FROM jobs WHERE state='create_preparing'`)
	if err != nil {
		return err
	}
	var interrupted []job
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			rows.Close()
			return e
		}
		interrupted = append(interrupted, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, j := range interrupted {
		if err = s.output(tx, j.ID, noticeCreationFailed, j.Source, j.Platform, "Brodge 在准备新建会话时停止了，这条消息没有发出。请在 Brodge 点重试创建。"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`UPDATE jobs SET state='submit_unknown' WHERE state='submitting'; UPDATE jobs SET state='create_failed',error='interrupted-before-send' WHERE state='create_preparing'; UPDATE jobs SET state='create_verifying',error='creation-send-outcome-unknown' WHERE state='create_sending'; UPDATE outbox SET state='uncertain' WHERE state='sending'`); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *store) output(tx *sql.Tx, id, kind, source, platform, text string) error {
	parts := renderedReplyParts(text)
	for part, body := range parts {
		partKind := kind
		if len(parts) > 1 {
			partKind = fmt.Sprintf("%s:part:%d", kind, part)
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO outbox(id,job,kind,source,platform,body) VALUES(?,?,?,?,?,?)`, uuid.NewString(), id, partKind, source, platform, body); err != nil {
			return err
		}
	}
	return nil
}
func (s *store) notice(j job, kind, text string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.output(tx, j.ID, kind, j.Source, j.Platform, text); err != nil {
		return err
	}
	return tx.Commit()
}

var errPrivateFallback = errors.New("这个备用会话已专用于其他聊天")

func linkThread(tx *sql.Tx, key, thread string) error {
	var reserved bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM fallbacks WHERE thread=? AND origin<>?)`, thread, key).Scan(&reserved); err != nil {
		return err
	}
	if reserved {
		return errPrivateFallback
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO binding_threads(origin,thread) VALUES(?,?)`, key, thread)
	return err
}

func bindTx(tx *sql.Tx, key, thread string) error {
	if err := linkThread(tx, key, thread); err != nil {
		return err
	}
	// Remember where this entry came from when switching to standby. Repeating
	// a switch to the same thread preserves the original handoff.
	if _, err := tx.Exec(`UPDATE fallbacks SET handoff_from=COALESCE((SELECT thread FROM bindings WHERE origin=fallbacks.origin),'')
WHERE origin=? AND thread=? AND thread IS NOT (SELECT thread FROM bindings WHERE origin=fallbacks.origin)`, key, thread); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO bindings VALUES(?,?,1) ON CONFLICT(origin) DO UPDATE SET thread=excluded.thread,revision=revision+1`, key, thread)
	return err
}
func (s *store) linked(key, thread string) bool {
	var n int
	return s.db.QueryRow(`SELECT count(*) FROM binding_threads WHERE origin=? AND thread=?`, key, thread).Scan(&n) == nil && n == 1
}

func marshalMedia(media []core.ConversationMedia) string {
	if len(media) == 0 {
		return "[]"
	}
	return marshal(media)
}
