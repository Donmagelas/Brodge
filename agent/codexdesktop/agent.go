package codexdesktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type Agent struct {
	mu            sync.Mutex
	store         *store
	dataDir       string
	i18n          *core.I18n
	allowed       []string
	codex         *codexServer
	poll          time.Duration
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	platforms     map[string]core.Platform
	lock          *os.File
	started       bool
	wakeThread    func(context.Context, string) error
	watch         watchState
	prepareNew    func(context.Context, string) (desktopDraft, error)
	creationMu    sync.Mutex
	creationIndex func(context.Context) ([]string, error)
	metadataRoot  string
	metadataMu    sync.Mutex
	queryPreviews map[string]queryPreview
}

var _ core.Agent = (*Agent)(nil)
var _ core.BoundConversationAgent = (*Agent)(nil)

func init() {
	core.RegisterAgent("codex-desktop", func(opts map[string]any) (core.Agent, error) { return New(opts) })
}

// New accepts the old protocol, socket and native_answers options so existing
// configurations still start; the queue transport does not use them.
func New(opts map[string]any) (*Agent, error) {
	var allowed []string
	switch v := opts["allowed_threads"].(type) {
	case []string:
		allowed = append([]string(nil), v...)
	case []any:
		for _, s := range v {
			allowed = append(allowed, str(s))
		}
	case nil:
	default:
		return nil, fmt.Errorf("codex-desktop: invalid allowed_threads")
	}

	for i, s := range allowed {
		t, err := parseThread(s)
		if err != nil {
			return nil, err
		}
		allowed[i] = t
	}
	data := str(opts["state_dir"])
	if data == "" {
		data = filepath.Join(str(opts["cc_data_dir"]), "desktop", str(opts["cc_project"]))
	}
	if !filepath.IsAbs(data) {
		return nil, fmt.Errorf("state-dir-required")
	}
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, err
	}
	dirInfo, err := os.Lstat(data)
	if err != nil {
		return nil, err
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || !dirInfo.IsDir() || dirStat.Uid != uint32(os.Getuid()) || dirInfo.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("unsafe-state-directory")
	}
	lock, err := os.OpenFile(filepath.Join(data, "service.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	lockInfo, err := lock.Stat()
	if err != nil {
		lock.Close()
		return nil, err
	}
	lockStat, ok := lockInfo.Sys().(*syscall.Stat_t)
	if !ok || !lockInfo.Mode().IsRegular() || lockStat.Uid != uint32(os.Getuid()) || lockInfo.Mode().Perm()&0077 != 0 {
		lock.Close()
		return nil, fmt.Errorf("unsafe-state-lock")
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		return nil, fmt.Errorf("desktop bridge already running for this state directory")
	}
	s, err := openStore(filepath.Join(data, "bridge.sqlite"))
	if err != nil {
		lock.Close()
		return nil, err
	}
	a := &Agent{store: s, dataDir: data, i18n: core.NewI18n(core.NormalizeLanguageString(str(opts["language"]))), allowed: allowed, codex: newCodexServer(str(opts["codex"])), poll: 2 * time.Second, platforms: map[string]core.Platform{}, lock: lock, wakeThread: wakeDesktopThread, watch: newWatchState()}
	a.prepareNew = prepareDesktopDraft
	a.creationIndex = desktopThreadIndex
	a.metadataRoot, _ = desktopStateRoot()
	a.queryPreviews = make(map[string]queryPreview)
	return a, nil
}
func (a *Agent) Name() string { return "codex-desktop" }

func str(v any) string { s, _ := v.(string); return s }

// wakeDesktopThread asks the installed Desktop to run a conversation's queued
// messages. Desktop loads the conversation in the background without showing
// or activating it, and starts if it is not running. The link carries no
// message, so it can never submit or repeat a turn.
func wakeDesktopThread(ctx context.Context, thread string) error {
	thread, err := parseThread(thread)
	if err != nil {
		return err
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("desktop-wake-requires-macos")
	}
	return exec.CommandContext(ctx, "/usr/bin/open", "-g", "-b", "com.openai.codex", "codex://threads/wake/"+thread).Run()
}

func (a *Agent) permitted(thread string) bool {
	for _, t := range a.allowed {
		if t == thread {
			return true
		}
	}
	var n int
	return a.store.db.QueryRow(`SELECT count(*) FROM binding_threads WHERE thread=?`, thread).Scan(&n) == nil && n > 0
}
func (a *Agent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	out := make([]core.AgentSessionInfo, 0, len(a.allowed))
	for _, id := range a.allowed {
		out = append(out, core.AgentSessionInfo{ID: id, Summary: "Authorized Desktop conversation"})
	}
	return out, nil
}
func (a *Agent) Stop() error {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	a.wg.Wait()
	a.codex.Close()
	err := a.store.db.Close()
	unlockErr := syscall.Flock(int(a.lock.Fd()), syscall.LOCK_UN)
	closeErr := a.lock.Close()
	return errors.Join(err, unlockErr, closeErr)
}
func (a *Agent) ResumeConversations(ctx context.Context, platforms []core.Platform) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range platforms {
		a.platforms[p.Name()] = p
	}
	if a.started {
		return nil
	}
	if err := a.store.recover(); err != nil {
		return fmt.Errorf("desktop recovery: %w", err)
	}
	a.started = true
	a.ctx, a.cancel = context.WithCancel(ctx)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ticker := time.NewTicker(a.poll)
		defer ticker.Stop()
		var nextCleanup time.Time
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				if now := time.Now(); !now.Before(nextCleanup) {
					nextCleanup = now.Add(time.Hour)
					if removed, err := a.cleanMedia(now); err != nil {
						slog.Warn("desktop media cleanup skipped", "error", err)
					} else if removed > 0 {
						slog.Info("desktop orphan media removed", "count", removed)
					}
				}
				if err := a.step(a.ctx); err != nil {
					slog.Warn("desktop bridge worker", "error", err)
				}
			}
		}
	}()
	return nil
}
func (a *Agent) HandleConversation(ctx context.Context, p core.Platform, msg *core.Message) error {
	if msg.ConversationOrigin == nil || msg.IsPermissionResponse || msg.Recalled {
		return fmt.Errorf("verified conversation origin required")
	}
	sender, ok := p.(core.DurableConversationPlatform)
	if !ok || !sender.AcceptConversationOrigin(*msg.ConversationOrigin) {
		return fmt.Errorf("platform lacks durable reply capability")
	}
	if len(msg.Images) > 0 || len(msg.Files) > 0 || msg.Audio != nil || msg.ModeOverride != "" || len(msg.Content) > 24000 {
		msgCopy := *msg
		msgCopy.Content = "/unsupported-attachment"
		msg = &msgCopy
	}
	for _, m := range msg.Media {
		if m.Path != "" || m.SHA256 != "" || m.MessageID != "" {
			return fmt.Errorf("remote resource reference required")
		}
	}
	a.mu.Lock()
	a.platforms[p.Name()] = p
	a.mu.Unlock()
	return a.store.ingest(p, msg)
}
func (a *Agent) BindConversation(ctx context.Context, key, thread string) error {
	thread, err := a.checkedBinding(ctx, key, thread)
	if err != nil {
		return err
	}
	return a.store.bind(key, thread)
}

