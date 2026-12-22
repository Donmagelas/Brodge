package codexdesktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Desktop fills its new-chat composer from codex://new?prompt=…; preparing a
// draft never sends it. The durable sending transition happens before Submit;
// any crash or error after it is reconciled from history, never retried.
type desktopDraft interface {
	Submit(context.Context) error
	Close()
}

// errDraftNotSent means Desktop still shows the unsent draft, so creating
// again cannot repeat the message.
var errDraftNotSent = errors.New("desktop-draft-not-sent")

// errCreationMismatch means a conversation's first message is another text.
// errCreationLost records giving up ten minutes after sending without
// identifying the conversation; the message may have run.
var (
	errCreationMismatch = errors.New("creation-input-mismatch")
	errCreationNotFound = errors.New("creation-first-turn-not-found")
	errCreationLost     = errors.New("creation-not-found-after-send")
)

// Called only by the explicit local management action, never by polling or
// recovery. Do not inspect while creation owns the Desktop draft.
func (a *Agent) InspectConversationComposer(ctx context.Context) (any, error) {
	if !a.creationMu.TryLock() {
		return nil, fmt.Errorf("正在创建会话，请完成后再检查")
	}
	defer a.creationMu.Unlock()
	return inspectDesktopComposer(ctx)
}

// The installed Desktop's index supplies candidates, never proof of submission.
// Open read-only and read only IDs; first-turn evidence comes from Codex history.
func desktopThreadIndex(ctx context.Context) ([]string, error) {
	root, err := desktopStateRoot()
	if err != nil {
		return nil, err
	}
	return readDesktopThreadIndex(ctx, filepath.Join(root, "state_5.sqlite"))
}

func desktopStateRoot() (string, error) {
	root := os.Getenv("CODEX_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".codex")
	}
	return root, nil
}

func readDesktopThreadIndex(ctx context.Context, path string) ([]string, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("desktop-thread-index-unavailable")
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT id FROM threads ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("desktop-thread-index-unavailable")
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("desktop-thread-index-unavailable")
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// discoverCreation finds the conversation whose first message is the one
// Brodge sent. Only conversations that appeared after sending are candidates.
// Other new conversations, such as subagents, may never get a readable first
// message; they cannot hide the one that matches, but while they remain
// unconfirmed Brodge does not conclude that nothing was created.
func (a *Agent) discoverCreation(ctx context.Context, j job, before []string) (string, codexTurn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ids, err := a.creationIndex(ctx)
	if err != nil {
		return "", codexTurn{}, err
	}
	seen := map[string]bool{}
	for _, id := range before {
		seen[id] = true
	}
	var candidates []string
	for _, id := range ids {
		if !seen[id] {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) > 32 {
		return "", codexTurn{}, fmt.Errorf("creation-candidates-too-many")
	}
	text, err := a.creationText(j)
	if err != nil {
		return "", codexTurn{}, err
	}
	var matched string
	var turn codexTurn
	unconfirmed := errCreationNotFound
	for _, id := range candidates {
		t, e := a.firstCreationTurn(ctx, id, text)
		switch {
		case e == nil:
			if matched != "" {
				return "", codexTurn{}, fmt.Errorf("creation-candidates-ambiguous")
			}
			matched, turn = id, t
		case !errors.Is(e, errCreationMismatch):
			unconfirmed = e
		}
	}
	if matched == "" {
		return "", codexTurn{}, unconfirmed
	}
	return matched, turn, nil
}

// Creation sends with the composer's default Cmd+Enter command. Do not fire
// it if the user has remapped that command or reused its key.
func checkCreationKeymap(path string) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(strings.TrimSpace(string(data))) == 0) {
		return nil
	}
	var entries []struct {
		Command string  `json:"command"`
		Key     *string `json:"key"`
	}
	if err != nil || json.Unmarshal(data, &entries) != nil {
		return fmt.Errorf("desktop-keybindings-unreadable")
	}
	normalize := func(key string) string {
		parts := strings.Split(strings.ToLower(key), "+")
		for i, p := range parts {
			p = strings.TrimSpace(p)
			switch p {
			case "command", "cmdorctrl", "commandorcontrol", "meta", "super":
				p = "cmd"
			case "option":
				p = "alt"
			case "return":
				p = "enter"
			}
			parts[i] = p
		}
		sort.Strings(parts)
		return strings.Join(parts, "+")
	}
	const command, expected = "composer.submitInBackground", "cmd+enter"
	for _, e := range entries {
		key := ""
		if e.Key != nil {
			key = normalize(*e.Key)
		}
		if (strings.TrimPrefix(e.Command, "-") == command && (e.Command != command || key != expected)) || (e.Command != command && key == expected) {
			return fmt.Errorf("自动创建所需的 Desktop 快捷键已被自定义，请先绑定已有会话；Brodge 不会修改快捷键设置")
		}
	}
	return nil
}

