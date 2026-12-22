package codexdesktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type cardPlatform struct {
	fakePlatform
	opened           []string
	updates          []core.ConversationCard
	openErr, editErr error
}

func (p *cardPlatform) ReplyCard(_ context.Context, o core.ConversationOrigin, id string, c core.ConversationCard) (string, error) {
	p.opened = append(p.opened, id)
	if p.openErr != nil {
		return "", p.openErr
	}
	return "card-" + o.MessageID, nil
}
func (p *cardPlatform) UpdateCard(_ context.Context, o core.ConversationOrigin, receipt string, c core.ConversationCard) error {
	if receipt != "card-"+o.MessageID {
		return fmt.Errorf("wrong card %s", receipt)
	}
	p.updates = append(p.updates, c)
	return p.editErr
}

func startCardTask(t *testing.T, p *cardPlatform) (*Agent, *fakeCodex) {
	t.Helper()
	f := newFake(t)
	a := testAgent(t, f)
	msg := incoming("A", "DM", "question", "查一下")
	if err := a.store.bind(originKey(*msg.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, msg)
	step(t, a)
	return a, f
}

func TestCardClockRefreshesWithoutInventingProgress(t *testing.T) {
	card := core.ConversationCard{StartedAt: 100, Steps: []string{"正在核对"}, StepCount: 1}
	updateCardClock(&card, core.ConversationCard{}, 105)
	for _, check := range []struct{ now, want int64 }{{119, 105}, {121, 121}, {134, 121}, {135, 135}, {181, 181}} {
		previous := card
		updateCardClock(&card, previous, check.now)
		if card.RefreshedAt != check.want || card.LastProgressAt != 105 {
			t.Fatalf("at %d: %+v", check.now, card)
		}
	}
	previous := card
	card.Tools++
	updateCardClock(&card, previous, 182)
	if card.RefreshedAt != 182 || card.LastProgressAt != 182 {
		t.Fatal("tool progress did not refresh immediately", card)
	}
	previous = card
	card.CompletedAt = 185
	updateCardClock(&card, previous, 215)
	if card.RefreshedAt != 182 {
		t.Fatal("completed card kept ticking", card)
	}
}

func TestCUJ_CardClockKeepsCachedStepsAndReceipt(t *testing.T) {
	p := &cardPlatform{}
	a, _ := startCardTask(t, p)
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	old := core.ConversationCard{Title: "测试", StartedAt: now - 70, LastProgressAt: now - 35, RefreshedAt: now - 20, Steps: []string{"正在读取"}, StepCount: 1, Tools: 2}
	if _, err = a.store.db.Exec(`UPDATE outbox SET body=? WHERE job=? AND kind='card'`, marshal(old), j.ID); err != nil {
		t.Fatal(err)
	}
	m := threadMetadata{modified: time.Unix(now-35, 0)}
	a.watch.cardRead[j.ID] = m.modified
	summary := codexTurn{ID: j.Turn, StartedAt: old.StartedAt}
	n := len(p.updates)
	for range 2 {
		if err = a.refreshCard(context.Background(), j, summary, m); err != nil {
			t.Fatal(err)
		}
		if err = a.flushOutbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.updates) != n+1 || len(p.opened) != 1 {
		t.Fatal(p.updates, p.opened)
	}
	last := p.updates[n]
	if last.RefreshedAt < now || last.LastProgressAt != old.LastProgressAt || last.Tools != 2 || len(last.Steps) != 1 || last.Steps[0] != "正在读取" {
		t.Fatal(last)
	}
}

func TestCUJ_CardProgressAndFinalShareReceipt(t *testing.T) {
	p := &cardPlatform{}
	a, f := startCardTask(t, p)
	f.mu.Lock()
	turn := &f.threads["T1"].turns[0]
	turn.Items = append(turn.Items, codexItem{Type: "agentMessage", Phase: "commentary", Text: "正在查资料"}, codexItem{Type: "reasoning", Text: "private"}, codexItem{Type: "commandExecution", Text: "private"}, codexItem{Type: "commandExecution"}, codexItem{Type: "agentMessage", Delivery: "async", Phase: "commentary", Text: "private"})
	f.mu.Unlock()
	step(t, a)
	n := len(p.updates)
	if n == 0 || p.updates[n-1].Done || p.updates[n-1].Tools != 2 || strings.Join(p.updates[n-1].Steps, "/") != "正在查资料/执行命令 × 2" {
		t.Fatal(p.updates)
	}
	step(t, a)
	if len(p.updates) != n {
		t.Fatal("repeated unchanged progress")
	}
	f.finish("T1", "**完成**", false)
	p.editErr = fmt.Errorf("missing receipt")
	step(t, a)
	if _, err := a.store.db.Exec(`UPDATE outbox SET state='sending',next_attempt=0 WHERE kind='result:card'`); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	p.editErr = nil
	step(t, a)
	last := p.updates[len(p.updates)-1]
	if !last.Done || last.Failed || last.Answer != "**完成**" || len(p.opened) != 1 || len(p.sent) != 0 || f.starts != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE message='card-question' AND state='sent' AND body NOT LIKE '%private%'`) != 1 {
		t.Fatal(last, p.opened, p.sent)
	}
}

func TestCUJ_CardLostOpeningAndRejectedPatch(t *testing.T) {
	p := &cardPlatform{openErr: fmt.Errorf("lost receipt")}
	a, f := startCardTask(t, p)
	p.openErr = nil
	p.editErr = &core.DeliveryError{Code: 230099}
	f.finish("T1", "执行出错", true)
	step(t, a)
	step(t, a)
	if len(p.opened) != 2 || p.opened[0] != p.opened[1] || len(p.updates) != 1 || !p.updates[0].Failed || len(p.sent) != 1 || p.sent[0].text != p.updates[0].Answer || p.sent[0].uuid == p.opened[0] || f.starts != 1 {
		t.Fatal(p.opened, p.updates, p.sent)
	}
}

func TestCUJ_CardPreservesLeadingAttachmentAndContinuation(t *testing.T) {
	p := &cardPlatform{}
	a, f := startCardTask(t, p)
	path := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(path, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	f.finish("T1", "[文件]("+path+")后文", false)
	step(t, a)
	last := p.updates[len(p.updates)-1]
	if last.Answer != "附件见下方。" || count(t, a.store, `SELECT COUNT(*) FROM outbox m JOIN outbox r ON m.job=r.job AND m.rowid<r.rowid WHERE m.kind LIKE 'media:%' AND r.body='后文'`) != 1 {
		t.Fatal(last)
	}
}

func TestCardModelMatchesTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	if err := os.WriteFile(path, []byte(`{"type":"turn_context","payload":{"turn_id":"old","model":"company-gateway/model-a"}}
{"type":"turn_context","payload":{"turn_id":"current","model":"model-b"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if turnModel(context.Background(), path, "old") != "model-a" || turnModel(context.Background(), path, "missing") != "" {
		t.Fatal("model from a different turn")
	}
}
func TestCUJ_CardLongReplyKeepsOrder(t *testing.T) {
	p := &cardPlatform{}
	a, f := startCardTask(t, p)
	answer := strings.Repeat("大段内容", 1100)
	f.finish("T1", answer, false)
	step(t, a)
	step(t, a)
	card := p.updates[len(p.updates)-1]
	if !card.Done || len(p.sent) != 1 || card.Answer+p.sent[0].text != answer || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='media:original'`) != 1 {
		t.Fatal("lost or repeated part of long reply")
	}
}

func TestCUJ_CardRejectionDoesNotBlockOrdinaryResult(t *testing.T) {
	p := &cardPlatform{openErr: &core.DeliveryError{Code: 230099}}
	a, f := startCardTask(t, p)
	f.finish("T1", "正常回复", false)
	step(t, a)
	if len(p.opened) != 1 || len(p.sent) != 1 || p.sent[0].text != "正常回复" {
		t.Fatal(p.opened, p.sent)
	}
}

func TestCardMergedTurnHidesIntermediateSteps(t *testing.T) {
	turn := codexTurn{Items: []codexItem{{Type: "userMessage"}, {Type: "agentMessage", Phase: "commentary", Text: "unrelated"}, {Type: "userMessage"}, {Type: "commandExecution"}}}
	card := cardProgress("请求", turn)
	if len(card.Steps) > 0 || card.Tools >= 0 {
		t.Fatal(card)
	}
}