func (a *Agent) checkedBinding(ctx context.Context, key, thread string) (string, error) {
	thread, err := parseThread(thread)
	if err != nil {
		return "", err
	}
	var known int
	if err = a.store.db.QueryRow(`SELECT count(*) FROM inbox WHERE key=?`, key).Scan(&known); err != nil {
		return "", err
	}
	if known == 0 {
		return "", fmt.Errorf("入口尚未认证，请先完成飞书私聊配对，或在群内 @ 机器人发送 /bind 会话链接")
	}
	if err = a.codex.checkThread(ctx, thread); err != nil {
		return "", fmt.Errorf("无法读取这个 Desktop 会话：%w", err)
	}
	return thread, nil
}

func (a *Agent) SetConversationFallback(ctx context.Context, key, thread string) error {
	thread, err := a.checkedBinding(ctx, key, thread)
	if err != nil {
		return err
	}
	if _, err = a.codex.queued(ctx, thread); err != nil {
		return fmt.Errorf("备用会话队列不可用：%w", err)
	}
	tx, err := a.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var shared bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM binding_threads WHERE thread=?1 AND origin<>?2)
OR EXISTS(SELECT 1 FROM jobs WHERE thread=?1 AND origin<>?2)`, thread, key).Scan(&shared); err != nil {
		return err
	}
	if shared {
		return fmt.Errorf("该会话与其他聊天共用或保留了其他聊天的任务，请选择独立的备用会话")
	}
	if err = linkThread(tx, key, thread); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO fallbacks(origin,thread) VALUES(?,?) ON CONFLICT(origin) DO UPDATE SET thread=excluded.thread,handoff_from='' WHERE fallbacks.thread<>excluded.thread`, key, thread); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Agent) UnbindConversation(ctx context.Context, key, thread string) error {
	thread, err := parseThread(thread)
	if err != nil || key == "" {
		return fmt.Errorf("请选择要解除的会话绑定")
	}
	tx, err := a.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM bindings WHERE origin=? AND thread=?`, key, thread); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM binding_threads WHERE origin=? AND thread=?`, key, thread); err != nil {
		return err
	}
	return tx.Commit()
}

