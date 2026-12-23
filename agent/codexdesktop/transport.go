package codexdesktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Notices never hold back the final answer or a later reply; unsent ones are
// dropped when the message finishes.
const (
	noticeDesktopIdle         = "desktop-idle"
	noticeStalled             = "stalled"
	noticeCodexUnavailable    = "codex-unavailable"
	noticeCodexRefused        = "codex-refused"
	noticeReadUnavailable     = "read-unavailable"
	noticeReadRefused         = "read-refused"
	noticeCreationReconciling = "creation_reconciling"
	noticeCreationFailed      = "create_failed"
	noticeCreationLost        = "create_not_found"
	noticeKinds               = "'" + noticeDesktopIdle + "','" + noticeStalled + "','" + noticeCodexUnavailable + "','" + noticeCodexRefused + "','" + noticeReadUnavailable + "','" + noticeReadRefused + "','" + noticeCreationReconciling + "','" + noticeCreationFailed + "','" + noticeCreationLost + "'"
)

// failure is an uninterrupted run of one kind of failure. Codex refusing a
// request and Codex being unreachable are timed separately, so time spent
// disconnected never counts toward giving up on a refusal.
type failure struct {
	since    time.Time
	rejected bool
}

// lasted records a failure for key and returns how long failures of this kind
// have lasted.
func lasted(failures map[string]failure, key string, rejected bool) time.Duration {
	now := time.Now()
	f, seen := failures[key]
	if !seen || f.rejected != rejected {
		f = failure{since: now, rejected: rejected}
		failures[key] = f
	}
	return now.Sub(f.since)
}

// watchState is owned by the worker goroutine. Losing it on restart costs at
// most one extra wake or a delayed notice.
type watchState struct {
	cardRead   map[string]time.Time // job: last rollout change reflected in the card
	retryAt    map[string]time.Time // job: Codex did not take it; do not submit before this time
	submitFail map[string]failure   // job: submissions that Codex did not take
	readFail   map[string]failure   // job: failed reads of the history or queue it depends on
	missedAt   map[string]time.Time // job: first check that found it in neither queue nor history
	idleAt     map[string]time.Time // job: first check that found it queued in an idle conversation
	wokeAt     map[string]time.Time // thread: last time Desktop was asked to run its queue
}

func newWatchState() watchState {
	return watchState{cardRead: map[string]time.Time{}, retryAt: map[string]time.Time{}, submitFail: map[string]failure{}, readFail: map[string]failure{}, missedAt: map[string]time.Time{}, idleAt: map[string]time.Time{}, wokeAt: map[string]time.Time{}}
}

func (a *Agent) step(ctx context.Context) error {
	if err := a.flushOutbox(ctx); err != nil {
		return err
	}
	if err := a.consumeInbox(ctx); err != nil {
		return err
	}
	if err := a.advanceCreation(ctx); err != nil {
		return err
	}
	if err := a.revalidateJobs(); err != nil {
		return err
	}
	if err := a.submitNext(ctx); err != nil {
		return err
	}
	if err := a.watchJobs(ctx); err != nil {
		return err
	}
	return a.flushOutbox(ctx)
}

