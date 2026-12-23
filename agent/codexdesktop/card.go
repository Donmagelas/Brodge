package codexdesktop

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
)

func (a *Agent) startCard(tx *sql.Tx, id, source, platform, prompt string) error {
	a.mu.Lock()
	_, supported := a.platforms[platform].(core.ConversationCardPlatform)
	a.mu.Unlock()
	if !supported {
		return nil
	}
	title := previewText(withoutThreadLinks(prompt), 36)
	if strings.HasSuffix(title, "…") {
		if end := strings.IndexAny(title, "。！？"); end > 0 {
			title = title[:end]
		}
	}
	card := core.ConversationCard{Title: title}
	_, err := tx.Exec(`INSERT INTO outbox(id,job,kind,source,platform,body) VALUES(?,?,'card',?,?,?)`, uuid.NewString(), id, source, platform, marshal(card))
	return err
}

// Use this turn's recorded model, never the current thread preference.
func turnModel(ctx context.Context, path, turn string) string {
	if path == "" || turn == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	model, _ := lastRolloutValue(ctx, path, info.Size(), func(line []byte) string {
		if !bytes.Contains(line, []byte("turn_context")) || !bytes.Contains(line, []byte(turn)) {
			return ""
		}
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				TurnID string `json:"turn_id"`
				Model  string `json:"model"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "turn_context" || record.Payload.TurnID != turn {
			return ""
		}
		return strings.TrimPrefix(record.Payload.Model, "company-gateway/")
	})
	return previewText(model, 80)
}

// Only public commentary and fixed tool labels may enter the panel. Multiple
// user messages can share a turn; their intermediate output is ambiguous.
func cardProgress(title string, t codexTurn) core.ConversationCard {
	card := core.ConversationCard{Title: title, StartedAt: t.StartedAt, CompletedAt: t.CompletedAt}
	users := 0
	for _, item := range t.Items {
		if item.Type == "userMessage" {
			users++
		}
	}
	if users > 1 {
		card.Tools = -1 // Counts cannot be attributed to one request.
		return card
	}
	lastTool, repeats := "", 0
	for _, item := range t.Items {
		var step string
		switch item.Type {
		case "agentMessage":
			if item.Phase != "commentary" || item.Delivery == "async" || len(item.Questions) > 0 {
				continue
			}
			step = previewText(withoutThreadLinks(desktopDirective.ReplaceAllString(item.Text, "")), 160)
			if step == "" {
				continue
			}
			lastTool = ""
		case "commandExecution":
			step = "执行命令"
		case "fileChange":
			step = "修改文件"
		case "mcpToolCall", "dynamicToolCall":
			step = "调用工具"
		case "webSearch":
			step = "搜索网页"
		case "imageView":
			step = "查看图片"
		case "imageGeneration":
			step = "生成图片"
		case "collabAgentToolCall":
			step = "协调子任务"
		default:
			continue
		}
		if item.Type != "agentMessage" {
			card.Tools++
			if step == lastTool {
				repeats++
				card.Steps[len(card.Steps)-1] = fmt.Sprintf("%s × %d", step, repeats)
				continue
			}
			lastTool, repeats = step, 1
		}
		card.StepCount++
		card.Steps = append(card.Steps, step)
		if len(card.Steps) > 6 {
			card.Steps = card.Steps[1:]
		}
	}
	return card
}

// Tick on the existing worker poll. A clock edit must never look like new
// progress. Both timestamps survive restarts in the existing outbox body.
func updateCardClock(card *core.ConversationCard, previous core.ConversationCard, now int64) {
	if card.StartedAt == 0 || card.CompletedAt != 0 || card.Done {
		return
	}
	if card.StartedAt != previous.StartedAt || card.StepCount != previous.StepCount ||
		card.Tools != previous.Tools || !slices.Equal(card.Steps, previous.Steps) {
		card.LastProgressAt = now
		card.RefreshedAt = now
		return
	}
	card.LastProgressAt = max(previous.LastProgressAt, card.StartedAt)
	// Anchor to the last progress event so a two-second poll doesn't add
	// a second of drift to every 15-second interval.
	const intervalSeconds = 15
	card.RefreshedAt = previous.RefreshedAt
	lastTick := (previous.RefreshedAt - card.LastProgressAt) / intervalSeconds
	if previous.RefreshedAt == 0 || now >= card.LastProgressAt+(lastTick+1)*intervalSeconds {
		card.RefreshedAt = now
	}
}

func (a *Agent) refreshCard(ctx context.Context, j job, t codexTurn, m threadMetadata) error {
	var body string
	err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE job=? AND kind='card' AND state IN ('sent','ready','uncertain')`, j.ID).Scan(&body)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var previous core.ConversationCard
	if err = json.Unmarshal([]byte(body), &previous); err != nil {
		return err
	}
	unchanged := t.CompletedAt == 0 && !m.modified.IsZero() && a.watch.cardRead[j.ID].Equal(m.modified)
	if !unchanged && t.CompletedAt == 0 && j.Delegation == "" {
		// Summary pages omit commentary. Read only the newest turn, and
		// discard a racing switch to a different turn. Progress is optional.
		page, err := a.codex.turnPage(ctx, j.Thread, "", 1, true, false)
		if err != nil || len(page.Data) != 1 || page.Data[0].ID != t.ID || page.Data[0].CompletedAt != 0 {
			return nil
		}
		t = page.Data[0]
	}
	card := previous
	if !unchanged {
		card = cardProgress(previous.Title, t)
		card.Dispatch = previous.Dispatch
		card.Model = previous.Model
		if card.Model == "" && (previous.StartedAt == 0 || t.CompletedAt != 0) {
			card.Model = turnModel(ctx, m.rollout, t.ID)
		}
	}
	updateCardClock(&card, previous, time.Now().Unix())
	if t.CompletedAt == 0 {
		card.WaitingApproval = previous.WaitingApproval && card.LastProgressAt == previous.LastProgressAt
	} else if j.Delegation == "" {
		d, ok := dispatchFor(j, t)
		card.Forwarded = ok && d.Tool == "send_message_to_thread"
	}
	updated := marshal(card)
	if updated != body {
		_, err = a.store.db.Exec(`UPDATE outbox SET body=?,state=CASE WHEN state='sent' THEN 'ready' ELSE state END,
        first_attempt=CASE WHEN state='sent' THEN 0 ELSE first_attempt END WHERE job=? AND kind='card'`, updated, j.ID)
	}
	if err == nil && t.CompletedAt == 0 {
		a.watch.cardRead[j.ID] = m.modified
	}
	return err
}

// Promote the existing card in the same transaction that finishes the job.
// Only the leading text belongs in the card. Files and continuations retain
// their original order, retry IDs and snapshots.
func finishCard(tx *sql.Tx, jobID string, category string) error {
	var body string
	err := tx.QueryRow(`SELECT body FROM outbox WHERE job=? AND kind='card' AND state IN ('sent','ready','uncertain')`, jobID).Scan(&body)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var card core.ConversationCard
	if err = json.Unmarshal([]byte(body), &card); err != nil {
		return err
	}
	card.Done, card.Failed = true, category != ""
	card.WaitingApproval = false
	card.NoResult = category == "no-result"
	card.TrackingLost = card.Dispatch != "" && (category == "dispatch-unmatched" || category == "dispatch-ambiguous" || category == "thread-unreadable")
	var id, kind, answer string
	err = tx.QueryRow(`SELECT id,kind,body FROM outbox WHERE job=? AND (kind='result' OR kind LIKE 'result:%' OR kind LIKE 'media:%') ORDER BY rowid LIMIT 1`, jobID).Scan(&id, &kind, &answer)
	if err != nil {
		return err
	}
	if strings.HasPrefix(kind, "media:") {
		card.Answer = "附件见下方。"
	} else {
		card.Answer = answer
		if _, err = tx.Exec(`DELETE FROM outbox WHERE id=?`, id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE outbox SET kind='result:card',body=?,state='ready',next_attempt=0,
        first_attempt=CASE WHEN message='' THEN first_attempt ELSE 0 END WHERE job=? AND kind='card'`, marshal(card), jobID)
	return err
}

func sendCard(ctx context.Context, p core.ConversationCardPlatform, origin core.ConversationOrigin, id, message, body string, retrying bool) (string, error) {
	var card core.ConversationCard
	if err := json.Unmarshal([]byte(body), &card); err != nil {
		return "", err
	}
	if message == "" {
		receipt, err := p.ReplyCard(ctx, origin, id, card)
		if err != nil || receipt == "" || !retrying {
			return receipt, err
		}
		// A retry may have returned the original opening card, even though
		// the job finished while the first reply receipt was missing.
		message = receipt
	}
	return message, p.UpdateCard(ctx, origin, message, card)
}

func (a *Agent) cardFallback(id, kind, body string) error {
	if kind == "card" {
		// A rejected edit must not lose the receipt needed at completion.
		_, err := a.store.db.Exec(`UPDATE outbox SET state=CASE WHEN message='' THEN 'skipped' ELSE 'sent' END WHERE id=?`, id)
		return err
	}
	var card core.ConversationCard
	if err := json.Unmarshal([]byte(body), &card); err != nil {
		return err
	}
	// A new ordinary reply needs a different UUID from the opening card.
	_, err := a.store.db.Exec(`UPDATE outbox SET id=?,kind='result:plain',body=?,state='ready',message='',first_attempt=0,next_attempt=0 WHERE id=?`, uuid.NewString(), card.Answer, id)
	return err
}