// BindPairedConversation records an already verified private pairing message and
// binds it without treating the pairing code as a prompt or sending a reply.
func (a *Agent) BindPairedConversation(ctx context.Context, p core.Platform, origin core.ConversationOrigin, thread string) error {
	sender, ok := p.(core.DurableConversationPlatform)
	if !ok || !sender.AcceptConversationOrigin(origin) || origin.ChatType != "p2p" || origin.Actor == "" || origin.ChatID == "" || origin.MessageID == "" {
		return fmt.Errorf("verified private pairing origin required")
	}
	a.mu.Lock()
	a.platforms[p.Name()] = p
	a.mu.Unlock()
	var err error
	if thread != "" {
		thread, err = parseThread(thread)
		if err != nil || !a.permitted(thread) {
			return fmt.Errorf("thread not in allowed_threads")
		}
	}
	var recordedSource, recordedState string
	e := a.store.db.QueryRow(`SELECT source,state FROM inbox WHERE app=? AND tenant=? AND message=?`, origin.AppID, origin.Tenant, origin.MessageID).Scan(&recordedSource, &recordedState)
	if e == nil {
		if recordedSource != marshal(origin) || recordedState != "paired" {
			return fmt.Errorf("pairing-message-conflict")
		}
		return nil
	}
	if e != sql.ErrNoRows {
		return e
	}
	if thread != "" {
		if err = a.codex.checkThread(ctx, thread); err != nil {
			return fmt.Errorf("无法读取这个 Desktop 会话：%w", err)
		}
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key, source := originKey(origin), marshal(origin)
	var existing, body, state string
	err = tx.QueryRow(`SELECT source,body,state FROM inbox WHERE app=? AND tenant=? AND message=?`, origin.AppID, origin.Tenant, origin.MessageID).Scan(&existing, &body, &state)
	if err == nil {
		if existing != source || body != "" || state != "paired" {
			return fmt.Errorf("pairing-message-conflict")
		}
	} else if err == sql.ErrNoRows {
		_, err = tx.Exec(`INSERT INTO inbox(app,tenant,message,source,key,platform,body,state) VALUES(?,?,?,?,?,?,'','paired')`, origin.AppID, origin.Tenant, origin.MessageID, source, key, p.Name())
		if err != nil {
			return err
		}
	} else {
		return err
	}
	if thread == "" {
		return tx.Commit()
	}
	var existingThread string
	err = tx.QueryRow(`SELECT thread FROM bindings WHERE origin=?`, key).Scan(&existingThread)
	if err == nil && existingThread != thread {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err = linkThread(tx, key, thread); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO bindings VALUES(?,?,1) ON CONFLICT(origin) DO NOTHING`, key, thread); err != nil {
		return err
	}
	return tx.Commit()
}
func (a *Agent) ConversationState() any {
	out := map[string]any{"allowed_threads": a.allowed, "capabilities": map[string]bool{"existing_binding": true, "new": desktopAccessibilityGranted(), "attachments": true}, "bindings": []any{}, "conversations": []any{}, "messages": []any{}, "outbox": []any{}}
	out["accessibility_granted"] = desktopAccessibilityGranted()
	query := func(name, sql string, read func(*sql.Rows) (any, error)) {
		rows, err := a.store.db.Query(sql)
		if err != nil {
			out["error"] = "state-unavailable"
			slog.Warn("desktop state query", "error", err)
			return
		}
		var entries []any
		for rows.Next() {
			value, e := read(rows)
			if e != nil {
				err = e
				break
			}
			entries = append(entries, value)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			out["error"] = "state-unavailable"
			slog.Warn("desktop state rows", "error", err)
			return
		}
		if entries != nil {
			out[name] = entries
		}
	}
	query("bindings", `SELECT i.source,i.platform,COALESCE(b.thread,''),COALESCE(b.revision,0),COALESCE(f.thread,'') FROM inbox i LEFT JOIN bindings b ON b.origin=i.key LEFT JOIN fallbacks f ON f.origin=i.key GROUP BY i.key ORDER BY i.rowid`, func(rows *sql.Rows) (any, error) {
		var source, platform, thread, fallback string
		var rev int
		if err := rows.Scan(&source, &platform, &thread, &rev, &fallback); err != nil {
			return nil, err
		}
		var o core.ConversationOrigin
		if err := json.Unmarshal([]byte(source), &o); err != nil {
			return nil, err
		}
		return map[string]any{"session_key": originKey(o), "chat": o.ChatID, "chat_type": o.ChatType, "actor": o.Actor, "thread": thread, "revision": rev, "fallback_thread": fallback, "source": o, "platform": platform}, nil
	})
	query("conversations", `SELECT origin,thread FROM binding_threads ORDER BY rowid`, func(rows *sql.Rows) (any, error) {
		var key, thread string
		err := rows.Scan(&key, &thread)
		return map[string]string{"session_key": key, "thread": thread}, err
	})
	query("messages", `SELECT id,origin,thread,state,error,prompt,media,
(SELECT CASE WHEN COUNT(*)=0 THEN 'none'
WHEN SUM(state IN ('blocked','skipped'))>0 THEN 'blocked'
WHEN SUM(state IN ('uncertain','reconcile'))>0 THEN 'uncertain'
WHEN SUM(state='sending')>0 THEN 'sending'
WHEN SUM(state='sent')=COUNT(*) THEN 'sent' ELSE 'pending' END
FROM outbox WHERE job=recent_jobs.id AND (kind='result' OR kind LIKE 'result:%' OR kind LIKE 'media:%')),
CASE WHEN EXISTS(SELECT 1 FROM outbox WHERE job=recent_jobs.id AND kind LIKE '`+noticeCreationLost+`%') THEN 'true' ELSE 'false' END
FROM (
SELECT id,origin,thread,state,error,prompt,media,rowid AS position,
ROW_NUMBER() OVER (PARTITION BY origin,thread ORDER BY rowid DESC) AS recent FROM jobs
) AS recent_jobs WHERE state LIKE 'create_%' OR recent<=30 ORDER BY position DESC`, func(rows *sql.Rows) (any, error) {
		var id, key, thread, state, e, prompt, media, delivery, possiblySent string
		err := rows.Scan(&id, &key, &thread, &state, &e, &prompt, &media, &delivery, &possiblySent)
		return map[string]string{"id": id, "session_key": key, "thread": thread, "state": state, "error": e,
			"preview": messagePreview(prompt, media), "delivery_state": delivery, "possibly_sent": possiblySent}, err
	})
	query("outbox", `SELECT id,state FROM outbox WHERE state!='sent' ORDER BY rowid LIMIT 50`, func(rows *sql.Rows) (any, error) {
		var id, state string
		err := rows.Scan(&id, &state)
		return map[string]string{"id": id, "state": state}, err
	})
	a.addConversationLabels(out)
	return out
}
func (a *Agent) flushOutbox(ctx context.Context) error {
	var id, source, platform, body, state, kind, message string
	var first, next int64
	err := a.store.db.QueryRow(`SELECT id,source,platform,body,state,first_attempt,next_attempt,kind,message FROM outbox o WHERE state IN ('ready','uncertain') AND next_attempt<=? AND NOT EXISTS(SELECT 1 FROM outbox prior WHERE prior.job=o.job AND prior.rowid<o.rowid AND prior.state NOT IN ('sent','skipped') AND prior.kind NOT IN ('reaction','card',`+noticeKinds+`)) ORDER BY rowid LIMIT 1`, time.Now().Unix()).Scan(&id, &source, &platform, &body, &state, &first, &next, &kind, &message)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if first != 0 && time.Now().Unix()-first >= 3500 && message == "" {
		if kind == "card" || kind == "result:card" {
			return a.cardFallback(id, kind, body)
		}
		_, err = a.store.db.Exec(`UPDATE outbox SET state='reconcile' WHERE id=?`, id)
		return err
	}
	a.mu.Lock()
	p := a.platforms[platform]
	a.mu.Unlock()
	sender, ok := p.(core.DurableConversationPlatform)
	if !ok {
		return nil
	}
	var origin core.ConversationOrigin
	if json.Unmarshal([]byte(source), &origin) != nil {
		return fmt.Errorf("invalid-outbox-origin")
	}
	if !sender.AcceptConversationOrigin(origin) {
		_, err = a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE id=?`, id)
		return err
	}
	var media core.ConversationMedia
	var mediaPlatform core.ConversationMediaPlatform
	if strings.HasPrefix(kind, "media:") {
		mediaPlatform, ok = p.(core.ConversationMediaPlatform)
		if !ok || json.Unmarshal([]byte(body), &media) != nil {
			_, err = a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE id=?`, id)
			return err
		}
		if data, e := readMedia(media.Path); e != nil || digest(data) != media.SHA256 {
			_, err = a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE id=?`, id)
			return err
		}
		if media.Key == "" {
			// Uploading has no visible message side effect. Its time and failures
			// must not consume the reply UUID's deduplication window.
			uploadCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			key, uploadErr := mediaPlatform.UploadConversationMedia(uploadCtx, origin, media)
			cancel()
			if uploadErr != nil || key == "" {
				status := "ready"
				var delivery *core.DeliveryError
				if errors.As(uploadErr, &delivery) && delivery.Code != 99991400 && delivery.Code != 99991401 {
					status = "blocked"
				}
				_, err = a.store.db.Exec(`UPDATE outbox SET state=?,next_attempt=? WHERE id=?`, status, time.Now().Unix()+15, id)
				return err
			}
			media.Key = key
			if _, err = a.store.db.Exec(`UPDATE outbox SET body=? WHERE id=?`, marshal(media), id); err != nil {
				return err
			}
		}
	}
	retrying := first != 0
	if first == 0 {
		first = time.Now().Unix()
	}
	// A creation retry from Web may drop this notice meanwhile.
	claimed, err := a.store.db.Exec(`UPDATE outbox SET state='sending',first_attempt=? WHERE id=? AND state IN ('ready','uncertain')`, first, id)
	if err != nil {
		return err
	}
	if n, _ := claimed.RowsAffected(); n != 1 {
		return nil
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var receipt string
	var sendErr error
	isCard := kind == "card" || kind == "result:card"
	if isCard {
		cards, supported := p.(core.ConversationCardPlatform)
		if !supported {
			return a.cardFallback(id, kind, body)
		}
		receipt, sendErr = sendCard(sendCtx, cards, origin, id, message, body, retrying)
	} else if kind == "reaction" {
		if reactor, ok := p.(core.ConversationReactor); ok {
			receipt, sendErr = reactor.ReactConversation(sendCtx, origin, body)
		} else {
			receipt = "unsupported"
		}
	} else if strings.HasPrefix(kind, "media:") {
		receipt, sendErr = mediaPlatform.ReplyConversationMedia(sendCtx, origin, id, media)
	} else {
		receipt, sendErr = sender.ReplyConversation(sendCtx, origin, id, body)
	}
	cancel()
	if sendErr == nil && receipt != "" {
		_, err = a.store.db.Exec(`UPDATE outbox SET state='sent',message=? WHERE id=?`, receipt, id)
		return err
	}
	status := "uncertain"
	var delivery *core.DeliveryError
	if errors.As(sendErr, &delivery) {
		switch delivery.Code {
		case 230020:
			status = "ready"
		case 230049:
			status = "uncertain"
		default:
			status = "blocked"
		}
	}
	if isCard && status == "blocked" {
		switch delivery.Code {
		case 99991400, 99991401:
			status = "ready"
		default:
			slog.Warn("desktop card rejected", "kind", kind, "code", delivery.Code)
			return a.cardFallback(id, kind, body)
		}
	}
	_, err = a.store.db.Exec(`UPDATE outbox SET state=?,next_attempt=? WHERE id=?`, status, time.Now().Unix()+15, id)
	return err
}