// creationText is the first message as it appears in the new conversation.
// Attachments are referenced by path, because a link cannot carry files.
func (a *Agent) creationText(j job) (string, error) {
	j.Prompt = creationPrompt(j)
	input, err := a.turnInput(j)
	if err != nil {
		return "", fmt.Errorf("creation-media-unavailable")
	}
	return input[0].Text, nil
}

func creationPrompt(j job) string {
	if strings.TrimSpace(j.Prompt) == "" {
		return "请查看收到的图片或附件。"
	}
	return j.Prompt
}

func (a *Agent) creationAllowed(j job) bool {
	var origin core.ConversationOrigin
	if json.Unmarshal([]byte(j.Source), &origin) != nil {
		return false
	}
	a.mu.Lock()
	p := a.platforms[j.Platform]
	a.mu.Unlock()
	sender, ok := p.(core.DurableConversationPlatform)
	return ok && sender.AcceptConversationOrigin(origin)
}

// creationError records the creation state and its notice in one
// transaction. A failed creation drops its unsent "still checking" notice.
func (a *Agent) creationError(j job, state string, cause error) error {
	kind, text := noticeCreationReconciling, "Brodge 还没找到新建的会话，会继续核对，不会重复发送。找到后会自动绑定并回传结果。"
	switch {
	case cause == errCreationLost:
		kind, text = noticeCreationLost, "10 分钟内没能确认 Brodge 新建的会话，这条消息可能已经执行。可以在 Brodge 点重试创建，但如果它已经执行，重试会让 Codex 再执行一次，请先在 Desktop 里确认。"
	case state == "create_failed":
		kind, text = noticeCreationFailed, "自动新建会话没有发出这条消息。请在 Brodge 查看原因，处理后点重试创建。\n"+cause.Error()
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE jobs SET state=?,error=? WHERE id=?`, state, cause.Error(), j.ID); err != nil {
		return err
	}
	if state == "create_failed" {
		if _, err = tx.Exec(`UPDATE outbox SET state='skipped' WHERE job=? AND kind=? AND state NOT IN ('sent','skipped','blocked')`, j.ID, noticeCreationReconciling); err != nil {
			return err
		}
	}
	if err = a.store.output(tx, j.ID, kind, j.Source, j.Platform, text); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Agent) advanceCreation(ctx context.Context) error {
	a.creationMu.Lock()
	defer a.creationMu.Unlock()
	rows, err := a.store.db.Query(`SELECT ` + jobCols + ` FROM jobs WHERE state IN ('create_pending','create_verifying','create_uncertain') ORDER BY rowid`)
	if err != nil {
		return err
	}
	var jobs []job
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			rows.Close()
			return e
		}
		jobs = append(jobs, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// One creation at a time: a conversation created for one entry must never
	// be a candidate for another entry's identical first message, so the next
	// creation starts only after the previous one is bound or has failed.
	busy := false
	for _, j := range jobs {
		busy = busy || j.State != "create_pending"
	}
	for _, j := range jobs {
		if j.State == "create_pending" {
			if busy {
				continue
			}
			busy = true
		}
		if err := a.advanceOneCreation(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) advanceOneCreation(ctx context.Context, j job) error {
	var err error
	if !a.creationAllowed(j) {
		_, err = a.store.db.Exec(`UPDATE jobs SET state='blocked',error='authorization-scope-changed' WHERE id=?`, j.ID)
		return err
	}
	if j.State == "create_pending" {
		text, err := a.creationText(j)
		if err != nil {
			return a.creationError(j, "create_failed", err)
		}
		before, err := a.creationIndex(ctx)
		if err != nil {
			return a.creationError(j, "create_failed", err)
		}
		if before == nil {
			before = []string{}
		}
		if _, err = a.store.db.Exec(`UPDATE jobs SET state='create_preparing',error='',creation_seen=? WHERE id=? AND state='create_pending'`, marshal(before), j.ID); err != nil {
			return err
		}
		draft, err := a.prepareNew(ctx, text)
		if err != nil {
			return a.creationError(j, "create_failed", err)
		}
		defer draft.Close()
		if ctx.Err() != nil {
			return a.creationError(j, "create_failed", ctx.Err())
		}
		if !a.creationAllowed(j) {
			return a.creationError(j, "create_failed", fmt.Errorf("authorization-scope-changed"))
		}
		j.Submitted = time.Now().Unix()
		if _, err = a.store.db.Exec(`UPDATE jobs SET state='create_sending',submitted=? WHERE id=?`, j.Submitted, j.ID); err != nil {
			return err
		}
		err = draft.Submit(ctx)
		if errors.Is(err, errDraftNotSent) {
			return a.creationError(j, "create_failed", err)
		}
		// When the composer gives no clear answer, the history decides as for
		// any sent draft.
		outcome := ""
		if err != nil {
			outcome = err.Error()
		}
		if _, err = a.store.db.Exec(`UPDATE jobs SET state='create_verifying',error=? WHERE id=?`, outcome, j.ID); err != nil {
			return err
		}
		j.State = "create_verifying"
	}
	var raw string
	if err := a.store.db.QueryRow(`SELECT creation_seen FROM jobs WHERE id=?`, j.ID).Scan(&raw); err != nil {
		return err
	}
	var before []string
	if raw == "" || json.Unmarshal([]byte(raw), &before) != nil || before == nil {
		return a.creationError(j, "create_uncertain", fmt.Errorf("creation-baseline-unavailable"))
	}
	thread, turn, err := a.discoverCreation(ctx, j, before)
	if err == nil {
		err = a.bindCreation(j, thread, turn)
		if !errors.Is(err, errPrivateFallback) {
			return err
		}
		// A matching conversation reserved by another entry cannot be ours.
		// Keep reconciling the sent draft under the usual timeout.
	}
	waited := time.Now().Unix() - j.Submitted
	switch {
	case j.State == "create_verifying" && waited < 60:
		// Desktop writes the conversation shortly after sending; keep checking
		// quietly at first and tell the user only if it takes longer.
		_, err = a.store.db.Exec(`UPDATE jobs SET error=? WHERE id=?`, err.Error(), j.ID)
		return err
	case waited >= 600:
		// Ten minutes without identifying the conversation. Failing lets the
		// user retry and lets the next creation start; the user is told that
		// the message may have run.
		return a.creationError(j, "create_failed", errCreationLost)
	default:
		return a.creationError(j, "create_uncertain", err)
	}
}

// bindCreation records the new conversation and its first turn; the normal
// watcher then reports the result like any other message.
func (a *Agent) bindCreation(j job, thread string, turn codexTurn) error {
	if !a.creationAllowed(j) {
		return fmt.Errorf("authorization-scope-changed")
	}
	client := j.ClientMessage
	for _, item := range turn.Items {
		if item.Type == "userMessage" && item.ClientID != "" {
			client = item.ClientID
		}
	}
	// History is searched back to this time. A creation migrated from an older
	// version only knows the upgrade time; its first turn may be older.
	submitted := j.Submitted
	if turn.StartedAt < submitted {
		submitted = turn.StartedAt
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = linkThread(tx, j.Origin, thread); err != nil {
		return err
	}
	// A manual binding made while creation ran remains the current selection.
	if _, err = tx.Exec(`INSERT INTO bindings VALUES(?,?,1) ON CONFLICT(origin) DO NOTHING`, j.Origin, thread); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE jobs SET thread=?,client_message=?,turn=?,state='running',error='',revision=1,submitted=? WHERE id=? AND state IN ('create_verifying','create_uncertain')`, thread, client, turn.ID, submitted, j.ID); err != nil {
		return err
	}
	var origin core.ConversationOrigin
	if err = json.Unmarshal([]byte(j.Source), &origin); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE inbox SET state='done',bound_thread=?,bound_revision=1 WHERE app=? AND tenant=? AND message=? AND state='creating'`, thread, origin.AppID, origin.Tenant, origin.MessageID); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE outbox SET state='skipped' WHERE job=? AND kind IN ('create_uncertain','create_verifying',`+noticeKinds+`) AND state NOT IN ('sent','skipped','blocked')`, j.ID); err != nil {
		return err
	}
	if err = a.startCard(tx, j.ID, j.Source, j.Platform, j.Prompt); err != nil {
		return err
	}
	return tx.Commit()
}

