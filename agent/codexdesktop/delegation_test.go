package codexdesktop

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func dispatchCall(tool string, start int64) codexItem {
	return codexItem{Type: "mcpToolCall", DelegationItem: &DelegationItem{
		Server: "codex_app", Tool: tool, StartedAtMs: start, Status: "completed",
		Arguments: json.RawMessage(`{"threadId":"child","prompt":"检查 a & b"}`),
		Result:    json.RawMessage(`{"content":[{"type":"text","text":"{\"threadId\":\"child\",\"hostId\":\"local\"}"}]}`),
	}}
}

func childTurn(tool string, start int64) codexTurn {
	return codexTurn{ID: "child-turn", Status: "inProgress", StartedAt: start / 1000, Items: []codexItem{
		{Type: "functionCallOutput", DelegationItem: &DelegationItem{Name: tool, Namespace: "codex_app", StartedAtMs: start + 1, Output: `<codex_delegation><source_thread_id>T1</source_thread_id><input>检查 a &amp; b</input></codex_delegation>`}},
		{Type: "agentMessage", Phase: "commentary", Text: "正在检查"},
		{Type: "commandExecution"},
	}}
}

func TestCUJ_DelegatedCardFollowsOnlyDispatchedTurn(t *testing.T) {
	for _, tool := range []string{"create_thread", "send_message_to_thread"} {
		t.Run(tool, func(t *testing.T) {
			p := &cardPlatform{}
			a, f := startCardTask(t, p)
			now := time.Now().UnixMilli()
			f.mu.Lock()
			parent := &f.threads["T1"].turns[0]
			parent.Items = append(parent.Items, dispatchCall(tool, now))
			f.threads["child"] = &fakeThread{}
			f.mu.Unlock()
			f.finish("T1", "已派发。[执行会话](codex://threads/child)", false)
			step(t, a)
			last := p.updates[len(p.updates)-1]
			if last.Done || last.Dispatch != tool || last.StartedAt != 0 {
				t.Fatal(last)
			}
			step(t, a) // The child has not yet written its history.
			f.mu.Lock()
			f.threads["child"].turns = []codexTurn{childTurn(tool, now)}
			f.mu.Unlock()
			step(t, a)
			last = p.updates[len(p.updates)-1]
			if last.Done || last.Tools != 1 || last.Steps[0] != "正在检查" {
				t.Fatal(last)
			}
			if err := a.store.recover(); err != nil {
				t.Fatal(err)
			}
			a.watch = newWatchState()
			f.finish("child", "检查结果", false)
			f.mu.Lock()
			f.threads["child"].turns = append(f.threads["child"].turns, codexTurn{ID: "another-turn", Status: "completed", CompletedAt: now / 1000, Items: []codexItem{{Type: "agentMessage", Phase: "final_answer", Text: "不相关的结果"}}})
			f.mu.Unlock()
			step(t, a)
			last = p.updates[len(p.updates)-1]
			if !last.Done || last.Answer != "检查结果" || last.Dispatch == "" || f.starts != 1 || len(p.opened) != 1 || len(p.sent) != 0 {
				t.Fatal(last, p.opened, p.sent)
			}
			if count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T1' AND turn='turn1' AND state='finished'`) != 1 || count(t, a.store, `SELECT count(*) FROM binding_threads WHERE thread='child'`) != 0 {
				t.Fatal("child changed original binding or job")
			}
		})
	}
}

func TestCUJ_LinkAndMultipleDispatchesRemainOrdinaryReplies(t *testing.T) {
	for _, n := range []int{0, 2} {
		p := &cardPlatform{}
		a, f := startCardTask(t, p)
		f.mu.Lock()
		parent := &f.threads["T1"].turns[0]
		for range n {
			parent.Items = append(parent.Items, dispatchCall("create_thread", 1))
		}
		f.mu.Unlock()
		f.finish("T1", "[青柚](codex://threads/child) 已完成。[报告](https://example.com)\n\n::created-thread{threadId=\"child\"}", false)
		step(t, a)
		last := p.updates[len(p.updates)-1]
		if !last.Done || last.Dispatch != "" || last.Answer != "青柚 已完成。[报告](https://example.com)" || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='media:original'`) != 0 {
			t.Fatal(last)
		}
	}
}

func TestDelegationRejectsUnrelatedInput(t *testing.T) {
	d := delegation{Tool: "create_thread", StartedAtMs: 1000, PromptHash: digest([]byte("检查 a & b"))}
	turn := childTurn(d.Tool, 1000)
	if !d.matches("T1", turn) || d.matches("another", turn) || d.matches("T1", childTurn(d.Tool, 800)) || d.matches("T1", childTurn("send_message_to_thread", 1000)) {
		t.Fatal("wrong source or call")
	}
	turn.Items = append(turn.Items, codexItem{Type: "userMessage"})
	if d.matches("T1", turn) {
		t.Fatal("merged another request")
	}
	d.PromptHash = digest([]byte("different"))
	if d.matches("T1", childTurn(d.Tool, 1000)) {
		t.Fatal("wrong input")
	}
	var item codexItem
	if err := json.Unmarshal([]byte(`{"type":"agentMessage","text":"ok","startedAtMs":10}`), &item); err != nil || item.Text != "ok" {
		t.Fatal(err, item)
	}
}
func TestCUJ_AmbiguousFollowupAsksForTaskName(t *testing.T) {
	p := &cardPlatform{}
	a, f := startCardTask(t, p)
	now := time.Now().UnixMilli()
	tool := "send_message_to_thread"
	f.mu.Lock()
	parent := &f.threads["T1"].turns[0]
	parent.Items = append(parent.Items, dispatchCall(tool, now))
	one, two := childTurn(tool, now), childTurn(tool, now+30)
	two.ID = "other"
	f.threads["child"] = &fakeThread{turns: []codexTurn{one, two}}
	f.mu.Unlock()
	f.finish("T1", "[任务](codex://threads/child)", false)
	step(t, a)
	step(t, a)
	last := p.updates[len(p.updates)-1]
	if !last.TrackingLost || !last.Done || !strings.Contains(last.Answer, "任务名") || last.StepCount != 0 || len(p.sent) > 0 {
		t.Fatal(last)
	}
}

func TestCUJ_DelegationFallbackOmitsDesktopLink(t *testing.T) {
	p := &cardPlatform{}
	a, f := startCardTask(t, p)
	now := time.Now().UnixMilli()
	f.mu.Lock()
	parent := &f.threads["T1"].turns[0]
	parent.Items = append(parent.Items, dispatchCall("create_thread", now))
	f.threads["child"] = &fakeThread{turns: []codexTurn{childTurn("create_thread", now)}}
	f.mu.Unlock()
	f.finish("T1", "[青柚](codex://threads/child)", false)
	step(t, a)
	// Simulate a persisted receipt from an earlier Brodge version.
	if _, err := a.store.db.Exec(`UPDATE outbox SET body=json_set(body,'$.Dispatch','[青柚](codex://threads/child)') WHERE kind='card'`); err != nil {
		t.Fatal(err)
	}
	f.finish("child", "核对完成。", false)
	p.editErr = &core.DeliveryError{Code: 230099}
	step(t, a)
	step(t, a)
	if len(p.sent) != 1 || p.sent[0].text != "核对完成。" {
		t.Fatal(p.sent)
	}
}
