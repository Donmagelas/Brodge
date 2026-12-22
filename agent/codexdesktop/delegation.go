package codexdesktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Desktop records the call on the parent and a codex_delegation input on
// the child. Only these two item shapes participate in routing.
type DelegationItem struct {
	Server      string          `json:"server,omitempty"`
	Tool        string          `json:"tool,omitempty"`
	Status      string          `json:"status,omitempty"`
	StartedAtMs int64           `json:"startedAtMs,omitempty"`
	Arguments   json.RawMessage `json:"arguments,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Namespace   string          `json:"namespace,omitempty"`
	Name        string          `json:"name,omitempty"`
	Output      string          `json:"output,omitempty"`
}

func isDispatch(tool string) bool {
	return tool == "create_thread" || tool == "send_message_to_thread"
}

func decodeDelegationItem(data []byte) *DelegationItem {
	var item DelegationItem
	if json.Unmarshal(data, &item) != nil {
		return nil
	}
	if (item.Server == "codex_app" && isDispatch(item.Tool)) || (item.Namespace == "codex_app" && isDispatch(item.Name)) {
		return &item
	}
	return nil
}

// Keep the original binding and turn intact. A worker restart resumes the
// read-only lookup, never the create_thread or send_message_to_thread call.
type delegation struct {
	Thread, Turn, Tool, PromptHash string
	StartedAtMs                    int64
}

func dispatchFor(j job, t codexTurn) (delegation, bool) {
	var call *DelegationItem
	users := 0
	for _, item := range t.Items {
		switch item.Type {
		case "userMessage":
			users++
			if item.ClientID != j.ClientMessage || len(item.Content) == 0 || !strings.HasPrefix(item.Content[0].Text, privateRoutingContext) {
				return delegation{}, false
			}
		case "mcpToolCall":
			if item.DelegationItem == nil || item.Server != "codex_app" || !isDispatch(item.Tool) || item.Status != "completed" {
				continue
			}
			if call != nil {
				return delegation{}, false
			}
			call = item.DelegationItem
		}
	}
	if call == nil || users != 1 || call.StartedAtMs <= 0 {
		return delegation{}, false
	}
	var origin core.ConversationOrigin
	if json.Unmarshal([]byte(j.Source), &origin) != nil || origin.ChatType != "p2p" || originKey(origin) != j.Origin {
		return delegation{}, false
	}
	var args struct{ Prompt, ThreadID, HostID string }
	var result struct{ Content []struct{ Type, Text string } }
	var receipt struct{ ThreadID, HostID string }
	if json.Unmarshal(call.Arguments, &args) != nil || args.Prompt == "" {
		return delegation{}, false
	}
	if json.Unmarshal(call.Result, &result) != nil || len(result.Content) != 1 || result.Content[0].Type != "text" {
		return delegation{}, false
	}
	if json.Unmarshal([]byte(result.Content[0].Text), &receipt) != nil || !idPattern.MatchString(receipt.ThreadID) || receipt.ThreadID == j.Thread {
		return delegation{}, false
	}
	if (receipt.HostID != "" && receipt.HostID != "local") || (args.HostID != "" && args.HostID != "local") {
		return delegation{}, false
	}
	if call.Tool == "send_message_to_thread" && args.ThreadID != receipt.ThreadID {
		return delegation{}, false
	}
	return delegation{Thread: receipt.ThreadID, Tool: call.Tool, PromptHash: digest([]byte(args.Prompt)), StartedAtMs: call.StartedAtMs}, true
}

func (a *Agent) beginDelegation(j job, t codexTurn) (bool, error) {
	d, ok := dispatchFor(j, t)
	if !ok {
		return false, nil
	}
	result := classify(t)
	link := "codex://threads/" + d.Thread
	if result.Category != "" || !strings.Contains(readableFinal(result.Text), link) || artifactLink.MatchString(result.Text) {
		return false, nil
	}
	if len(strings.TrimSpace(desktopDirective.ReplaceAllString(result.Text, ""))) > 1800 {
		return false, nil
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var body string
	err = tx.QueryRow(`SELECT body FROM outbox WHERE job=? AND kind='card' AND state IN ('ready','uncertain','sent')`, j.ID).Scan(&body)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var previous core.ConversationCard
	if err = json.Unmarshal([]byte(body), &previous); err != nil {
		return false, err
	}
	card := core.ConversationCard{Title: previous.Title, Dispatch: d.Tool}
	if _, err = tx.Exec(`UPDATE jobs SET delegation=?,turn=?,state='running',error='' WHERE id=?`, marshal(d), t.ID, j.ID); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE outbox SET body=?, state='ready',next_attempt=0,first_attempt=CASE WHEN message='' THEN first_attempt ELSE 0 END WHERE job=? AND kind='card'`, marshal(card), j.ID); err != nil {
		return false, err
	}
	delete(a.watch.cardRead, j.ID)
	return true, tx.Commit()
}