// watchJobs follows every message that Codex has, or may have, received. A
// message still marked submitting here lost its state update after the
// request; it is reconciled like an unknown submission.
func (a *Agent) watchJobs(ctx context.Context) error {
	rows, err := a.store.db.Query(`SELECT ` + jobCols + ` FROM jobs WHERE state IN ('submitting','submit_unknown','pending','running') ORDER BY rowid`)
	if err != nil {
		return err
	}
	var threads []string
	var delegated []job
	byThread := map[string][]job{}
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			rows.Close()
			return e
		}
		if j.Delegation != "" {
			delegated = append(delegated, j)
			continue
		}
		if byThread[j.Thread] == nil {
			threads = append(threads, j.Thread)
		}
		byThread[j.Thread] = append(byThread[j.Thread], j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, thread := range threads {
		if err = a.watchThread(ctx, thread, byThread[thread]); err != nil {
			return err
		}
	}
	for _, j := range delegated {
		if err = a.watchDelegation(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) revalidateJobs() error {
	rows, err := a.store.db.Query(`SELECT id,thread,source,platform,state FROM jobs WHERE state NOT IN ('finished','blocked')`)
	if err != nil {
		return err
	}
	type scope struct{ id, thread, source, platform, state string }
	var scopes []scope
	for rows.Next() {
		var s scope
		if err = rows.Scan(&s.id, &s.thread, &s.source, &s.platform, &s.state); err != nil {
			rows.Close()
			return err
		}
		scopes = append(scopes, s)
	}
	rows.Close()
	for _, s := range scopes {
		var origin core.ConversationOrigin
		if err = json.Unmarshal([]byte(s.source), &origin); err != nil {
			return err
		}
		a.mu.Lock()
		p := a.platforms[s.platform]
		a.mu.Unlock()
		platform, ok := p.(core.DurableConversationPlatform)
		if !ok || !platform.AcceptConversationOrigin(origin) || (s.thread != "" && !strings.HasPrefix(s.state, "create_") && !a.store.linked(originKey(origin), s.thread)) {
			_, err = a.store.db.Exec(`UPDATE jobs SET state='blocked',error='authorization-scope-changed' WHERE id=?`, s.id)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// submitNext adds one message to Codex's queue. The submitting state is
// committed first; a lost response is reconciled from Codex, never resent.
func (a *Agent) submitNext(ctx context.Context) error {
	skip := map[string]bool{}
	for id, at := range a.watch.retryAt {
		if time.Now().Before(at) {
			skip[id] = true
		} else {
			delete(a.watch.retryAt, id)
		}
	}
	j, err := a.store.claim(skip)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	input, err := a.turnInput(j)
	if err != nil {
		return a.finishResult(j, "附件缓存不可用，本轮未提交给 Codex。请重新发送附件。", "media-input-unavailable")
	}
	err = a.codex.queueAdd(ctx, j.Thread, input, j.ClientMessage)
	var rejected *rpcError
	switch {
	case errors.Is(err, errNotSent):
		return a.retrySubmit(j, err, lasted(a.watch.submitFail, j.ID, false), noticeCodexUnavailable, "Brodge 暂时连不上 Desktop 自带的 Codex，这条消息还没发出去，恢复后会自动发送。原因："+err.Error())
	case errors.As(err, &rejected):
		// Codex answered without adding the message, so trying again cannot
		// repeat it. Some rejections are temporary, such as an overloaded server.
		refused := lasted(a.watch.submitFail, j.ID, true)
		if refused >= 10*time.Minute {
			delete(a.watch.submitFail, j.ID)
			return a.finishResult(j, "Codex 10 分钟内一直没有接收这条消息："+rejected.Message+"。消息没有发出去，需要的话请重新发送。", "queue-rejected")
		}
		return a.retrySubmit(j, err, refused, noticeCodexRefused, "Codex 暂时没有接收这条消息："+rejected.Message+"。Brodge 会继续重试，10 分钟后仍不接收就放弃。")
	}
	delete(a.watch.submitFail, j.ID)
	if err == nil {
		if _, err = a.store.db.Exec(`UPDATE jobs SET state='pending',error='' WHERE id=? AND state='submitting'`, j.ID); err == nil {
			a.wake(ctx, j.Thread)
		}
	} else {
		_, err = a.store.db.Exec(`UPDATE jobs SET state='submit_unknown',error=? WHERE id=? AND state='submitting'`, err.Error(), j.ID)
	}
	return err
}

// retrySubmit puts a message that Codex did not take back in line. The user
// is told once when that has lasted a minute.
func (a *Agent) retrySubmit(j job, cause error, failing time.Duration, kind, notice string) error {
	a.watch.retryAt[j.ID] = time.Now().Add(10 * time.Second)
	if _, err := a.store.db.Exec(`UPDATE jobs SET state='queued',error=? WHERE id=? AND state='submitting'`, cause.Error(), j.ID); err != nil {
		return err
	}
	if failing < time.Minute {
		return nil
	}
	return a.store.notice(j, kind, notice)
}

// watchThread finds each message in the conversation's history or queue.
// History is read newest first and only back to the oldest submission. A
// failed read affects only the messages that depend on it.
func (a *Agent) watchThread(ctx context.Context, thread string, jobs []job) error {
	now := time.Now()
	since := now.Unix()
	for _, j := range jobs {
		if j.Submitted == 0 {
			since = 0 // Migrated before submission times were recorded.
		} else if j.Submitted-5 < since {
			since = j.Submitted - 5
		}
	}
	turns, err := a.codex.recentTurns(ctx, thread, since)
	if err != nil {
		return a.readFailed(jobs, err)
	}
	metadata := readDesktopMetadata(ctx, a.metadataRoot, []string{thread}, nil)[thread]
	activity := threadActivity(metadata, turns)
	latestDone := len(turns) == 0 || turns[0].CompletedAt != 0
	var waiting []job
	for _, j := range jobs {
		index := -1
		for i, t := range turns {
			// A conversation created through Desktop's composer may carry
			// Desktop's own message ID; its first turn ID is recorded instead.
			if t.hasClient(j.ClientMessage) || (j.Turn != "" && t.ID == j.Turn) {
				index = i
				break
			}
		}
		if index < 0 {
			waiting = append(waiting, j)
			continue
		}
		delete(a.watch.missedAt, j.ID)
		delete(a.watch.idleAt, j.ID)
		t := turns[index]
		if t.CompletedAt != 0 {
			// Summaries leave out items; the result needs the whole turn.
			if t, err = a.codex.fullTurn(ctx, thread, t.ID); err != nil {
				if err = a.readFailed([]job{j}, err); err != nil {
					return err
				}
				continue
			}
		}
		delete(a.watch.readFail, j.ID)
		if t.CompletedAt != 0 {
			if err = a.observeApproval(j, t); err != nil {
				return err
			}
			following, err := a.beginDelegation(j, t)
			if err != nil {
				return err
			}
			if following {
				continue
			}
		}
		if err = a.refreshCard(ctx, j, t, metadata); err != nil {
			return err
		}
		if err = a.watchTurn(j, t, index > 0, activity); err != nil {
			return err
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	queued, err := a.codex.queued(ctx, thread)
	if err != nil {
		return a.readFailed(waiting, err)
	}
	// This check is complete only now; reading other turns may have taken a
	// while. A second check counts only if its history read started ten
	// seconds after the first check completed.
	checked := time.Now()
	for _, j := range waiting {
		delete(a.watch.readFail, j.ID)
		if queued[j.ClientMessage] {
			delete(a.watch.missedAt, j.ID)
			if err = a.watchQueued(ctx, j, latestDone, activity); err != nil {
				return err
			}
			continue
		}
		// Desktop may take the message off the queue just before its turn is
		// written. Only two misses ten seconds apart count as not found.
		first, seen := a.watch.missedAt[j.ID]
		if !seen {
			a.watch.missedAt[j.ID] = checked
		} else if now.Sub(first) >= 10*time.Second {
			delete(a.watch.missedAt, j.ID)
			if err = a.finishResult(j, "没有找到这条消息的执行记录，没有自动重发。如果 Desktop 里也没有这条消息，请重新发送。", "not-found"); err != nil {
				return err
			}
		}
	}
	return nil
}

// readFailed handles messages whose history or queue could not be read.
// Reading never repeats a message, so they keep waiting and the user is told
// after a minute. A read that Codex refuses for ten minutes, for example
// after the conversation was archived, ends them; so does a reply Brodge
// cannot decode.
func (a *Agent) readFailed(jobs []job, cause error) error {
	rejected := !errors.Is(cause, errNotSent) && !errors.Is(cause, errNoResponse)
	for _, j := range jobs {
		if _, err := a.store.db.Exec(`UPDATE jobs SET error=? WHERE id=?`, cause.Error(), j.ID); err != nil {
			return err
		}
		failing := lasted(a.watch.readFail, j.ID, rejected)
		var err error
		switch {
		case failing < time.Minute:
		case !rejected:
			err = a.store.notice(j, noticeReadUnavailable, "Brodge 暂时连不上 Desktop 自带的 Codex，取不到这条消息的进度。恢复后会继续取结果，不会重发。原因："+cause.Error())
		case failing < 10*time.Minute:
			err = a.store.notice(j, noticeReadRefused, "Codex 暂时无法读取这个会话："+cause.Error()+"。Brodge 会继续重试，10 分钟后仍读不到就放弃这条消息的结果。")
		default:
			delete(a.watch.readFail, j.ID)
			err = a.finishResult(j, "Codex 10 分钟内一直无法读取这个会话："+cause.Error()+"。这条消息的结果取不回来，没有自动重发。", "thread-unreadable")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// watchTurn follows the turn that runs a message. superseded means a later
// turn has started in the conversation.
func (a *Agent) watchTurn(j job, t codexTurn, superseded bool, activity time.Time) error {
	turnID := t.ID
	if j.Delegation != "" {
		turnID = j.Turn // Replies still belong to the dispatching conversation.
	}
	if j.State != "running" || j.Turn != turnID || j.Error != "" {
		if _, err := a.store.db.Exec(`UPDATE jobs SET state='running',turn=?,error='' WHERE id=?`, turnID, j.ID); err != nil {
			return err
		}
	}
	// An external reader sees a running turn as interrupted; only completedAt
	// marks the end.
	if t.CompletedAt != 0 {
		r := classify(t)
		text := r.Text
		if r.Category != "" {
			text = a.i18n.Tf(core.MsgDesktopError, r.Category, text)
		}
		if r.Category == "" && strings.TrimSpace(withoutThreadLinks(text)) == "" {
			if d, ok := dispatchFor(j, t); ok && d.Tool == "send_message_to_thread" {
				text = "已转达。"
			} else {
				r.Category = "no-result"
				text = "本轮已结束，尚未收到任务结果。可以在这里追问进度。"
			}
		}
		return a.finishResult(j, text, r.Category)
	}
	if superseded {
		// Desktop left this turn without completing it.
		return a.finishResult(j, "Desktop 没有完成这一轮，没有取得结果。需要的话请重新发送。", "incomplete")
	}
	return a.checkStalled(j, activity)
}

func (a *Agent) checkStalled(j job, activity time.Time) error {
	if time.Since(activity) >= 30*time.Minute {
		return a.store.notice(j, noticeStalled, "这一轮已经 30 分钟没有进展。如果 Desktop 在等待授权或回答，需要在 Desktop 里处理。")
	}
	return nil
}

// watchQueued wakes Desktop for a message still in Codex's queue. Waking is
// Desktop's own path for queued messages: it loads the conversation without
// showing it, and a busy conversation takes the message after its turn.
func (a *Agent) watchQueued(ctx context.Context, j job, latestDone bool, activity time.Time) error {
	if j.State != "pending" || j.Error != "" {
		if _, err := a.store.db.Exec(`UPDATE jobs SET state='pending',error='' WHERE id=? AND state IN ('submitting','submit_unknown','pending')`, j.ID); err != nil {
			return err
		}
	}
	now := time.Now()
	last := a.watch.wokeAt[j.Thread]
	if !latestDone && now.Sub(activity) < 10*time.Minute {
		// The message waits behind a running turn.
		delete(a.watch.idleAt, j.ID)
		if last.IsZero() {
			a.wake(ctx, j.Thread)
		}
		return nil
	}
	idleSince, seen := a.watch.idleAt[j.ID]
	if !seen {
		idleSince = now
		a.watch.idleAt[j.ID] = now
	}
	if last.IsZero() || now.Sub(last) >= time.Minute {
		a.wake(ctx, j.Thread)
		return nil
	}
	if now.Sub(idleSince) >= 90*time.Second {
		return a.store.notice(j, noticeDesktopIdle, "Desktop 还没有开始执行这条消息。如果 Desktop 没有打开，或者你在 Desktop 里停止过上一轮，需要在 Desktop 里继续排队的消息。")
	}
	return nil
}

func (a *Agent) wake(ctx context.Context, thread string) {
	a.watch.wokeAt[thread] = time.Now()
	if a.wakeThread == nil {
		return
	}
	wakeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := a.wakeThread(wakeCtx, thread); err != nil {
		slog.Warn("desktop wake conversation", "error", err)
	}
}

// threadActivity is the last write to the conversation's history file.
func threadActivity(m threadMetadata, turns []codexTurn) time.Time {
	if !m.modified.IsZero() {
		return m.modified
	}
	if len(turns) > 0 && turns[0].StartedAt > 0 {
		return time.Unix(turns[0].StartedAt, 0)
	}
	return time.Now()
}