// firstCreationTurn returns the conversation's first turn if its user message
// is the text Brodge sent. Whitespace may differ: the composer normalizes it.
func (a *Agent) firstCreationTurn(ctx context.Context, thread, text string) (codexTurn, error) {
	page, err := a.codex.turnPage(ctx, thread, "", 1, false, true)
	if err != nil {
		return codexTurn{}, fmt.Errorf("creation-history-unavailable: %w", err)
	}
	if len(page.Data) == 0 {
		return codexTurn{}, fmt.Errorf("creation-first-turn-not-written")
	}
	t := page.Data[0]
	written := false
	for _, item := range t.Items {
		if item.Type != "userMessage" {
			continue
		}
		written = true
		var texts []string
		for _, c := range item.Content {
			if c.Type == "text" {
				texts = append(texts, c.Text)
			}
		}
		if sameText(strings.Join(texts, "\n"), text) {
			return t, nil
		}
	}
	if !written {
		// The turn exists but its user message is not readable yet.
		return codexTurn{}, fmt.Errorf("creation-first-turn-not-written")
	}
	return codexTurn{}, errCreationMismatch
}

func sameText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// Only a failure before Submit can be retried. Unknown submissions are
// reconciled automatically. An explicit candidate still needs first-turn
// evidence and is never submitted again.
func (a *Agent) RetryConversationCreation(ctx context.Context, id, thread string) error {
	a.creationMu.Lock()
	defer a.creationMu.Unlock()
	j, err := scanJob(a.store.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id=?`, id))
	if err != nil {
		return err
	}
	if !a.creationAllowed(j) {
		return fmt.Errorf("authorization-scope-changed")
	}
	if thread == "" {
		if j.State == "create_pending" || j.State == "create_preparing" || j.State == "create_sending" {
			return nil
		}
		if j.State != "create_failed" {
			return fmt.Errorf("只能重试明确尚未发送的创建；发送结果不确定时 Brodge 会自动核对，不会重复发送")
		}
		tx, err := a.store.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.Exec(`UPDATE jobs SET state='create_pending',error='' WHERE id=? AND state='create_failed'`, id); err != nil {
			return err
		}
		// Each attempt reports for itself. Notices of earlier attempts keep
		// their history under another kind, and unsent ones never arrive.
		// A notice being sent right now is left to finish under its own kind.
		if _, err = tx.Exec(`UPDATE outbox SET kind=kind||':attempt:'||rowid,state=CASE state WHEN 'sent' THEN 'sent' ELSE 'skipped' END WHERE job=? AND kind IN ('create_uncertain','create_verifying',?,?,?) AND state!='sending'`, id, noticeCreationReconciling, noticeCreationFailed, noticeCreationLost); err != nil {
			return err
		}
		return tx.Commit()
	}
	if j.State != "create_uncertain" && j.State != "create_verifying" {
		return fmt.Errorf("creation-not-awaiting-confirmation")
	}
	thread, err = parseThread(thread)
	if err != nil {
		return err
	}
	text, err := a.creationText(j)
	if err != nil {
		return err
	}
	turn, err := a.firstCreationTurn(ctx, thread, text)
	if err != nil {
		return err
	}
	return a.bindCreation(j, thread, turn)
}