func (d delegation) matches(parent string, t codexTurn) bool {
	if t.ID == "" || (d.Turn != "" && d.Turn != t.ID) || len(t.Items) == 0 {
		return false
	}
	first := t.Items[0]
	if first.Type != "functionCallOutput" || first.DelegationItem == nil || first.Namespace != "codex_app" || first.Name != d.Tool || first.StartedAtMs < d.StartedAtMs {
		return false
	}
	// A merged input could contain an unrelated Desktop or IM request.
	for _, item := range t.Items[1:] {
		if item.Type == "userMessage" || (item.Type == "functionCallOutput" && item.DelegationItem != nil) {
			return false
		}
	}
	var input struct {
		XMLName xml.Name `xml:"codex_delegation"`
		Parent  string   `xml:"source_thread_id"`
		Prompt  string   `xml:"input"`
	}
	return xml.Unmarshal([]byte(first.Output), &input) == nil && input.Parent == parent && digest([]byte(input.Prompt)) == d.PromptHash
}

func (a *Agent) watchDelegation(ctx context.Context, j job) error {
	var d delegation
	if err := json.Unmarshal([]byte(j.Delegation), &d); err != nil {
		return err
	}
	m := readDesktopMetadata(ctx, a.metadataRoot, []string{d.Thread}, nil)[d.Thread]
	// An unchanged rollout needs only a summary check for completion.
	if d.Turn != "" && !m.modified.IsZero() && m.modified.Equal(a.watch.cardRead[j.ID]) && j.Error == "" {
		page, err := a.codex.turnPage(ctx, d.Thread, "", 1, false, false)
		if err != nil {
			return a.readFailed([]job{j}, err)
		}
		if len(page.Data) == 1 && page.Data[0].ID == d.Turn && page.Data[0].CompletedAt == 0 {
			if err := a.refreshCard(ctx, j, page.Data[0], m); err != nil {
				return err
			}
			return a.checkStalled(j, m.modified)
		}
	}
	// New tasks start in turn one. For a follow-up, page back to the
	// dispatch time, stopping at its pinned ID on subsequent reads.
	t, superseded, ambiguous, err := a.findDelegatedTurn(ctx, j.Thread, d)
	if err != nil {
		return a.readFailed([]job{j}, err)
	}
	delete(a.watch.readFail, j.ID)
	if ambiguous {
		return a.finishResult(j, "有多条执行记录符合这次派单。请在这里发任务名和要核对的内容，我来查结果。", "dispatch-ambiguous")
	}
	if t.ID == "" {
		if d.Turn == "" && time.Since(time.UnixMilli(d.StartedAtMs)) < 2*time.Minute {
			return nil
		}
		return a.finishResult(j, "已派发，暂时没找到对应的执行记录。稍后可以在这里用任务名问进度。", "dispatch-unmatched")
	}
	if d.Turn == "" {
		d.Turn = t.ID
		if _, err = a.store.db.Exec(`UPDATE jobs SET delegation=? WHERE id=?`, marshal(d), j.ID); err != nil {
			return err
		}
	}
	if err = a.refreshCard(ctx, j, t, m); err != nil {
		return err
	}
	return a.watchTurn(j, t, superseded, threadActivity(m, []codexTurn{t}))
}

func (a *Agent) findDelegatedTurn(ctx context.Context, parent string, d delegation) (match codexTurn, superseded, ambiguous bool, err error) {
	creating := d.Tool == "create_thread"
	cursor := ""
	for {
		page, err := a.codex.turnPage(ctx, d.Thread, cursor, 1, true, creating)
		if err != nil || len(page.Data) == 0 {
			return match, superseded, false, err
		}
		t := page.Data[0]
		if d.matches(parent, t) {
			if match.ID != "" {
				return codexTurn{}, false, true, nil
			}
			match = t
			superseded = cursor != "" || (creating && page.NextCursor != "")
		}
		beforeDispatch := t.StartedAt > 0 && t.StartedAt < d.StartedAtMs/1000
		if creating || t.ID == d.Turn || page.NextCursor == "" || page.NextCursor == cursor || beforeDispatch {
			return match, superseded, false, nil
		}
		cursor = page.NextCursor
	}
}
