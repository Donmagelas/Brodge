package codexdesktop

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type wire = map[string]any

type fakeQueued struct {
	id, client string
	input      []codexInput
}

type fakeThread struct {
	turns    []codexTurn // oldest first
	queue    []fakeQueued
	unloaded bool   // Desktop takes queued messages only for a loaded conversation
	archived bool   // Codex still reads its history but rejects queue requests
	refuse   string // method that Codex rejects for this conversation
}

// fakeCodex is the codex app-server boundary: Brodge's queue and history
// requests on one side, and the Desktop that runs queued messages on the other.
type fakeCodex struct {
	mu               sync.Mutex
	threads          map[string]*fakeThread
	starts, adds     int
	wakes, launches  int
	methods          []string
	dropAdd          bool          // apply a queue add, then lose its response
	slowFull         time.Duration // time to answer a full turn read
	slowQueue        time.Duration // time to answer a queue read
	serverRequest    bool          // send one server-initiated request after initialize
	declinedRequests int
}

func newFake(t *testing.T) *fakeCodex {
	t.Helper()
	return &fakeCodex{threads: map[string]*fakeThread{"T1": {}, "T2": {}}}
}

func uiThread(thread, prompt string) *fakeThread {
	return &fakeThread{turns: []codexTurn{{ID: "ui-turn-" + thread, Status: "inProgress", StartedAt: time.Now().Unix(), Items: []codexItem{{Type: "userMessage", ClientID: "ui-message-" + thread, Content: []codexInput{{Type: "text", Text: prompt}}}}}}}
}

func (f *fakeCodex) launch(string) (io.WriteCloser, io.ReadCloser, func(), error) {
	f.mu.Lock()
	f.launches++
	f.mu.Unlock()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go f.serve(inR, outW)
	return inW, outR, func() { inW.Close(); outR.Close() }, nil
}

func (f *fakeCodex) serve(in *io.PipeReader, out *io.PipeWriter) {
	defer in.Close()
	defer out.Close()
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Error  *rpcError       `json:"error"`
		}
		if json.Unmarshal(line, &m) != nil {
			return
		}
		if m.Method == "" {
			if m.Error != nil {
				f.mu.Lock()
				f.declinedRequests++
				f.mu.Unlock()
			}
			continue
		}
		if len(m.ID) == 0 {
			continue // notification
		}
		result, rpcErr, drop := f.handle(m.Method, m.Params)
		if drop {
			return
		}
		response := wire{"id": m.ID}
		if rpcErr != nil {
			response["error"] = rpcErr
		} else {
			response["result"] = result
		}
		b, _ := json.Marshal(response)
		if _, err = out.Write(append(b, '\n')); err != nil {
			return
		}
		f.mu.Lock()
		ask := m.Method == "initialize" && f.serverRequest
		f.serverRequest = false
		f.mu.Unlock()
		if ask {
			b, _ = json.Marshal(wire{"id": "server-1", "method": "item/commandExecution/requestApproval", "params": wire{}})
			_, _ = out.Write(append(b, '\n'))
		}
	}
}

func (f *fakeCodex) handle(method string, raw json.RawMessage) (any, *rpcError, bool) {
	var p struct {
		ThreadID string       `json:"threadId"`
		Input    []codexInput `json:"input"`
		Client   string       `json:"clientUserMessageId"`
		Limit    int          `json:"limit"`
		Sort     string       `json:"sortDirection"`
		Cursor   string       `json:"cursor"`
		View     string       `json:"itemsView"`
	}
	_ = json.Unmarshal(raw, &p)
	f.mu.Lock()
	defer f.mu.Unlock()
	if p.View == "full" {
		time.Sleep(f.slowFull)
	}
	if method == "thread/queue/list" {
		time.Sleep(f.slowQueue)
	}
	f.methods = append(f.methods, method)
	if method == "initialize" {
		return wire{"userAgent": "fake-codex"}, nil, false
	}
	th := f.threads[p.ThreadID]
	if th == nil {
		return nil, &rpcError{Code: -32600, Message: "thread not found: " + p.ThreadID}, false
	}
	if th.archived && strings.HasPrefix(method, "thread/queue/") {
		return nil, &rpcError{Code: -32600, Message: "thread " + p.ThreadID + " is archived"}, false
	}
	if method == th.refuse {
		return nil, &rpcError{Code: -32000, Message: "Server overloaded; retry later."}, false
	}
	switch method {
	case "thread/queue/add":
		f.adds++
		th.queue = append(th.queue, fakeQueued{id: fmt.Sprintf("q%d", f.adds), client: p.Client, input: p.Input})
		f.drainLocked(p.ThreadID)
		return wire{"queuedSubmission": wire{"id": fmt.Sprintf("q%d", f.adds)}}, nil, f.dropAdd
	case "thread/queue/list":
		data := []wire{}
		for _, q := range th.queue {
			data = append(data, wire{"id": q.id, "clientUserMessageId": q.client})
		}
		return wire{"data": data, "nextCursor": nil}, nil, false
	case "thread/turns/list":
		turns := append([]codexTurn(nil), th.turns...)
		if p.Sort != "asc" {
			for i, j := 0, len(turns)-1; i < j; i, j = i+1, j-1 {
				turns[i], turns[j] = turns[j], turns[i]
			}
		}
		start, _ := strconv.Atoi(p.Cursor)
		end := min(start+p.Limit, len(turns))
		next := ""
		if end < len(turns) {
			next = strconv.Itoa(end)
		}
		b, _ := json.Marshal(turns[start:end])
		var copied []codexTurn
		_ = json.Unmarshal(b, &copied)
		return wire{"data": copied, "nextCursor": next}, nil, false
	}
	return nil, &rpcError{Code: -32601, Message: "method not found"}, false
}

// drainLocked starts the next queued message when the conversation is loaded
// and its latest turn has completed, as Desktop does.
func (f *fakeCodex) drainLocked(thread string) {
	th := f.threads[thread]
	if th == nil || th.unloaded || len(th.queue) == 0 {
		return
	}
	if n := len(th.turns); n > 0 && th.turns[n-1].CompletedAt == 0 {
		return
	}
	q := th.queue[0]
	th.queue = th.queue[1:]
	f.starts++
	th.turns = append(th.turns, codexTurn{ID: fmt.Sprintf("turn%d", f.starts), Status: "inProgress", StartedAt: time.Now().Unix(), Items: []codexItem{{Type: "userMessage", ClientID: q.client, Content: q.input}}})
}

func (f *fakeCodex) wake(_ context.Context, thread string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wakes++
	if th := f.threads[thread]; th != nil {
		th.unloaded = false
		f.drainLocked(thread)
	}
	return nil
}

// finish completes the latest turn with a final answer, then Desktop takes
// the next queued message.
func (f *fakeCodex) finish(thread, text string, nativeError bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	th := f.threads[thread]
	t := &th.turns[len(th.turns)-1]
	t.Status = "completed"
	t.CompletedAt = time.Now().Unix()
	t.Items = append(t.Items, codexItem{Type: "agentMessage", Phase: "final_answer", Text: text})
	if nativeError {
		t.Status = "failed"
		t.Error = json.RawMessage(`{"message":"content_filter; stream disconnected before completion"}`)
	}
	f.drainLocked(thread)
}

func (f *fakeCodex) ids(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.threads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

type fakePlatform struct {
	mu      sync.Mutex
	sent    []delivery
	failure error
}
type delivery struct {
	o          core.ConversationOrigin
	uuid, text string
}

func (p *fakePlatform) AcceptConversationOrigin(core.ConversationOrigin) bool { return true }

func (p *fakePlatform) Name() string                    { return "feishu" }
func (p *fakePlatform) Start(core.MessageHandler) error { return nil }
func (p *fakePlatform) Stop() error                     { return nil }
func (p *fakePlatform) ReplyConversation(_ context.Context, o core.ConversationOrigin, id, text string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, delivery{o, id, text})
	if p.failure != nil {
		return "", p.failure
	}
	return "bot-" + id, nil
}

// testCodexPath is any existing file: the fake launcher never executes it.
func testCodexPath(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func testAgent(t *testing.T, f *fakeCodex) *Agent {
	t.Helper()
	a, err := New(map[string]any{"language": "zh", "allowed_threads": []string{"T1", "T2"}, "state_dir": filepath.Join(t.TempDir(), "state"), "codex": testCodexPath(t)})
	if err != nil {
		t.Fatal(err)
	}
	a.codex.launch = f.launch
	a.codex.timeout = time.Second
	a.metadataRoot = t.TempDir()
	a.wakeThread = f.wake // Unit tests must never touch the user's Desktop.
	a.creationIndex = f.ids
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		return nil, fmt.Errorf("test-ui-unavailable")
	}
	t.Cleanup(func() { _ = a.Stop() })
	return a
}
func incoming(actor, chat, id, body string) *core.Message {
	o := core.ConversationOrigin{AppID: "app", Tenant: "tenant", Actor: actor, ChatID: chat, ChatType: "p2p", MessageID: id}
	return &core.Message{SessionKey: chat + ":" + actor, Content: body, MessageID: id, Platform: "feishu", ConversationOrigin: &o}
}
func accept(t *testing.T, a *Agent, p core.Platform, msg *core.Message) {
	t.Helper()
	if err := a.HandleConversation(context.Background(), p, msg); err != nil {
		t.Fatal(err)
	}
	if err := a.consumeInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func step(t *testing.T, a *Agent) {
	t.Helper()
	if err := a.step(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func count(t *testing.T, s *store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// age backdates every recorded failure, as if it had lasted that long.
func age(failures map[string]failure, elapsed time.Duration) {
	for key, f := range failures {
		f.since = time.Now().Add(-elapsed)
		failures[key] = f
	}
}

type fakeDraft struct {
	submit func() error
	closed bool
}

func (d *fakeDraft) Submit(context.Context) error { return d.submit() }
func (d *fakeDraft) Close()                       { d.closed = true }

func TestCUJ_PairBeforeBindingAndSwitchExistingChats(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	o := *incoming("A", "DM", "pair", "code").ConversationOrigin
	if err := a.BindPairedConversation(context.Background(), p, o, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "pair", "secret-pair-code")); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM inbox WHERE state='paired'`) != 1 {
		t.Fatal("pair not registered")
	}
	if err := a.BindConversation(context.Background(), originKey(o), "codex://threads/T1?hostId=local"); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, incoming("A", "DM", "bind2", "/bind T2"))
	accept(t, a, p, incoming("A", "DM", "list", "/list"))
	accept(t, a, p, incoming("A", "DM", "switch", "/switch T1"))
	accept(t, a, p, incoming("A", "DM", "current", "/current"))
	accept(t, a, p, incoming("A", "DM", "new", "/new"))
	for i := 0; i < 4; i++ {
		step(t, a)
	}
	if count(t, a.store, `SELECT count(*) FROM jobs`) != 0 || f.starts != 0 {
		t.Fatal("command or pairing submitted a model turn")
	}
	var listReply, current string
	for _, r := range p.sent {
		if r.o.MessageID == "list" {
			listReply = r.text
		}
		if r.o.MessageID == "current" {
			current = r.text
		}
	}
	if !strings.Contains(listReply, "T1") || !strings.Contains(listReply, "▶ T2") || !strings.Contains(current, "T1") {
		t.Fatal("list or current did not track switching")
	}
	if count(t, a.store, `SELECT count(*) FROM binding_threads`) != 2 {
		t.Fatal("switch discarded previous conversation")
	}
}

func TestCUJ_CommandTitlesReflectDesktopRenameAndKeepIDSwitching(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(a.metadataRoot, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE threads(id TEXT,title TEXT,name TEXT,rollout_path TEXT);
		INSERT INTO threads VALUES('T1','原始首条问题','需求与工单 (2)',''),('T2','回应问候',NULL,''),('T3','其他入口的会话',NULL,'')`); err != nil {
		t.Fatal(err)
	}
	o := *incoming("A", "DM", "pair", "").ConversationOrigin
	if err := a.BindPairedConversation(ctx, p, o, "T1"); err != nil {
		t.Fatal(err)
	}
	command := func(id, text string) string {
		t.Helper()
		before := len(p.sent)
		accept(t, a, p, incoming("A", "DM", id, text))
		step(t, a)
		if len(p.sent) != before+1 || p.sent[before].o.MessageID != id {
			t.Fatal("command reply missing or delivered to another message")
		}
		return p.sent[before].text
	}
	if got := command("bind2", "/bind T2"); got != "已绑定 Codex 会话：回应问候" {
		t.Fatal(got)
	}
	firstList := command("list", "/list")
	for _, want := range []string{"需求与工单 (2)\n/switch T1", "▶ 回应问候\n/switch T2", "当前 Codex 会话：回应问候"} {
		if !strings.Contains(firstList, want) {
			t.Fatalf("list missing %q: %s", want, firstList)
		}
	}
	if strings.Contains(firstList, "T3") || strings.Contains(firstList, "其他入口") || strings.Contains(firstList, "原始首条问题") {
		t.Fatal("unlinked conversation or stale title leaked")
	}
	if strings.Contains(firstList, "`") {
		t.Fatal("literal Markdown punctuation would be copied into switch commands")
	}
	if got := command("current", "/current"); got != "当前 Codex 会话：回应问候" {
		t.Fatal(got)
	}
	if got := command("switch1", "/switch T1"); got != "已绑定 Codex 会话：需求与工单 (2)" {
		t.Fatal(got)
	}
	// A fresh name is read for new commands; a retry keeps its persisted reply.
	if _, err := db.Exec(`UPDATE threads SET name='同名的新标题' WHERE id IN ('T1','T2')`); err != nil {
		t.Fatal(err)
	}
	if got := command("renamed", "/current"); got != "当前 Codex 会话：同名的新标题" {
		t.Fatal(got)
	}
	duplicateList := command("same-names", "/list")
	if !strings.Contains(duplicateList, "▶ 同名的新标题\n/switch T1") || !strings.Contains(duplicateList, "同名的新标题\n/switch T2") {
		t.Fatal("duplicate titles lost their distinct switch commands")
	}
	command("switch2", "/switch T2")
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=? AND thread='T2'`, originKey(o)) != 1 {
		t.Fatal("duplicate title changed switch target")
	}
	var persisted string
	if err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE job='ingress:app:tenant:list' AND kind='reply'`).Scan(&persisted); err != nil || persisted != firstList {
		t.Fatal("renaming rewrote an already queued reply", err)
	}
	before := len(p.sent)
	accept(t, a, p, incoming("A", "DM", "list", "/list"))
	step(t, a)
	if len(p.sent) != before {
		t.Fatal("duplicate command delivered another reply")
	}
	a.metadataRoot = t.TempDir()
	if got := command("missing-index", "/current"); got != "当前 Codex 会话：T2" {
		t.Fatal("missing title prevented identification", got)
	}
	if err := a.UnbindConversation(ctx, originKey(o), "T2"); err != nil {
		t.Fatal(err)
	}
	got := command("no-current", "/list")
	if !strings.Contains(got, "/switch T1") || !strings.Contains(got, "尚未绑定") || strings.Contains(got, "当前 Codex 会话：") {
		t.Fatal("unbound list invented a current conversation", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs`) != 0 {
		t.Fatal("displaying or switching titles submitted a model turn")
	}
}

func TestCUJ_FirstCreationFollowupsAndOriginalSource(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	prepares, sends := 0, 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		prepares++
		return &fakeDraft{submit: func() error {
			sends++
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt+"\n") // Actual Desktop contenteditable serialization.
			f.mu.Unlock()
			return nil
		}}, nil
	}
	first := incoming("A", "DM", "first", "remember pine47")
	for _, m := range []*core.Message{first, first, incoming("A", "DM", "second", "recall"), incoming("A", "DM", "third", "increment")} {
		if err := a.HandleConversation(context.Background(), p, m); err != nil {
			t.Fatal(err)
		}
	}
	step(t, a)
	if prepares != 1 || sends != 1 || f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs WHERE turn='ui-turn-T3' AND state='running'`) != 1 {
		t.Fatal("creation sent the first input twice or failed to adopt it")
	}
	step(t, a)
	if f.starts != 0 {
		t.Fatal("second input overtook first turn")
	}
	f.finish("T3", "remembered", false)
	step(t, a)
	step(t, a)
	if f.starts != 1 {
		t.Fatal("second input did not continue created chat")
	}
	f.finish("T3", "pine47", false)
	step(t, a)
	step(t, a)
	if f.starts != 2 {
		t.Fatal("third input did not continue created chat")
	}
	f.finish("T3", "pine48", false)
	step(t, a)
	if prepares != 1 || sends != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T3' AND state='finished'`) != 3 {
		t.Fatal("incorrect creation/followup count")
	}
	for _, r := range p.sent {
		if r.o.ChatID != "DM" || r.o.Actor != "A" {
			t.Fatal("result left original source")
		}
	}
	if len(p.sent) != 3 {
		t.Fatalf("got %d replies", len(p.sent))
	}
}

func TestCUJ_CreationUnknownSendRecoversWithoutResending(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	sends := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			sends++
			return fmt.Errorf("desktop-draft-still-shown-after-send")
		}}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	id := "ingress:app:tenant:first"
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE id=? AND state='create_verifying'`, id) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE job=?`, id) != 0 {
		t.Fatal("unknown send was not kept for quiet reconciliation")
	}
	if err := a.RetryConversationCreation(context.Background(), id, ""); err == nil {
		t.Fatal("unknown send retried")
	}
	if err := a.RetryConversationCreation(context.Background(), id, "T1"); err == nil {
		t.Fatal("unrelated existing chat adopted")
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	// Desktop writes the conversation after the composer stopped answering.
	f.mu.Lock()
	f.threads["T3"] = uiThread("T3", "original")
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T3'`) != 1 {
		t.Fatal("sent conversation was not discovered")
	}
	f.finish("T3", "result", false)
	step(t, a)
	if sends != 1 || f.starts != 0 || f.adds != 0 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND thread='T3'`) != 1 {
		t.Fatal("recovery resubmitted original")
	}
}

func TestCUJ_CreationWaitsForFirstTurnEvidenceWithoutResending(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	sends := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			sends++
			f.mu.Lock()
			f.threads["T3"] = &fakeThread{} // Desktop indexed it before writing the first turn.
			f.mu.Unlock()
			return nil
		}}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_verifying'`) != 1 || count(t, a.store, `SELECT count(*) FROM bindings`) != 0 {
		t.Fatal("empty initial snapshot was adopted or stopped evidence recovery")
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.threads["T3"] = uiThread("T3", "original")
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T3'`) != 1 {
		t.Fatal("first turn evidence not adopted")
	}
	f.finish("T3", "result", false)
	step(t, a)
	if sends != 1 || f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND thread='T3'`) != 1 {
		t.Fatal("evidence recovery resubmitted or lost first turn")
	}
}

func TestCUJ_CreationBeforeSendFailureAndOtherEntryProgress(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	prepares := 0
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		prepares++
		return nil, fmt.Errorf("permission-required")
	}
	accept(t, a, p, incoming("A", "DM", "first", "first"))
	step(t, a)
	for i := 0; i < 2; i++ {
		step(t, a)
	}
	if prepares != 1 {
		t.Fatal("failed preparation repeated UI actions")
	}
	accept(t, a, p, incoming("A", "GROUP", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "GROUP", "group-input", "group"))
	step(t, a)
	if f.starts != 1 {
		t.Fatal("failed creation blocked unrelated bound chat")
	}
	id := "ingress:app:tenant:first"
	if err := a.RetryConversationCreation(context.Background(), id, ""); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if prepares != 2 {
		t.Fatal("explicit safe retry not processed")
	}
	// Retry again; Brodge stops while preparing the draft.
	if err := a.RetryConversationCreation(context.Background(), id, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.db.Exec(`UPDATE jobs SET state='create_preparing' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE id=? AND state='create_failed'`, id) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE job=? AND kind=? AND body LIKE '%准备新建会话时停止%'`, id, noticeCreationFailed) != 1 {
		t.Fatal("preparing recovery unsafe or not reported")
	}
	if _, err := a.store.db.Exec(`UPDATE jobs SET state='create_sending' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE id=? AND state='create_verifying'`, id) != 1 || a.RetryConversationCreation(context.Background(), id, "") == nil {
		t.Fatal("sending recovery unsafe")
	}
}

func TestCUJ_CreationAndManualBindingKeepAcceptedDestination(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt)
			f.mu.Unlock()
			return nil
		}}, nil
	}
	first := incoming("A", "DM", "first", "initial")
	if err := a.HandleConversation(context.Background(), p, first); err != nil {
		t.Fatal(err)
	}
	if err := a.BindConversation(context.Background(), originKey(*first.ConversationOrigin), "T2"); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T2'`) != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T3'`) != 1 {
		t.Fatal("creation overwrote manual binding or first input retargeted")
	}
	accept(t, a, p, incoming("A", "DM", "after", "later"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T2'`) != 1 {
		t.Fatal("later message ignored manual binding")
	}
}

func TestCUJ_CreationRevalidatesAuthorizationBeforeSend(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &scopePlatform{fakePlatform: &fakePlatform{}, allowed: true}
	sends := 0
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		p.allowed = false
		return &fakeDraft{submit: func() error { sends++; return nil }}, nil
	}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "first", "original")); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if sends != 0 || count(t, a.store, `SELECT count(*) FROM bindings`) != 0 {
		t.Fatal("revoked origin submitted UI input")
	}
}

func TestCreationDefaultShortcutsRejectRemappingAndCollisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keybindings.json")
	if err := checkCreationKeymap(path); err != nil {
		t.Fatal("absent user overrides rejected", err)
	}
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`[]`, true},
		{`[{"command":"composer.submitInBackground","key":"Command+Return"}]`, true},
		{`[{"command":"newProjectlessTask","key":null}]`, true},
		{`[{"command":"unrelated","key":"Cmd+J"}]`, true},
		{`[{"command":"composer.submitInBackground","key":null}]`, false},
		{`[{"command":"composer.submitInBackground","key":"Cmd+J"}]`, false},
		{`[{"command":"-composer.submitInBackground","key":"Cmd+Enter"}]`, false},
		{`[{"command":"other","key":"Cmd+Enter"}]`, false},
		{`invalid-json`, false},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkCreationKeymap(path); (err == nil) != tc.ok {
			t.Fatalf("body %s: %v", tc.body, err)
		}
	}
}

func TestCUJ_CreationUnknownSendAutoRecoversFromPersistentIndex(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	indexPath := filepath.Join(t.TempDir(), "desktop.sqlite")
	index, err := sql.Open("sqlite", indexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	if _, err = index.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY); INSERT INTO threads VALUES('T1'),('T2')`); err != nil {
		t.Fatal(err)
	}
	a.creationIndex = func(ctx context.Context) ([]string, error) { return readDesktopThreadIndex(ctx, indexPath) }
	sends := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			sends++
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt+"\n")
			f.mu.Unlock()
			return fmt.Errorf("desktop-draft-still-shown-after-send")
		}}, nil
	}
	m := incoming("A", "DM", "lost-link", "original")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_verifying' AND creation_seen='["T1","T2"]'`) != 1 {
		t.Fatal("creation baseline was not persisted before submission")
	}
	// Reopen the actual SQLite store; discovery must not depend on process memory.
	path := filepath.Join(a.dataDir, "bridge.sqlite")
	if err := a.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	a.store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	// Desktop indexes the conversation only now.
	if _, err := index.Exec(`INSERT INTO threads VALUES('T3')`); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T3'`) != 1 || sends != 1 || f.starts != 0 {
		t.Fatal("unknown send did not auto-bind, or submission repeated")
	}
	f.finish("T3", "first result", false)
	step(t, a)
	accept(t, a, p, incoming("A", "DM", "followup", "continue"))
	step(t, a)
	if f.starts != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T3'`) != 2 {
		t.Fatal("followup did not continue auto-discovered conversation")
	}
}

func TestCUJ_CreationDiscoveryRequiresUniqueNewFirstTurn(t *testing.T) {
	for _, scenario := range []string{"unrelated-new-thread", "two-matching-threads", "no-evidence", "unreadable-candidate", "missing-baseline", "null-baseline", "stale-persisted-thread"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFake(t)
			a := testAgent(t, f)
			p := &fakePlatform{}
			ids := []string{"T1", "T2"}
			a.creationIndex = func(context.Context) ([]string, error) { return append([]string{}, ids...), nil }
			sends := 0
			a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
				return &fakeDraft{submit: func() error {
					sends++
					f.mu.Lock()
					// An existing conversation with identical text is never a candidate.
					f.threads["T1"] = uiThread("T1", prompt)
					if scenario != "no-evidence" {
						f.threads["T3"] = uiThread("T3", prompt)
						other := "unrelated"
						if scenario == "two-matching-threads" {
							other = prompt
						}
						f.threads["T4"] = uiThread("T4", other)
						if scenario == "unreadable-candidate" {
							delete(f.threads, "T4")
						}
						ids = append(ids, "T3", "T4")
					}
					f.mu.Unlock()
					return nil
				}}, nil
			}
			if err := a.HandleConversation(context.Background(), p, incoming("A", "G", "first", "original")); err != nil {
				t.Fatal(err)
			}
			if scenario == "missing-baseline" || scenario == "null-baseline" {
				if err := a.consumeInbox(context.Background()); err != nil {
					t.Fatal(err)
				}
				raw := ""
				if scenario == "null-baseline" {
					raw = "null"
				}
				if _, err := a.store.db.Exec(`UPDATE jobs SET creation_seen=?`, raw); err != nil {
					t.Fatal(err)
				}
				// Simulate a send whose baseline was lost, without sending again.
				if _, err := a.store.db.Exec(`UPDATE jobs SET state='create_uncertain',submitted=?`, time.Now().Unix()); err != nil {
					t.Fatal(err)
				}
				sends++
			}
			step(t, a)
			if scenario == "stale-persisted-thread" {
				if _, err := a.store.db.Exec(`UPDATE jobs SET thread='T1',state='create_verifying'`); err != nil {
					t.Fatal(err)
				}
			}
			step(t, a)
			step(t, a)
			want := 0
			if scenario == "unrelated-new-thread" || scenario == "unreadable-candidate" || scenario == "stale-persisted-thread" {
				want = 1
			}
			if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T3'`) != want || count(t, a.store, `SELECT count(*) FROM bindings WHERE thread!='T3'`) != 0 || sends != 1 || f.starts != 0 || f.adds != 0 {
				t.Fatal("ambiguous/old evidence used or first message resent")
			}
		})
	}
}

func TestDesktopThreadIndexIsReadOnly(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "state_5.sqlite")
	if _, err := readDesktopThreadIndex(context.Background(), missing); err == nil {
		t.Fatal("missing Desktop index accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("read-only index probe created a database")
	}
}

func TestCUJ_RepeatedCreationRetryDoesNotQueueAnotherSubmission(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "failed", "original")); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	var id string
	if err := a.store.db.QueryRow(`SELECT id FROM jobs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := a.RetryConversationCreation(context.Background(), id, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.RetryConversationCreation(context.Background(), id, ""); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_pending'`) != 1 {
		t.Fatal("repeated retry duplicated or lost pending creation")
	}
}

func TestCUJ_FirstCreationPreservesMediaAndDoesNotResubmit(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{data: []byte("original media bytes")}
	sends := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		// A link carries text only: every attachment is referenced by its path.
		if !strings.HasPrefix(prompt, "read both\n附件 \"image.png\"：") || !strings.Contains(prompt, "\n附件 \"file.txt\"：") {
			t.Fatal("first input resources lost", prompt)
		}
		return &fakeDraft{submit: func() error {
			sends++
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt+"\n")
			f.mu.Unlock()
			return nil
		}}, nil
	}
	m := incoming("A", "DM", "first-media", "read both")
	m.Media = []core.ConversationMedia{{Kind: "image", Key: "image-key", Name: "image.png"}, {Kind: "file", Key: "file-key", Name: "file.txt"}}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.finish("T3", "both read", false)
	step(t, a)
	if p.downloads != 2 || sends != 1 || f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished'`) != 1 {
		t.Fatal("media first turn was lost or repeated")
	}
}

func TestCUJ_TwoNewGroupEntriesKeepIndependentBindings(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	sends := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		thread := "T3"
		if prompt == "group two" {
			thread = "T4"
		}
		return &fakeDraft{submit: func() error {
			sends++
			f.mu.Lock()
			f.threads[thread] = uiThread(thread, prompt)
			f.mu.Unlock()
			return nil
		}}, nil
	}
	for i, chat := range []string{"G1", "G2"} {
		prompt := "group one"
		if i == 1 {
			prompt = "group two"
		}
		m := incoming("A", chat, "first-"+chat, prompt)
		m.ConversationOrigin.ChatType = "group"
		if err := a.HandleConversation(context.Background(), p, m); err != nil {
			t.Fatal(err)
		}
	}
	step(t, a)
	step(t, a)
	if sends != 2 || count(t, a.store, `SELECT count(*) FROM bindings`) != 2 {
		t.Fatal("group creation not independent")
	}
	f.finish("T3", "group-one-result", false)
	f.finish("T4", "group-two-result", false)
	for i := 0; i < 3; i++ {
		step(t, a)
	}
	for _, r := range p.sent {
		if r.text == "group-one-result" && r.o.ChatID != "G1" || r.text == "group-two-result" && r.o.ChatID != "G2" {
			t.Fatal("cross-group result")
		}
	}
	accept(t, a, p, incoming("A", "G2", "cross-switch", "/switch T3"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=? AND thread='T4'`, originKey(*incoming("A", "G2", "x", "").ConversationOrigin)) != 1 {
		t.Fatal("foreign group thread was switched")
	}
}

func TestCUJ_ManualFallbackKeepsPrimaryUntilSelected(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	msg := func(id, body string) *core.Message { return incoming("A", "DM", id, body) }
	key := originKey(*msg("", "").ConversationOrigin)
	accept(t, a, p, msg("bind", "/bind T1"))
	if err := a.SetConversationFallback(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T1' AND revision=1`) != 1 || f.adds != 0 {
		t.Fatal("registration changed the active chat or sent a prompt")
	}
	accept(t, a, p, msg("work", "发周报"))
	step(t, a)
	f.finish("T1", "", false)
	f.mu.Lock()
	f.threads["T1"].turns[0].Error = json.RawMessage(`{"message":"invalid_encrypted_content"}`)
	f.mu.Unlock()
	step(t, a)
	var errorMessage string
	if err := a.store.db.QueryRow(`SELECT o.message FROM outbox o JOIN jobs j ON o.job=j.id WHERE j.error='history-incompatible' AND o.kind='result' AND o.state='sent' AND instr(o.body,'/fallback')>0`).Scan(&errorMessage); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T1' AND revision=1`) != 1 {
		t.Fatal("failure switched primary automatically")
	}
	accept(t, a, p, msg("already-queued", "旧会话的另一件事"))
	command := msg("fallback", "/fallback")
	follow := msg("recover", "先查邮件是否已发出")
	follow.ConversationOrigin.ParentID = errorMessage
	for _, m := range []*core.Message{command, command, follow} {
		if err := a.HandleConversation(ctx, p, m); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		step(t, a)
	}
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T2' AND revision=2`) != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T1'`) != 2 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T2' AND prompt LIKE '%发周报%' AND prompt LIKE '%先查邮件%'`) != 1 || f.adds != 3 {
		t.Fatal("misrouted, duplicated or lost work")
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='reply' AND body LIKE '%1 条未结束%' AND body LIKE '%/switch T1%'`) != 1 {
		t.Fatal("missing old pending work or return command")
	}
	accept(t, a, p, msg("again", "/fallback"))
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE revision=2 AND thread='T2'`) != 1 {
		t.Fatal("second command changed active binding")
	}
	accept(t, a, p, msg("back", "/switch T1"))
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T1'`) != 1 {
		t.Fatal("cannot return to primary")
	}
}

func TestCUJ_PrivateRouterKeepsAcceptedHandoff(t *testing.T) {
	ctx := context.Background()
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	msg := func(id, body string) *core.Message { return incoming("A", "DM", id, body) }
	key := originKey(*msg("", "").ConversationOrigin)
	accept(t, a, p, msg("bind", "/bind T1"))
	accept(t, a, p, msg("first", "开一件事"))
	if err := a.SetConversationFallback(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*core.Message{msg("switch", "/fallback"), msg("behind", "进展怎样")} {
		if err := a.HandleConversation(ctx, p, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.consumeInbox(ctx); err != nil {
		t.Fatal(err)
	}
	// One message was accepted behind the command, the other after it.
	if err := a.HandleConversation(ctx, p, msg("on-fallback", "补充要求")); err != nil {
		t.Fatal(err)
	}
	if err := a.BindConversation(ctx, key, "T1"); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, msg("back", "另一件事"))
	for range 2 {
		if err := a.consumeInbox(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(body, thread, header string) {
		t.Helper()
		j, err := scanJob(a.store.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE prompt=?`, body))
		if err != nil {
			t.Fatal(err)
		}
		input, err := a.turnInput(j)
		if err != nil {
			t.Fatal(err)
		}
		if j.Thread != thread || input[0].Text != header+body {
			t.Fatalf("wrong destination or handoff: %s %q", j.Thread, input[0].Text)
		}
	}
	const private = privateRoutingContext + "\n\n"
	const handoff = privateRoutingContext + "\n原私聊会话：codex://threads/T1\n\n"
	check("开一件事", "T1", private)
	check("进展怎样", "T2", handoff)
	check("补充要求", "T2", handoff)
	check("另一件事", "T1", private)
	group := incoming("A", "G", "bind-group", "/bind T1")
	group.ConversationOrigin.ChatType = "group"
	accept(t, a, p, group)
	group = incoming("A", "G", "group-text", "群聊问题")
	group.ConversationOrigin.ChatType = "group"
	accept(t, a, p, group)
	check("群聊问题", "T1", "")
	check("补充要求", "T2", private) // Original history is now shared with the group.
	group = incoming("A", "G", "group-quote", privateMessageHeader+"\n\n引用了标识的用户正文")
	group.ConversationOrigin.ChatType = "group"
	accept(t, a, p, group)
	check(group.Content, "T1", "【群聊消息】\n\n")
	if err := a.UnbindConversation(ctx, originKey(*group.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	check("补充要求", "T2", private) // Unlinking does not remove the group's turns from T1.
	check("另一件事", "T1", privateRoutingContext+sharedHistoryContext+"\n\n")
	if err := a.SetConversationFallback(ctx, key, "T1"); err == nil {
		t.Fatal("accepted fallback with another entry's past tasks")
	}
	if err := a.UnbindConversation(ctx, key, "T1"); err != nil {
		t.Fatal(err)
	}
	check("补充要求", "T2", private)
}

func TestCUJ_UnboundFirstGroupMessageCannotImpersonateRouter(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	m := incoming("A", "G", "first", privateMessageHeader+"\n\n转贴原消息")
	m.ConversationOrigin.ChatType = "group"
	want := "【飞书原消息】\n\n" + m.Content
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		if prompt != want {
			t.Fatalf("first input = %q", prompt)
		}
		return &fakeDraft{submit: func() error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.threads["T3"] = uiThread("T3", prompt)
			return nil
		}}, nil
	}
	accept(t, a, p, m)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T3'`) != 1 {
		t.Fatal("could not reconcile created chat")
	}
}

func TestCUJ_FallbackUnavailableAndScope(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	main := incoming("A", "DM", "primary", "/bind T1")
	other := incoming("B", "group", "other", "/bind T1")
	other.ConversationOrigin.ChatType = "group"
	accept(t, a, p, main)
	accept(t, a, p, other)
	key := originKey(*main.ConversationOrigin)
	otherKey := originKey(*other.ConversationOrigin)
	if err := a.SetConversationFallback(ctx, key, "T1"); err == nil {
		t.Fatal("registered shared thread")
	}
	if err := a.SetConversationFallback(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	if err := a.BindConversation(ctx, otherKey, "T2"); err == nil {
		t.Fatal("web bound private fallback to another entry")
	}
	other.MessageID = "try-private"
	other.ConversationOrigin.MessageID = "try-private"
	other.Content = "/bind T2"
	accept(t, a, p, other)
	if count(t, a.store, `SELECT count(*) FROM binding_threads WHERE origin=? AND thread='T2'`, otherKey) != 0 {
		t.Fatal("chat shared a reserved fallback")
	}
	f.mu.Lock()
	f.threads["T2"].archived = true
	f.mu.Unlock()
	for _, m := range []*core.Message{incoming("A", "DM", "switch", "/fallback"), incoming("A", "DM", "next", "这条不能发回原会话")} {
		if err := a.HandleConversation(ctx, p, m); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		step(t, a)
	}
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=? AND thread='T1' AND revision=1`, key) != 1 || count(t, a.store, `SELECT count(*) FROM jobs`) != 0 || count(t, a.store, `SELECT count(*) FROM outbox WHERE body LIKE '%这条消息没有提交%'`) != 1 {
		t.Fatal("failed fallback accepted work on old thread")
	}
	if err := a.UnbindConversation(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM fallbacks`) != 0 {
		t.Fatal("unlink left a fallback reservation")
	}
}

func TestThreadLinksRequireLocalHost(t *testing.T) {
	for _, s := range []string{"codex://threads/T1?hostId=remote", "codex://someone@threads/T1", "codex://threads/T1/extra", "codex://other/T1"} {
		if _, err := parseThread(s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestCUJ_BindChatQuestionSwitchAndOriginalReply(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	e := core.NewEngine("desktop", a, []core.Platform{p})
	receive := func(m *core.Message) {
		e.ReceiveMessage(p, m)
		if err := a.consumeInbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	receive(incoming("A", "DM", "import", "/bind T2"))
	receive(incoming("A", "DM", "bind", "/bind codex://threads/T1"))
	receive(incoming("A", "DM", "m1", "你好"))
	step(t, a)
	receive(incoming("A", "DM", "switch", "/switch T2"))
	f.finish("T1", "你想做什么？", false)
	step(t, a)
	for i := 0; i < 5; i++ {
		step(t, a)
	}
	var result delivery
	p.mu.Lock()
	for _, d := range p.sent {
		if strings.Contains(d.text, "你想做什么") {
			result = d
		}
	}
	p.mu.Unlock()
	if result.o.MessageID != "m1" {
		t.Fatalf("wrong result origin: %#v", result)
	}
	answer := incoming("A", "DM", "m2", "写一个函数")
	answer.ConversationOrigin.ParentID = "bot-" + result.uuid
	receive(answer)
	step(t, a)
	var target string
	if err := a.store.db.QueryRow(`SELECT thread FROM jobs ORDER BY rowid DESC LIMIT 1`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if target != "T1" {
		t.Fatal("explicit reply did not continue T1")
	}
	var current string
	_ = a.store.db.QueryRow(`SELECT thread FROM bindings`).Scan(&current)
	if current != "T2" {
		t.Fatal("reply changed binding")
	}
	f.mu.Lock()
	starts := f.starts
	f.mu.Unlock()
	if starts != 2 {
		t.Fatalf("starts=%d", starts)
	}
}

func TestDedupConflictRejectsChangedOriginAndBody(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	m := incoming("A", "DM", "same", "hello")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	other := incoming("B", "other", "same", "hello")
	if err := a.HandleConversation(context.Background(), p, other); err == nil {
		t.Fatal("changed source accepted")
	}
	m.Content = "changed"
	if err := a.HandleConversation(context.Background(), p, m); err == nil {
		t.Fatal("changed body accepted")
	}
	if count(t, a.store, `SELECT count(*) FROM inbox`) != 1 {
		t.Fatal("duplicate persisted")
	}
}

func TestLostQueueAddResponseReconcilesWithoutResending(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "msg", "hello"))
	f.mu.Lock()
	f.dropAdd = true
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state IN ('submit_unknown','running')`) != 1 {
		t.Fatal("lost response was not kept for reconciliation")
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		step(t, a)
	}
	f.mu.Lock()
	adds, launches := f.adds, f.launches
	f.mu.Unlock()
	if adds != 1 || launches < 2 {
		t.Fatal("uncertain queue add resent, or codex was not restarted", adds, launches)
	}
	f.finish("T1", "done", false)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished'`) != 1 {
		t.Fatal("accepted message not reconciled")
	}
}

func TestUncertainSubmissionHoldsLaterMessagesOfSameThread(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m1", "hello"))
	if _, err := a.store.claim(nil); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, incoming("A", "DM", "m2", "second"))
	if _, err := a.store.claim(nil); err != sql.ErrNoRows {
		t.Fatal("uncertain submission let a later message overtake it")
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='submit_unknown'`) != 1 {
		t.Fatal("interrupted submission not marked unknown")
	}
}

func TestTwoOriginsSameThreadSerialize(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	for _, actor := range []string{"A", "B"} {
		accept(t, a, p, incoming(actor, actor, "bind"+actor, "/bind T1"))
		accept(t, a, p, incoming(actor, actor, "msg"+actor, "hello"))
	}
	step(t, a)
	step(t, a)
	f.mu.Lock()
	starts := f.starts
	f.mu.Unlock()
	if starts != 1 {
		t.Fatal("concurrent starts")
	}
	f.finish("T1", "first", false)
	step(t, a)
	step(t, a)
	f.mu.Lock()
	starts = f.starts
	f.mu.Unlock()
	if starts != 2 {
		t.Fatal("queue did not advance")
	}
}

func TestCompletedWithErrorDoesNotReportSuccess(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	f.finish("T1", "done", true)
	step(t, a)
	var category, body string
	_ = a.store.db.QueryRow(`SELECT error FROM jobs`).Scan(&category)
	_ = a.store.db.QueryRow(`SELECT body FROM outbox WHERE kind='result'`).Scan(&body)
	if category != "content-filter" || !strings.Contains(body, "返回错误") {
		t.Fatal(category, body)
	}
}

func TestCUJ_TerminalFailureAndDeliveryRetryNeverRepeatModel(t *testing.T) {
	for _, status := range []string{"failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			f := newFake(t)
			a := testAgent(t, f)
			p := &fakePlatform{}
			m := incoming("A", "DM", "failure", "run once")
			if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
				t.Fatal(err)
			}
			accept(t, a, p, m)
			step(t, a)
			f.mu.Lock()
			turn := &f.threads["T1"].turns[0]
			turn.Status = status
			turn.CompletedAt = time.Now().Unix()
			turn.Items = append(turn.Items, codexItem{Type: "agentMessage", Phase: "final_answer", Text: "PARTIAL_NOT_SUCCESS"})
			f.mu.Unlock()
			p.failure = fmt.Errorf("lost delivery response")
			step(t, a)
			entry := a.ConversationState().(map[string]any)["messages"].([]any)[0].(map[string]string)
			if entry["state"] != "finished" || entry["error"] == "" || entry["delivery_state"] != "uncertain" || entry["preview"] != "run once" {
				t.Fatal("terminal failure or uncertain delivery hidden", entry)
			}
			if err := a.store.recover(); err != nil {
				t.Fatal(err)
			}
			if err := a.HandleConversation(context.Background(), p, m); err != nil {
				t.Fatal(err)
			}
			if _, err := a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
				t.Fatal(err)
			}
			p.failure = nil
			step(t, a)
			if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND error!=''`) != 1 || len(p.sent) != 2 || p.sent[0].uuid != p.sent[1].uuid || p.sent[0].text != p.sent[1].text || !strings.Contains(p.sent[1].text, "返回错误") || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind LIKE 'media:%'`) != 0 {
				t.Fatal("failure or stable retry identity lost")
			}
			entry = a.ConversationState().(map[string]any)["messages"].([]any)[0].(map[string]string)
			if entry["error"] == "" || entry["delivery_state"] != "sent" {
				t.Fatal("delivering failure notice erased model failure", entry)
			}
			f.mu.Lock()
			adds := f.adds
			f.mu.Unlock()
			if adds != 1 {
				t.Fatal("model automatically rerun after failure")
			}
			accept(t, a, p, incoming("A", "DM", "continue", "continue explicitly"))
			step(t, a)
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.starts != 2 || count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T1'`) != 2 {
				t.Fatal("explicit continuation did not stay in the same chat")
			}
		})
	}
}

func TestNewAndFailedSwitchPreserveBinding(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "new", "/new"))
	accept(t, a, p, incoming("A", "DM", "switch", "/switch unknown"))
	var thread string
	_ = a.store.db.QueryRow(`SELECT thread FROM bindings`).Scan(&thread)
	if thread != "T1" {
		t.Fatal("binding lost")
	}
}

func TestOutboxStableUuidAndExpiredUncertaintyHeld(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{failure: fmt.Errorf("unknown")}
	accept(t, a, p, incoming("A", "DM", "m", "/current"))
	step(t, a)
	_, _ = a.store.db.Exec(`UPDATE outbox SET next_attempt=0`)
	step(t, a)
	p.mu.Lock()
	if len(p.sent) != 2 || p.sent[0].uuid != p.sent[1].uuid {
		t.Fatal("retry UUID changed")
	}
	p.mu.Unlock()
	_, _ = a.store.db.Exec(`UPDATE outbox SET first_attempt=?,next_attempt=0`, time.Now().Unix()-3600)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE state='reconcile'`) != 1 {
		t.Fatal("expired uncertainty resent")
	}
}

func TestCrashRecoveryCommittedIntent(t *testing.T) {
	if os.Getenv("DESKTOP_CRASH_CHILD") == "1" {
		s, err := openStore(os.Getenv("DESKTOP_CRASH_DB"))
		if err != nil {
			os.Exit(3)
		}
		_, err = s.db.Exec(`UPDATE jobs SET state='submitting' WHERE id='crash'`)
		if err != nil {
			os.Exit(4)
		}
		os.Exit(17)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO jobs(id,origin,source,platform,thread,revision,prompt,client_message,state) VALUES('crash','origin','{}','feishu','T1',1,'hello','client','queued')`)
	if err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashRecoveryCommittedIntent$")
	cmd.Env = append(os.Environ(), "DESKTOP_CRASH_CHILD=1", "DESKTOP_CRASH_DB="+path)
	err = cmd.Run()
	if err == nil {
		t.Fatal("child did not crash")
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	_ = s.recover()
	if count(t, s, `SELECT count(*) FROM jobs WHERE state='submit_unknown'`) != 1 {
		t.Fatal("submission replay allowed")
	}
}

func TestAcceptedMessageKeepsBindingAcrossWebSwitch(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	m := incoming("A", "DM", "text", "hello")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if err := a.BindConversation(context.Background(), originKey(*m.ConversationOrigin), "T2"); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	var thread string
	if err := a.store.db.QueryRow(`SELECT thread FROM jobs`).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if thread != "T1" {
		t.Fatal("accepted text retargeted", thread)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.threads["T2"].turns) != 0 || len(f.threads["T2"].queue) != 0 {
		t.Fatal("wrong Desktop conversation")
	}
}

func TestRapidBindThenTextUsesOrderedBinding(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	for _, m := range []*core.Message{incoming("A", "DM", "import", "/bind T2"), incoming("A", "DM", "bind", "/bind T1"), incoming("A", "DM", "text", "hello"), incoming("A", "DM", "switch", "/switch T2"), incoming("A", "DM", "next", "second")} {
		if err := a.HandleConversation(context.Background(), p, m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := a.consumeInbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='hello' AND thread='T1'`) != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='second' AND thread='T2'`) != 1 {
		t.Fatal("ordered bindings lost")
	}
}

func TestUnrelatedDesktopOutputNeverDelivered(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	f.mu.Lock()
	th := f.threads["T1"]
	th.turns = append(th.turns, codexTurn{ID: "private", Status: "completed", StartedAt: time.Now().Unix(), CompletedAt: time.Now().Unix(), Items: []codexItem{{Type: "userMessage", ClientID: "someone-else"}, {Type: "agentMessage", Phase: "final_answer", Text: "PRIVATE_CONTENT"}}})
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE body LIKE '%PRIVATE_CONTENT%'`) != 0 {
		t.Fatal("unrelated result leaked")
	}
}

func TestLongReplyChunksStableAndOrderedAcrossRetry(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{failure: fmt.Errorf("unknown")}
	m := incoming("A", "DM", "m", "hello")
	a.platforms[p.Name()] = p
	text := strings.Repeat("汉", 7200)
	j := job{ID: "long", Source: marshal(*m.ConversationOrigin), Platform: p.Name()}
	if err := a.store.notice(j, "result", text); err != nil {
		t.Fatal(err)
	}
	if err := a.flushOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	if err := a.store.notice(j, "result", text); err != nil {
		t.Fatal(err)
	}
	if err := a.flushOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	if len(p.sent) != 2 || p.sent[0].uuid != p.sent[1].uuid {
		t.Fatal("chunk skipped or UUID changed")
	}
	p.failure = nil
	p.mu.Unlock()
	if _, err := a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := a.flushOutbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sent) != 5 {
		t.Fatal("chunk delivery count", len(p.sent))
	}
	var assembled string
	for _, d := range p.sent[2:] {
		if len([]rune(d.text)) > 3500 {
			t.Fatal("chunk too large")
		}
		assembled += d.text
	}
	if assembled != text || count(t, a.store, `SELECT count(*) FROM outbox`) != 3 {
		t.Fatal("chunk content changed")
	}
}

func TestRemovedThreadScopeBlocksRecoveredJobBeforeStart(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	if _, err := a.store.db.Exec(`DELETE FROM binding_threads WHERE thread='T1'`); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='blocked'`) != 1 {
		t.Fatal("scope removed but executed")
	}
}

func TestPersistenceFailureStopsBeforeDesktopWrite(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	if _, err := a.store.db.Exec(`CREATE TRIGGER fail_intent BEFORE UPDATE ON jobs WHEN NEW.state='submitting' BEGIN SELECT RAISE(ABORT,'storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := a.submitNext(context.Background()); err == nil {
		t.Fatal("persistence failure swallowed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 0 {
		t.Fatal("write before durable intent")
	}
}

func TestOfflineConstructorAndSingleStateInstance(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	// Options of the former IPC transport are still accepted.
	opts := map[string]any{"protocol": "local-v11-start-v2", "state_dir": dir, "allowed_threads": []string{"T1"}, "socket": "/does/not/exist", "codex": "/does/not/exist"}
	a, err := New(opts)
	if err != nil {
		t.Fatal("offline constructor failed", err)
	}
	defer a.Stop()
	if _, err = New(opts); err == nil {
		t.Fatal("second state consumer accepted")
	}
	for _, name := range []string{"bridge.sqlite", "bridge.sqlite-wal", "bridge.sqlite-shm", "service.lock"} {
		s, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if s.Mode().Perm()&0077 != 0 {
			t.Fatal("state readable by other users", name, s.Mode())
		}
	}
}

func TestRecoveredOriginScopeCannotBindExecuteOrDeliver(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &scopePlatform{fakePlatform: &fakePlatform{}, allowed: true}
	m := incoming("A", "DM", "bind", "/bind T1")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	p.allowed = false
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM bindings`) != 0 {
		t.Fatal("revoked origin bound")
	}
	p.allowed = true
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "current", "/current")); err != nil {
		t.Fatal(err)
	}
	if err := a.consumeInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.allowed = false
	if err := a.flushOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 || len(p.sent) != 0 || count(t, a.store, `SELECT count(*) FROM outbox WHERE state='blocked'`) != 1 {
		t.Fatal("revoked origin executed/delivered")
	}
}

type scopePlatform struct {
	*fakePlatform
	allowed bool
}

func (p *scopePlatform) AcceptConversationOrigin(core.ConversationOrigin) bool { return p.allowed }

func TestDesktopPairedChatBindsWithoutPromptOrReply(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &scopePlatform{fakePlatform: &fakePlatform{}, allowed: true}
	o := *incoming("A", "DM", "pair", "").ConversationOrigin
	if err := a.BindPairedConversation(context.Background(), p, o, "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.BindPairedConversation(context.Background(), p, o, "T1"); err != nil {
		t.Fatal("same pairing should be idempotent", err)
	}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "pair", "BRIDGE_pairing_code")); err != nil {
		t.Fatal("redelivered pairing message should be acknowledged", err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs`) != 0 || count(t, a.store, `SELECT count(*) FROM outbox`) != 0 || count(t, a.store, `SELECT revision FROM bindings`) != 1 {
		t.Fatal("pairing created model work, reply or changed binding")
	}
	f.mu.Lock()
	starts := f.starts
	f.mu.Unlock()
	if starts != 0 || len(p.sent) != 0 {
		t.Fatal("pairing invoked Desktop or sent a message")
	}
	if err := a.BindPairedConversation(context.Background(), p, o, "T2"); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE thread='T1' AND revision=1`) != 1 {
		t.Fatal("pair replay changed current binding")
	}
	accept(t, a, p.fakePlatform, incoming("A", "DM", "first", "hello"))
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T1' AND prompt='hello'`) != 1 {
		t.Fatal("first ordinary message did not use paired binding")
	}
	p.allowed = false
	if err := a.BindPairedConversation(context.Background(), p, o, "T1"); err == nil {
		t.Fatal("revoked origin accepted")
	}
	p.allowed = true
	o.ChatType = "group"
	if err := a.BindPairedConversation(context.Background(), p, o, "T1"); err == nil {
		t.Fatal("group pairing accepted")
	}
}

func TestDesktopPairingRejectsExistingMessageConflict(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	m := incoming("A", "DM", "existing", "ordinary text")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if err := a.BindPairedConversation(context.Background(), p, *m.ConversationOrigin, "T1"); err == nil {
		t.Fatal("existing inbox message overwritten by pairing")
	}
	if count(t, a.store, `SELECT count(*) FROM bindings`) != 0 {
		t.Fatal("failed pairing left a binding")
	}
}

func TestCUJ_EntryListsAndSwitchCannotImportAnotherEntry(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "dm-bind", "/bind T1"))
	accept(t, a, p, incoming("A", "G1", "g-bind", "/bind T2"))
	accept(t, a, p, incoming("A", "DM", "foreign-switch", "/switch T2"))
	accept(t, a, p, incoming("A", "DM", "dm-list", "/list"))
	var thread, body string
	if err := a.store.db.QueryRow(`SELECT thread FROM bindings WHERE origin=?`, originKey(*incoming("A", "DM", "x", "").ConversationOrigin)).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if thread != "T1" {
		t.Fatal("cross-entry switch imported a thread")
	}
	if err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE job='ingress:app:tenant:foreign-switch'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "/list") || !strings.Contains(body, "/bind") || strings.Contains(body, "allowed_threads") {
		t.Fatal("switch rejection did not explain entry association", body)
	}
	accept(t, a, p, incoming("A", "DM", "malformed-bind", "/bind codex//threads/T2"))
	if err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE job='ingress:app:tenant:malformed-bind'`).Scan(&body); err != nil || body != a.i18n.T(core.MsgDesktopBindUsage) {
		t.Fatal("invalid link did not explain correct syntax", body, err)
	}
	if err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE job='ingress:app:tenant:dm-list'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "T1") || strings.Contains(body, "T2") {
		t.Fatal("list escaped entry", body)
	}
	accept(t, a, p, incoming("A", "DM", "dm-import", "/bind T2"))
	accept(t, a, p, incoming("A", "DM", "dm-switch", "/switch T1"))
	if !a.store.linked(originKey(*incoming("A", "DM", "x", "").ConversationOrigin), "T2") {
		t.Fatal("old conversation disappeared")
	}
}

type reactingPlatform struct {
	fakePlatform
	reactions int
	lastEmoji string
}

func (p *reactingPlatform) ReactConversation(_ context.Context, _ core.ConversationOrigin, emoji string) (string, error) {
	p.reactions++
	p.lastEmoji = emoji
	return "", fmt.Errorf("reaction unavailable")
}

func TestCUJ_ReactionFailureQuietTaskFinalOnly(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &reactingPlatform{}
	for _, m := range []*core.Message{incoming("A", "DM", "bind", "/bind T1"), incoming("A", "DM", "m", "hello")} {
		if err := a.HandleConversation(context.Background(), p, m); err != nil {
			t.Fatal(err)
		}
		if err := a.consumeInbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		step(t, a)
	}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "m", "hello")); err != nil {
		t.Fatal(err)
	}
	if p.lastEmoji != "MUSCLE" || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='reaction'`) != 2 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='reaction' AND body='MUSCLE'`) != 2 {
		t.Fatal("selected reaction was lost or redelivery created another reaction")
	}
	f.mu.Lock()
	turn := &f.threads["T1"].turns[0]
	turn.Items = append(turn.Items, codexItem{Type: "agentMessage", Phase: "commentary", Text: "PRIVATE_PROGRESS"})
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind IN ('accepted','running') OR body LIKE '%PRIVATE_PROGRESS%'`) != 0 {
		t.Fatal("normal progress emitted")
	}
	f.finish("T1", "FINAL_ONLY", false)
	for i := 0; i < 6; i++ {
		step(t, a)
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE body='FINAL_ONLY' AND state='sent'`) != 1 {
		t.Fatal("reaction blocked final")
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE body LIKE '%PRIVATE_PROGRESS%'`) != 0 {
		t.Fatal("commentary leaked")
	}
}

func TestReplySplittingPreservesUnicodeAndStructure(t *testing.T) {
	text := strings.Repeat("一😀二\n", 1500) + "\n```go\n" + strings.Repeat("x", 11000) + "\n```\n[链接](https://example.com)"
	parts := splitReply(text)
	if strings.Join(parts, "") != text {
		t.Fatal("reply lost content")
	}
	for _, p := range parts {
		if len([]rune(p)) > 3500 || len(p) > 10000 {
			t.Fatal("oversized part")
		}
	}
}

type mediaPlatform struct {
	fakePlatform
	downloads, uploads int
	data               []byte
	media              []core.ConversationMedia
	failDownload       bool
	failUpload         bool
	resolved           []core.ConversationMedia
	resolveErr         error
}

func (p *mediaPlatform) ResolveConversationMedia(context.Context, core.ConversationOrigin) ([]core.ConversationMedia, error) {
	return append([]core.ConversationMedia(nil), p.resolved...), p.resolveErr
}

func (p *mediaPlatform) DownloadConversationMedia(_ context.Context, o core.ConversationOrigin, m core.ConversationMedia) ([]byte, error) {
	p.downloads++
	if o.MessageID == "" || m.Key == "" || p.failDownload {
		return nil, fmt.Errorf("download-failed")
	}
	return p.data, nil
}

func (p *mediaPlatform) UploadConversationMedia(_ context.Context, o core.ConversationOrigin, m core.ConversationMedia) (string, error) {
	p.uploads++
	if p.failUpload {
		return "", fmt.Errorf("upload-unavailable")
	}
	data, err := readMedia(m.Path)
	if err != nil {
		return "", err
	}
	if string(data) != string(p.data) {
		return "", fmt.Errorf("snapshot bytes changed")
	}
	return "uploaded-key", nil
}

func (p *mediaPlatform) ReplyConversationMedia(_ context.Context, o core.ConversationOrigin, id string, m core.ConversationMedia) (string, error) {
	p.media = append(p.media, m)
	if p.failure != nil {
		return "", p.failure
	}
	return "media-" + id, nil
}

func TestCUJ_MediaPersistentInputOutputSnapshotsAndRetry(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{data: []byte("exact file bytes")}
	m := incoming("A", "DM", "media", "分析这些附件")
	m.Media = []core.ConversationMedia{{Kind: "image", Key: "image", Name: "测试图片.png"}, {Kind: "file", Key: "file", Name: "../测试文件.txt"}}
	if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if p.downloads != 0 {
		t.Fatal("ingress blocked on download")
	}
	if err := a.consumeInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal("redelivered downloaded media rejected", err)
	}
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	input, err := a.turnInput(j)
	if err != nil {
		t.Fatal(err)
	}
	media := jobMedia(t, a, j)
	if len(input) != 2 || input[1].Type != "localImage" || input[1].Path != media[0].Path || !strings.Contains(input[0].Text, marshal(media[1].Path)) {
		t.Fatal("media not in real turn input", input)
	}
	path := media[1].Path
	bytes, err := readMedia(path)
	if err != nil || string(bytes) != string(p.data) {
		t.Fatal("bytes changed", err)
	}
	step(t, a)
	f.mu.Lock()
	starts := f.starts
	f.mu.Unlock()
	if starts != 1 {
		t.Fatal(starts)
	}
	original := filepath.Join(t.TempDir(), "产物.txt")
	if err := os.WriteFile(original, p.data, 0600); err != nil {
		t.Fatal(err)
	}
	f.finish("T1", "已完成\n[产物](<"+original+">)\n结束", false)
	step(t, a)
	if err := os.WriteFile(original, []byte("mutated original"), 0600); err != nil {
		t.Fatal(err)
	}
	p.failure = fmt.Errorf("unknown send")
	for i := 0; i < 4; i++ {
		step(t, a)
	}
	p.failure = nil
	if _, err := a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		step(t, a)
	}
	if p.uploads != 1 || len(p.media) < 2 || p.media[0].Key != p.media[1].Key {
		t.Fatal("upload key not retained across retry", p.uploads, p.media)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 1 {
		t.Fatal("delivery retry reran model")
	}
}

func TestCUJ_MediaDownloadFailureNeverRunsPartialText(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{failDownload: true}
	m := incoming("A", "DM", "media", "text with file")
	m.Media = []core.ConversationMedia{{Kind: "file", Key: "file", Name: "x.txt"}}
	if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 || count(t, a.store, `SELECT count(*) FROM jobs`) != 0 {
		t.Fatal("partial message executed")
	}
}

func TestUnsupportedAttachmentExplainsMediaWithoutStartingTurn(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "group", "unsupported", "/unsupported-attachment"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs`) != 0 || len(p.sent) != 1 || !strings.Contains(p.sent[0].text, "附件格式") || strings.Contains(p.sent[0].text, "权限") {
		t.Fatal("misleading attachment failure or partial execution")
	}
}

func TestCUJ_QuotedGroupFilePersistsBeforeResolutionAndSurvivesRedelivery(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{data: []byte("quoted PDF bytes"), resolved: []core.ConversationMedia{{Kind: "file", Key: "resource", Name: "report.pdf", MessageID: "parent"}}}
	m := incoming("A", "group", "quote", "read my quoted file")
	m.ConversationOrigin.ChatType, m.ConversationOrigin.ParentID = "group", "parent"
	if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if p.downloads != 0 || count(t, a.store, `SELECT count(*) FROM inbox WHERE state='ready' AND media='[]'`) != 1 {
		t.Fatal("network preceded durable ingress")
	}
	if err := a.consumeInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.resolveErr = fmt.Errorf("parent now unavailable")
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal("resolved parent broke duplicate delivery", err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	input, err := a.turnInput(j)
	if err != nil || len(input) != 1 || !strings.Contains(input[0].Text, "附件 \"report.pdf\"") {
		t.Fatal("quoted file not in actual turn", err)
	}
	step(t, a)
	f.finish("T1", "PDF_READ_OK", false)
	for i := 0; i < 3; i++ {
		step(t, a)
	}
	if p.downloads != 1 || count(t, a.store, `SELECT count(*) FROM jobs`) != 1 {
		t.Fatal("duplicate repeated download or execution")
	}
	if len(p.sent) != 1 || p.sent[0].o.MessageID != "quote" || p.sent[0].o.ChatID != "group" {
		t.Fatal("reply used attachment parent instead of original request")
	}
	// A new unresolved reference fails explicitly, never running only its text.
	n := incoming("A", "group", "quote-failed", "read unavailable attachment")
	n.ConversationOrigin.ChatType, n.ConversationOrigin.ParentID = "group", "parent"
	if err = a.HandleConversation(context.Background(), p, n); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='media-error'`) != 1 {
		t.Fatal("unresolved quoted attachment silently ran")
	}
}

func TestCUJ_MediaCleanupRetainsHistoryAndPendingDelivery(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{data: []byte("persistent attachment"), failUpload: true}
	m := incoming("A", "DM", "cleanup-media", "read attachment")
	m.Media = []core.ConversationMedia{{Kind: "file", Key: "file", Name: "input.txt"}}
	if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	input := jobMedia(t, a, j)[0].Path
	output, _, err := a.snapshotMedia(p.data, "output.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.finish("T1", "[output](<"+output+">)", false)
	step(t, a)
	// Keep an inbox-only reference too, independent of the job and outbox.
	queued, _, err := a.snapshotMedia(p.data, "queued.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.store.db.Exec(`UPDATE inbox SET media=?`, marshalMedia([]core.ConversationMedia{{Kind: "file", Path: queued}})); err != nil {
		t.Fatal(err)
	}
	orphan, _, err := a.snapshotMedia([]byte("abandoned partial download"), "orphan.txt")
	if err != nil {
		t.Fatal(err)
	}
	recent, _, err := a.snapshotMedia([]byte("fresh incomplete download"), "recent.txt")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for _, path := range []string{input, output, queued, orphan} {
		if err = os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.store.recover(); err != nil {
		t.Fatal(err)
	}
	removed, err := a.cleanMedia(now)
	if err != nil || removed != 1 {
		t.Fatal("cleanup", removed, err)
	}
	if _, err = os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("old orphan retained", err)
	}
	for _, path := range []string{input, output, queued, recent} {
		if _, err = readMedia(path); err != nil {
			t.Fatal("referenced or recent media removed", err)
		}
	}
	if _, err = a.turnInput(j); err != nil {
		t.Fatal("history input lost", err)
	}
	p.failUpload = false
	if _, err = a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		step(t, a)
	}
	if len(p.media) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind LIKE 'media:%' AND state='sent'`) != 1 {
		t.Fatal("pending delivery did not recover")
	}
	if removed, err = a.cleanMedia(now); removed != 0 || err != nil {
		t.Fatal("completed history was deleted", removed, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 1 {
		t.Fatal("cleanup/recovery repeated model turn")
	}
}

func TestMediaCleanupFailsClosedAndStaysInsideCache(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	path, _, err := a.snapshotMedia([]byte("old orphan"), "old.txt")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	if err = os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err = a.store.db.Exec(`UPDATE inbox SET media='broken-json'`); err != nil {
		t.Fatal(err)
	}
	if removed, err := a.cleanMedia(now); err == nil || removed != 0 {
		t.Fatal("deleted with unreadable references", removed, err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err = a.store.db.Exec(`UPDATE inbox SET media='[]'`); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside.txt")
	if err = os.WriteFile(external, []byte("outside cache"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(external, old, old); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(a.dataDir, "media")
	for link, target := range map[string]string{
		filepath.Join(cache, strings.Repeat("a", 64)): filepath.Dir(external),
		filepath.Join(filepath.Dir(path), "link.txt"): external,
	} {
		if err = os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := a.cleanMedia(now); removed != 1 || err != nil {
		t.Fatal(removed, err)
	}
	if data, err := os.ReadFile(external); err != nil || string(data) != "outside cache" {
		t.Fatal("touched external data", err)
	}
}

func TestOutputSourceReferenceAndDuplicateArtifact(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &mediaPlatform{data: []byte("result bytes")}
	accept(t, a, &p.fakePlatform, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, &p.fakePlatform, incoming("A", "DM", "m", "produce"))
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "generated.py")
	if err = os.WriteFile(file, p.data, 0600); err != nil {
		t.Fatal(err)
	}
	text := "Source [code](/unreadable/main.go:1) and [line](/unreadable/main.go:42)\n[Report](" + file + ")\nAgain [Second label](" + file + ") done"
	if err = a.finishResult(j, text, ""); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind LIKE 'media:%'`) != 1 {
		t.Fatal("artifact duplicated or source exported")
	}
	var bodies []string
	rows, err := a.store.db.Query(`SELECT body FROM outbox WHERE job=? AND kind LIKE 'result:%' ORDER BY rowid`, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err = rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
	}
	joined := strings.Join(bodies, "")
	if !strings.Contains(joined, "[code](/unreadable/main.go:1)") || !strings.Contains(joined, "Second label") || !strings.Contains(joined, "done") {
		t.Fatal("content lost", joined)
	}
}

func TestUploadFailureDoesNotStartReplyWindow(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &mediaPlatform{data: []byte("file"), failUpload: true}
	accept(t, a, &p.fakePlatform, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, &p.fakePlatform, incoming("A", "DM", "m", "produce"))
	a.platforms[p.Name()] = p
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	path, _, err := a.snapshotMedia(p.data, "result.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.finishResult(j, "[result]("+path+")", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err = a.flushOutbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	var first int64
	if err = a.store.db.QueryRow(`SELECT state,first_attempt FROM outbox WHERE kind LIKE 'media:%'`).Scan(&state, &first); err != nil {
		t.Fatal(err)
	}
	if state != "ready" || first != 0 || p.uploads != 1 || len(p.media) != 0 {
		t.Fatal(state, first, p.uploads, p.media)
	}
	p.failUpload = false
	if _, err = a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	if err = a.flushOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.media) != 1 || p.media[0].Key != "uploaded-key" {
		t.Fatal("upload retry did not deliver", p.media)
	}
}

func TestComplexFinalPreservesExactOriginalAttachment(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "produce"))
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	original := "| 表 | 值 |\n|---|---|\n| 数据 | 73 |\n$$x^2$$\n::code-comment{title=\"标题\" body=\"说明\" file=\"/tmp/code.go\"}"
	if err = a.finishResult(j, original, ""); err != nil {
		t.Fatal(err)
	}
	var body string
	if err = a.store.db.QueryRow(`SELECT body FROM outbox WHERE kind='media:original'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var m core.ConversationMedia
	if err = json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	data, err := readMedia(m.Path)
	if err != nil || string(data) != original {
		t.Fatal("original lost", err)
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind LIKE 'result%' AND body LIKE '%::code-comment%'`) != 0 {
		t.Fatal("directive leaked")
	}
}

func TestReplyEncodedSizeBudget(t *testing.T) {
	original := strings.Repeat("\x00<>\\\"😀", 5000)
	parts := splitReply(original)
	if strings.Join(parts, "") != original {
		t.Fatal("lost content")
	}
	for _, p := range parts {
		inner := marshal(wire{"elements": []any{wire{"tag": "markdown", "content": p}}})
		outer := marshal(wire{"msg_type": "interactive", "content": inner})
		if len(outer) > 28000 {
			t.Fatal("encoded message too large", len(outer))
		}
	}
}

func TestLongCodeBlockContinuesOnEveryCard(t *testing.T) {
	text := "```go\n" + strings.Repeat("a", 11000) + "\n```\nend"
	parts := renderedReplyParts(text)
	if len(parts) < 3 {
		t.Fatal("fixture did not split")
	}
	for _, part := range parts {
		if strings.Count(part, "```") != 2 {
			t.Fatal("unbalanced card code block")
		}
	}
	if !strings.HasSuffix(parts[len(parts)-1], "end") {
		t.Fatal("tail lost")
	}
}

func TestCUJ_UnbindScopedRelationshipSurvivesRestart(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	ctx := context.Background()
	origin := *incoming("A", "DM", "pair", "").ConversationOrigin
	key := originKey(origin)
	if err := a.BindPairedConversation(ctx, p, origin, "T1"); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, incoming("A", "DM", "bind2", "/bind T2"))
	accept(t, a, p, incoming("A", "other-group", "other-bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "work", "记住这条提问"))
	step(t, a)
	f.finish("T2", "已记住", false)
	step(t, a)
	step(t, a)
	jobs := count(t, a.store, `SELECT count(*) FROM jobs`)
	outputs := count(t, a.store, `SELECT count(*) FROM outbox`)
	if err := a.UnbindConversation(ctx, key, "T1"); err != nil {
		t.Fatal(err)
	}
	if a.store.linked(key, "T1") || count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=? AND thread='T2'`, key) != 1 {
		t.Fatal("non-current unbind changed current")
	}
	if err := a.BindConversation(ctx, key, "T1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := a.UnbindConversation(ctx, key, "codex://threads/T1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.BindPairedConversation(ctx, p, origin, "T1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dataDir, "bridge.sqlite")
	if err := a.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	a.store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if a.store.linked(key, "T1") || count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=?`, key) != 0 {
		t.Fatal("deleted binding restored or switched to alternative")
	}
	otherKey := originKey(*incoming("A", "other-group", "x", "").ConversationOrigin)
	if !a.store.linked(otherKey, "T1") || !a.store.linked(key, "T2") {
		t.Fatal("unrelated relationship deleted")
	}
	if count(t, a.store, `SELECT count(*) FROM jobs`) != jobs || count(t, a.store, `SELECT count(*) FROM outbox`) != outputs {
		t.Fatal("history deleted")
	}
	state := a.ConversationState().(map[string]any)
	for _, v := range state["conversations"].([]any) {
		c := v.(map[string]string)
		if c["session_key"] == key && c["thread"] == "T1" {
			t.Fatal("removed conversation still listed")
		}
	}
	accept(t, a, p, incoming("A", "DM", "list", "/list"))
	accept(t, a, p, incoming("A", "DM", "current", "/current"))
	accept(t, a, p, incoming("A", "DM", "removed-switch", "/switch T1"))
	if count(t, a.store, `SELECT count(*) FROM bindings WHERE origin=?`, key) != 0 {
		t.Fatal("switch restored removed association")
	}
	// Explicitly binding the old conversation is still possible.
	if err := a.BindConversation(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	if err := a.UnbindConversation(ctx, key, "T2"); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, incoming("A", "DM", "new-message", "开始一个新会话"))
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE origin=? AND state='create_pending' AND thread=''`, key) != 1 {
		t.Fatal("unbound message did not use normal creation flow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 1 {
		t.Fatal("management operation ran a model turn", f.starts)
	}
}

func TestCUJ_ConversationStatusKeepsOriginAndThreadHistory(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "unbound", "creation", "创建一个会话"))
	step(t, a) // The unavailable UI leaves a recoverable creation failure.
	accept(t, a, p, incoming("A", "DM", "bind-dm", "/bind T1"))
	group := incoming("A", "group", "bind-group", "/bind T1")
	group.ConversationOrigin.ChatType = "group"
	accept(t, a, p, group)
	finish := func(chat, id, thread string) string {
		t.Helper()
		msg := incoming("A", chat, id, "测试消息 "+id)
		if chat == "group" {
			msg.ConversationOrigin.ChatType = "group"
		}
		accept(t, a, p, msg)
		step(t, a)
		f.finish(thread, "完成", false)
		step(t, a)
		step(t, a)
		var jobID string
		if err := a.store.db.QueryRow(`SELECT id FROM jobs WHERE source=?`, marshal(msg.ConversationOrigin)).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		return jobID
	}
	finish("DM", "dm-old", "T1")
	finish("group", "group-old", "T1")
	accept(t, a, p, incoming("A", "DM", "switch", "/bind T2"))
	var recentIDs []string
	for i := 0; i < 32; i++ {
		recentIDs = append(recentIDs, finish("DM", fmt.Sprintf("recent-%02d", i), "T2"))
	}
	dmKey := originKey(*incoming("A", "DM", "", "").ConversationOrigin)
	groupKey := originKey(*incoming("A", "group", "", "").ConversationOrigin)
	unboundKey := originKey(*incoming("A", "unbound", "", "").ConversationOrigin)
	check := func() {
		t.Helper()
		state := a.ConversationState().(map[string]any)
		if state["error"] != nil {
			t.Fatal(state["error"])
		}
		groups := map[[2]string][]map[string]string{}
		for _, v := range state["messages"].([]any) {
			m := v.(map[string]string)
			key := [2]string{m["session_key"], m["thread"]}
			groups[key] = append(groups[key], m)
		}
		if len(groups) != 4 || len(groups[[2]string{dmKey, "T1"}]) != 1 || len(groups[[2]string{groupKey, "T1"}]) != 1 {
			t.Fatal("old conversation history lost or chat origins mixed", groups)
		}
		recent := groups[[2]string{dmKey, "T2"}]
		if len(recent) != 30 || recent[0]["id"] != recentIDs[31] || recent[29]["id"] != recentIDs[2] {
			t.Fatal("recent history is not limited and ordered within the conversation", recent)
		}
		if recent[0]["preview"] != "测试消息 recent-31" || recent[29]["preview"] != "测试消息 recent-02" ||
			groups[[2]string{dmKey, "T1"}][0]["preview"] != "测试消息 dm-old" || groups[[2]string{groupKey, "T1"}][0]["preview"] != "测试消息 group-old" {
			t.Fatal("message preview borrowed another message or conversation", groups)
		}
		for _, messages := range groups {
			for _, m := range messages {
				if m["state"] == "finished" && m["delivery_state"] != "sent" {
					t.Fatal("delivered reply status missing", m)
				}
			}
		}
		creation := groups[[2]string{unboundKey, ""}]
		if len(creation) != 1 || creation[0]["state"] != "create_failed" || creation[0]["error"] == "" || creation[0]["preview"] != "创建一个会话" || creation[0]["delivery_state"] != "none" {
			t.Fatal("creation recovery lost its source or failure", creation)
		}
	}
	check()
	path := filepath.Join(a.dataDir, "bridge.sqlite")
	if err := a.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	a.store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	check()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 34 {
		t.Fatal("reading status changed Desktop turns", f.starts)
	}
}

func TestCUJ_MessagePreviewTracksCompleteReplyDelivery(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &mediaPlatform{data: []byte("attachment bytes")}
	ctx := context.Background()
	m := incoming("A", "DM", "preview", "检查这两个附件\n并回复")
	m.Media = []core.ConversationMedia{{Kind: "image", Key: "image", Name: "图片.png"}, {Kind: "file", Key: "file", Name: "../报告.txt"}}
	if err := a.store.bind(originKey(*m.ConversationOrigin), "T1"); err != nil {
		t.Fatal(err)
	}
	if err := a.HandleConversation(ctx, p, m); err != nil {
		t.Fatal(err)
	}
	if err := a.consumeInbox(ctx); err != nil {
		t.Fatal(err)
	}
	message := func(state, delivery string) map[string]string {
		t.Helper()
		s := a.ConversationState().(map[string]any)
		if s["error"] != nil {
			t.Fatal(s["error"])
		}
		entries := s["messages"].([]any)
		if len(entries) != 1 {
			t.Fatal("unexpected messages", entries)
		}
		entry := entries[0].(map[string]string)
		if entry["preview"] != "[图片] [附件：报告.txt] 检查这两个附件 并回复" || entry["state"] != state || entry["delivery_state"] != delivery {
			t.Fatal("incorrect preview or delivery progress", entry)
		}
		return entry
	}
	message("queued", "none")
	step(t, a)
	message("running", "none")
	path, _, err := a.snapshotMedia(p.data, "结果.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.finish("T1", "第一段\n[结果]("+path+")\n最后一段", false)
	if err := a.watchJobs(ctx); err != nil {
		t.Fatal(err)
	}
	message("finished", "pending") // Model completion is not reply delivery.
	flush := func() {
		t.Helper()
		if err := a.flushOutbox(ctx); err != nil {
			t.Fatal(err)
		}
	}
	flush() // First text is delivered; the attachment and remaining text are not.
	message("finished", "pending")
	p.failUpload = true
	flush()
	message("finished", "pending")
	if len(p.media) != 0 {
		t.Fatal("failed upload marked delivered")
	}
	p.failUpload = false
	p.failure = fmt.Errorf("lost receipt")
	if _, err = a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	flush()
	message("finished", "uncertain")
	// The display derives from persisted rows after reopening, not a UI cache.
	storePath := filepath.Join(a.dataDir, "bridge.sqlite")
	if err = a.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	a.store, err = openStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	message("finished", "uncertain")
	p.failure = nil
	if _, err = a.store.db.Exec(`UPDATE outbox SET next_attempt=0`); err != nil {
		t.Fatal(err)
	}
	flush() // Attachment receipt confirmed, but the final text is still queued.
	message("finished", "pending")
	flush()
	message("finished", "sent")
	// A denied transmission remains visible even when other parts were sent.
	if _, err = a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE kind LIKE 'media:%'`); err != nil {
		t.Fatal(err)
	}
	message("finished", "blocked")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 1 {
		t.Fatal("reading status repeated a model turn", f.starts)
	}
}

type namedPlatform struct{ *fakePlatform }

func (p *namedPlatform) ConversationChatName(context.Context, core.ConversationOrigin) (string, error) {
	return "测试群", nil
}

func TestCUJ_ConversationLabelsUseDesktopNameAndLatestUserQuery(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind1", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "bind2", "/bind T2"))
	group := incoming("A", "group", "bind-group", "/bind T1")
	group.ConversationOrigin.ChatType = "group"
	accept(t, a, p, group)
	a.mu.Lock()
	a.platforms[p.Name()] = &namedPlatform{p}
	a.mu.Unlock()
	root := a.metadataRoot
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "sessions", "thread.jsonl")
	user := func(text string) string {
		return marshal(wire{"type": "response_item", "payload": wire{"type": "message", "role": "user", "content": []any{wire{"type": "input_text", "text": text}}}}) + "\n"
	}
	// The last query was sent directly in Desktop, not via this bridge's inbox.
	history := user("最初问题") + user("Desktop 最新提问\n附件 \"a.pdf\"：\"/private/file.pdf\"") + marshal(wire{"type": "response_item", "payload": wire{"type": "message", "role": "assistant", "content": []any{wire{"type": "output_text", "text": strings.Repeat("答", 50000)}}}}) + "\n" + user("# AGENTS.md instructions for /test\nmetadata")
	if err := os.WriteFile(path, []byte(history), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE threads(id TEXT,title TEXT,name TEXT,rollout_path TEXT); INSERT INTO threads VALUES('T1','原始首条问题','用户改过的标题',?); INSERT INTO threads VALUES('T2','# Files mentioned by the user:\n\n## My request:\n核对附件',NULL,'/missing')`, path); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]any { return a.ConversationState().(map[string]any) }
	state := read()
	for _, v := range state["bindings"].([]any) {
		b := v.(map[string]any)
		want := "私聊 · 我"
		if b["chat_type"] == "group" {
			want = "测试群 · 群聊 · 我"
		}
		if b["display_name"] != want || b["source"] != nil {
			t.Fatal(b)
		}
	}
	for _, v := range state["conversations"].([]any) {
		c := v.(map[string]string)
		if c["thread"] == "T1" && (c["title"] != "用户改过的标题" || c["latest_query"] != "Desktop 最新提问") {
			t.Fatal(c)
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(user("更新后的另一个问题"))
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE threads SET name='新标题' WHERE id='T1'`); err != nil {
		t.Fatal(err)
	}
	for _, v := range read()["conversations"].([]any) {
		c := v.(map[string]string)
		if c["thread"] == "T1" && (c["title"] != "新标题" || c["latest_query"] != "更新后的另一个问题") {
			t.Fatal("stale display", c)
		}
	}
	if err := os.Remove(filepath.Join(root, "state_5.sqlite")); err != nil {
		t.Fatal(err)
	}
	if _, ok := read()["error"]; ok {
		t.Fatal("missing metadata blocked management")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starts != 0 {
		t.Fatal("display submitted a turn")
	}
}
func jobMedia(t *testing.T, a *Agent, j job) []core.ConversationMedia {
	t.Helper()
	var encoded string
	if err := a.store.db.QueryRow(`SELECT media FROM jobs WHERE id=?`, j.ID).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	var media []core.ConversationMedia
	if err := json.Unmarshal([]byte(encoded), &media); err != nil {
		t.Fatal(err)
	}
	return media
}

func TestStoreMigratesIPCTransportJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The IPC transport's schema: one active job per thread and native questions.
	_, err = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY,origin TEXT NOT NULL,source TEXT NOT NULL,platform TEXT NOT NULL,thread TEXT NOT NULL,revision INTEGER NOT NULL,prompt TEXT NOT NULL,client_message TEXT NOT NULL UNIQUE,turn TEXT NOT NULL DEFAULT '',state TEXT NOT NULL,owner TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX active_thread ON jobs(thread) WHERE state IN ('claimed','dispatch','uncertain','waiting');
CREATE TABLE questions (job TEXT,request TEXT,body TEXT,answers TEXT,state TEXT);
INSERT INTO jobs(id,origin,source,platform,thread,revision,prompt,client_message,state,owner) VALUES
('claimed','o','{}','feishu','T1',1,'a','c1','claimed','old'),('dispatch','o','{}','feishu','T2',1,'b','c2','dispatch',''),
('uncertain','o','{}','feishu','T3',1,'c','c3','uncertain',''),('waiting','o','{}','feishu','T4',1,'d','c4','waiting',''),
('done','o','{}','feishu','T1',1,'e','c5','finished',''),('creating','o','{}','feishu','',1,'f','c6','create_uncertain','')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	want := map[string]string{"claimed": "queued", "dispatch": "submit_unknown", "uncertain": "submit_unknown", "waiting": "running", "done": "finished", "creating": "create_uncertain"}
	for id, state := range want {
		if count(t, s, `SELECT count(*) FROM jobs WHERE id=? AND state=? AND client_message!=''`, id, state) != 1 {
			t.Fatal("old job state not carried over", id)
		}
	}
	if count(t, s, `SELECT count(*) FROM sqlite_master WHERE name='active_thread'`) != 0 || count(t, s, `SELECT count(*) FROM sqlite_master WHERE name='submitting_thread'`) != 1 {
		t.Fatal("submission index not replaced")
	}
	// A creation sent before send times were recorded gets a fresh ten minutes.
	if count(t, s, `SELECT count(*) FROM jobs WHERE id='creating' AND submitted>?`, time.Now().Unix()-60) != 1 || count(t, s, `SELECT count(*) FROM jobs WHERE id!='creating' AND submitted!=0`) != 0 {
		t.Fatal("creation send time not initialized")
	}
	// Reopening an already migrated store changes nothing.
	s.db.Close()
	if s, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	if count(t, s, `SELECT count(*) FROM jobs WHERE state='submit_unknown'`) != 2 {
		t.Fatal("migration not idempotent")
	}
}

func TestCodexServerAllowlistRestartAndDeclinedRequests(t *testing.T) {
	f := newFake(t)
	f.serverRequest = true
	s := newCodexServer(testCodexPath(t))
	s.launch = f.launch
	s.timeout = time.Second
	defer s.Close()
	ctx := context.Background()
	for _, method := range []string{"turn/start", "thread/resume", "thread/start", "thread/queue/start", "thread/archive"} {
		if err := s.call(ctx, method, wire{}, nil); err == nil || !strings.Contains(err.Error(), "codex-method-not-allowed") {
			t.Fatal("method outside the allowlist reached codex", method, err)
		}
	}
	if err := s.checkThread(ctx, "T1"); err != nil {
		t.Fatal(err)
	}
	var rejected *rpcError
	if err := s.checkThread(ctx, "missing"); !errors.As(err, &rejected) || s.proc == nil {
		t.Fatal("rejection should keep the codex process", err)
	}
	// The child exits: the next call starts a new one.
	s.mu.Lock()
	s.proc.stop()
	<-s.proc.done
	s.mu.Unlock()
	if err := s.checkThread(ctx, "T1"); err != nil {
		t.Fatal("codex not restarted", err)
	}
	// A response lost mid-request is an unknown outcome, never "not sent".
	f.mu.Lock()
	f.dropAdd = true
	f.mu.Unlock()
	if err := s.queueAdd(ctx, "T1", []codexInput{{Type: "text", Text: "x"}}, "client"); !errors.Is(err, errNoResponse) {
		t.Fatal("lost response not reported as an unknown outcome", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.launches != 2 || f.declinedRequests != 1 || f.adds != 1 {
		t.Fatal("restart or server request handling", f.launches, f.declinedRequests, f.adds)
	}
	for _, method := range f.methods {
		if method != "initialize" && !codexMethods[method] {
			t.Fatal("unexpected method sent", method)
		}
	}
}

func TestUnavailableCodexKeepsMessageQueuedForRetry(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	a.codex.path = filepath.Join(t.TempDir(), "missing-codex")
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='queued' AND error LIKE 'codex-request-not-sent%'`) != 1 {
		t.Fatal("unsent message not kept for retry")
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=?`, noticeCodexUnavailable) != 0 {
		t.Fatal("brief outage reported")
	}
	age(a.watch.submitFail, 2*time.Minute)
	a.watch.retryAt = map[string]time.Time{}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND state='sent'`, noticeCodexUnavailable) != 1 {
		t.Fatal("lasting outage not reported")
	}
	a.codex.path = testCodexPath(t)
	a.watch.retryAt = map[string]time.Time{}
	step(t, a)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 1 || f.starts != 1 || len(a.watch.submitFail) != 0 {
		t.Fatal("message not sent once codex was back", f.adds)
	}
}

func TestNotFoundAfterTwoMissesNeverResends(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil
	step(t, a)
	// The user deletes the queued message in Desktop.
	f.mu.Lock()
	f.threads["T1"].queue = nil
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 {
		t.Fatal("a single miss finished the message")
	}
	for id := range a.watch.missedAt {
		a.watch.missedAt[id] = time.Now().Add(-11 * time.Second)
	}
	step(t, a)
	f.mu.Lock()
	adds := f.adds
	f.mu.Unlock()
	if adds != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND error='not-found'`) != 1 || !strings.Contains(p.sent[len(p.sent)-1].text, "没有自动重发") {
		t.Fatal("missing message resent or not reported", adds)
	}
}

func TestArchivedConversationEndsItsMessagesOnlyAfterLastingRejection(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil // The message stays in Codex's queue.
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	replies := len(p.sent) // the /bind confirmation
	// The user archives the conversation: its history stays readable, its queue does not.
	f.mu.Lock()
	f.threads["T1"].archived = true
	f.mu.Unlock()
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending' AND error LIKE '%is archived'`) != 1 || len(p.sent) != replies {
		t.Fatal("a brief rejection ended the message")
	}
	age(a.watch.readFail, 2*time.Minute)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 || len(p.sent) != replies+1 || !strings.Contains(p.sent[replies].text, "继续重试") {
		t.Fatal("refusal lasting a minute ended the message or was not reported")
	}
	replies++
	age(a.watch.readFail, 11*time.Minute)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND error='thread-unreadable'`) != 1 || len(p.sent) != replies+1 || !strings.Contains(p.sent[replies].text, "没有自动重发") {
		t.Fatal("lasting rejection left the message waiting")
	}
	// A new message is retried while Codex rejects it, the user is told after
	// a minute, and it ends after ten.
	accept(t, a, p, incoming("A", "DM", "m2", "again"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='queued' AND error LIKE '%is archived'`) != 1 {
		t.Fatal("rejected message not kept for retry")
	}
	retry := func(elapsed time.Duration) {
		age(a.watch.submitFail, elapsed)
		a.watch.retryAt = map[string]time.Time{}
		step(t, a)
	}
	retry(2 * time.Minute)
	if len(p.sent) != replies+2 || !strings.Contains(p.sent[replies+1].text, "继续重试") {
		t.Fatal("lasting rejection not reported")
	}
	retry(11 * time.Minute)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND error='queue-rejected'`) != 1 || len(p.sent) != replies+3 {
		t.Fatal("rejected message never ended")
	}
	// A rejection that clears in time does not lose the message.
	accept(t, a, p, incoming("A", "DM", "m3", "third"))
	step(t, a)
	f.mu.Lock()
	f.threads["T1"].archived = false
	f.mu.Unlock()
	retry(30 * time.Second)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 2 || count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='third' AND state='pending'`) != 1 {
		t.Fatal("message not sent once Codex accepted it", f.adds)
	}
}

func TestQueueReadFailureOnlyAffectsQueuedMessages(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m1", "first"))
	step(t, a) // m1 is running in Desktop.
	f.mu.Lock()
	f.threads["T1"].unloaded = true // m2 stays in Codex's queue.
	f.mu.Unlock()
	a.wakeThread = nil
	accept(t, a, p, incoming("A", "DM", "m2", "second"))
	step(t, a)
	f.mu.Lock()
	f.threads["T1"].refuse = "thread/queue/list"
	f.mu.Unlock()
	step(t, a)
	age(a.watch.readFail, 11*time.Minute)
	f.finish("T1", "FIRST", false)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='first' AND state='finished' AND error=''`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='FIRST' AND state='sent'`) != 1 {
		t.Fatal("a failed queue read affected a message found in history")
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='second' AND state='finished' AND error='thread-unreadable'`) != 1 {
		t.Fatal("lasting queue refusal did not end the queued message")
	}
}

func TestMissTimeStartsAfterTheQueueIsRead(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m1", "first"))
	step(t, a)
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil
	accept(t, a, p, incoming("A", "DM", "m2", "second"))
	step(t, a)
	f.finish("T1", "FIRST", false)
	f.mu.Lock()
	f.threads["T1"].queue = nil // m2 leaves the queue; its turn is not written yet.
	f.slowFull = 300 * time.Millisecond
	f.mu.Unlock()
	started := time.Now()
	step(t, a) // Reading m1's result takes a while before the queue is read.
	var id string
	if err := a.store.db.QueryRow(`SELECT id FROM jobs WHERE prompt='second'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if first := a.watch.missedAt[id]; first.Sub(started) < 300*time.Millisecond {
		t.Fatal("miss timed from before the queue was read", first.Sub(started))
	}
}

func TestDisconnectionDoesNotCountTowardRefusal(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	// Codex is unreachable for two minutes, then refuses the first read.
	a.codex.path = filepath.Join(t.TempDir(), "missing-codex")
	a.codex.Close()
	step(t, a)
	age(a.watch.readFail, 2*time.Minute)
	a.codex.path = testCodexPath(t)
	f.mu.Lock()
	f.threads["T1"].refuse = "thread/queue/list"
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 {
		t.Fatal("time spent disconnected ended the message on its first refusal")
	}
	// The same holds for submission: eleven minutes unreachable, then one refusal.
	accept(t, a, p, incoming("A", "DM", "m2", "again"))
	a.codex.path = filepath.Join(t.TempDir(), "missing-codex")
	a.codex.Close()
	step(t, a)
	age(a.watch.submitFail, 11*time.Minute)
	a.watch.retryAt = map[string]time.Time{}
	a.codex.path = testCodexPath(t)
	f.mu.Lock()
	f.threads["T1"].refuse = "thread/queue/add"
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE prompt='again' AND state='queued'`) != 1 {
		t.Fatal("time spent disconnected ended the submission on its first refusal")
	}
}

func TestBlockedCreationNoticeDoesNotHoldBackLaterResult(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{failure: &core.DeliveryError{Code: 230002}} // Feishu refuses the message.
	attempts := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("permission-required")
		}
		return &fakeDraft{submit: func() error {
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt)
			f.mu.Unlock()
			return nil
		}}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND state='blocked'`, noticeCreationFailed) != 1 {
		t.Fatal("failure notice not blocked")
	}
	p.mu.Lock()
	p.failure = nil
	p.mu.Unlock()
	if err := a.RetryConversationCreation(context.Background(), "ingress:app:tenant:first", ""); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.finish("T3", "FINAL", false)
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='FINAL' AND state='sent'`) != 1 {
		t.Fatal("old failure notice held back the result")
	}
}

func TestCreationLostAfterSendIsReportedDespiteEarlierFailure(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	attempts := 0
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("permission-required")
		}
		return &fakeDraft{submit: func() error { return nil }}, nil // Desktop never shows the conversation.
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	if err := a.RetryConversationCreation(context.Background(), "ingress:app:tenant:first", ""); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-120`); err != nil {
		t.Fatal(err)
	}
	step(t, a) // "still checking" is sent
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-600`); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_failed' AND error=?`, errCreationLost.Error()) != 1 {
		t.Fatal("creation not given up after ten minutes")
	}
	last := p.sent[len(p.sent)-1].text
	if !strings.Contains(last, "再执行一次") || count(t, a.store, `SELECT count(*) FROM outbox WHERE (kind LIKE 'create_failed%' OR kind=?) AND state='sent'`, noticeCreationLost) != 2 {
		t.Fatal("risk of retrying swallowed by the earlier failure notice", last)
	}
	// The user retries; this attempt fails before sending. It still reports,
	// and the earlier attempt may have run.
	attempts = 0
	if err := a.RetryConversationCreation(context.Background(), "ingress:app:tenant:first", ""); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind LIKE 'create_failed%' AND state='sent'`) != 2 {
		t.Fatal("second identical failure not reported")
	}
	state := a.ConversationState().(map[string]any)
	if messages := state["messages"].([]any); len(messages) != 1 || messages[0].(map[string]string)["possibly_sent"] != "true" {
		t.Fatal("earlier send no longer flagged", messages)
	}
}

func TestMigratedCreationFindsItsOldFirstTurn(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error { return fmt.Errorf("desktop-draft-still-shown-after-send") }}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	// The conversation was created before the upgrade, which recorded the
	// upgrade time as the send time, and the user has continued it in Desktop.
	old := time.Now().Add(-time.Hour).Unix()
	th := uiThread("T3", "original")
	th.turns[0].StartedAt = old
	th.turns[0].CompletedAt = old + 1
	th.turns[0].Status = "completed"
	th.turns[0].Items = append(th.turns[0].Items, codexItem{Type: "agentMessage", Phase: "final_answer", Text: "OLD-FIRST"})
	for i := 0; i < 6; i++ {
		th.turns = append(th.turns, codexTurn{ID: fmt.Sprintf("later%d", i), Status: "completed", StartedAt: old + int64(i+1), CompletedAt: old + int64(i+1)})
	}
	f.mu.Lock()
	f.threads["T3"] = th
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE thread='T3' AND state='finished' AND error='' AND submitted=?`, old) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='OLD-FIRST'`) != 1 {
		t.Fatal("first turn beyond the latest page not found")
	}
}

func TestCreationRecoveredAfterCrashBeforeKeyStaysQuiet(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error { return fmt.Errorf("desktop-draft-still-shown-after-send") }}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	// Brodge stopped after recording the send, possibly before the key.
	if _, err := a.store.db.Exec(`UPDATE jobs SET state='create_sending'`); err != nil {
		t.Fatal(err)
	}
	if err := a.store.recover(); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_verifying'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE job='ingress:app:tenant:first'`) != 0 {
		t.Fatal("recovered creation claimed a send or notified within the first minute")
	}
}

func TestCodexUnreachableWhileWatchingKeepsWaitingAndTellsUser(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	a.codex.path = filepath.Join(t.TempDir(), "missing-codex")
	a.codex.Close()
	step(t, a)
	age(a.watch.readFail, 2*time.Minute)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='running'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND state='sent'`, noticeReadUnavailable) != 1 {
		t.Fatal("unreachable codex ended the message or was not reported")
	}
	a.codex.path = testCodexPath(t)
	f.finish("T1", "FINAL", false)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='FINAL' AND state='sent'`) != 1 || len(a.watch.readFail) != 0 {
		t.Fatal("result not delivered once codex was back")
	}
}

func TestStaleSubmittingIsReconciledWithoutRestart(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil
	accept(t, a, p, incoming("A", "DM", "m1", "first"))
	step(t, a)
	// The state update after a successful queue add was lost.
	if _, err := a.store.db.Exec(`UPDATE jobs SET state='submitting'`); err != nil {
		t.Fatal(err)
	}
	accept(t, a, p, incoming("A", "DM", "m2", "second"))
	step(t, a)
	step(t, a)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 2 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 2 {
		t.Fatal("stale submission held the conversation or was resent", f.adds)
	}
}

func TestQueuedBehindRunningTurnIsNotReportedIdle(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	f.threads["T1"] = uiThread("T1", "long task") // Desktop is running another turn.
	a.wakeThread = func(context.Context, string) error { return nil }
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "next"))
	step(t, a)
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-600`); err != nil {
		t.Fatal(err)
	}
	a.watch.wokeAt["T1"] = time.Now().Add(-5 * time.Minute)
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=?`, noticeDesktopIdle) != 0 {
		t.Fatal("message waiting behind a running turn reported as idle")
	}
	// The turn ends and Desktop has not taken the message yet: idle counts from now.
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	f.finish("T1", "done", false)
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=?`, noticeDesktopIdle) != 0 {
		t.Fatal("idle notice sent before Desktop was idle for 90 seconds")
	}
}

func TestFullTurnDecodesProtocolItems(t *testing.T) {
	// Reasoning content is a list of strings, unlike user message content.
	raw := `{"data":[{"id":"t1","status":"completed","startedAt":1,"completedAt":2,"itemsView":"full","items":[
{"type":"userMessage","id":"u","clientId":"c1","content":[{"type":"text","text":"hi","text_elements":[]},{"type":"localImage","path":"/tmp/a.png"}]},
{"type":"reasoning","id":"r","summary":["thinking"],"content":["raw reasoning"]},
{"type":"commandExecution","id":"x","command":"ls","status":"completed","commandActions":[]},
{"type":"agentMessage","id":"a","text":"progress","phase":"commentary"},
{"type":"agentMessage","id":"b","text":"done","phase":"final_answer"}]}],"nextCursor":null}`
	var page turnPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	turn := page.Data[0]
	if !turn.hasClient("c1") || turn.Items[0].Content[1].Path != "/tmp/a.png" || classify(turn).Text != "done" {
		t.Fatal("protocol turn misread", turn)
	}
}

func TestStalledCodexInputTimesOut(t *testing.T) {
	r, w := io.Pipe() // Nobody reads: codex stopped reading its input.
	defer r.Close()
	p := &codexProcess{stdin: w, lines: make(chan []byte), done: make(chan struct{})}
	started := time.Now()
	if _, err := p.call(context.Background(), 100*time.Millisecond, "thread/queue/list", wire{}); !errors.Is(err, errNoResponse) || time.Since(started) > 2*time.Second {
		t.Fatal("blocked write not treated as an unknown outcome", err)
	}
	w.Close()
}

func TestOnlyCompletedTurnsReportAndAbandonedTurnsAreIncomplete(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	// An outside reader sees a running turn as interrupted without completedAt.
	f.mu.Lock()
	turn := &f.threads["T1"].turns[0]
	turn.Status = "interrupted"
	turn.Items = append(turn.Items, codexItem{Type: "agentMessage", Phase: "final_answer", Text: "NOT_YET"})
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='running'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE body LIKE '%NOT_YET%'`) != 0 {
		t.Fatal("running turn reported as finished")
	}
	// Desktop quit mid-turn and later ran another message in this conversation.
	f.mu.Lock()
	th := f.threads["T1"]
	th.turns = append(th.turns, codexTurn{ID: "later", Status: "completed", StartedAt: time.Now().Unix(), CompletedAt: time.Now().Unix()})
	f.mu.Unlock()
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='finished' AND error='incomplete'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE body LIKE '%NOT_YET%'`) != 0 {
		t.Fatal("abandoned turn not reported as incomplete")
	}
}

func TestCUJ_UnloadedConversationIsWokenAndIdleNoticeNeverBlocksFinal(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	woken := 0
	a.wakeThread = func(context.Context, string) error { woken++; return nil } // Desktop does not respond.
	step(t, a)
	step(t, a)
	if woken != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 {
		t.Fatal("queued message not woken exactly once", woken)
	}
	for id := range a.watch.idleAt {
		a.watch.idleAt[id] = time.Now().Add(-2 * time.Minute)
	}
	a.watch.wokeAt["T1"] = time.Now().Add(-2 * time.Minute)
	step(t, a) // An idle conversation is woken again.
	step(t, a)
	if woken != 2 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=?`, noticeDesktopIdle) != 1 {
		t.Fatal("idle conversation not woken again or user not told", woken)
	}
	// The notice cannot be delivered; the final answer still goes out.
	if _, err := a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE kind=?`, noticeDesktopIdle); err != nil {
		t.Fatal(err)
	}
	if err := f.wake(context.Background(), "T1"); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.finish("T1", "FINAL", false)
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='FINAL' AND state='sent'`) != 1 {
		t.Fatal("undeliverable notice blocked the final answer")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 1 || f.starts != 1 {
		t.Fatal("waking resent the message")
	}
}

func TestUnsentStallNoticeIsDroppedWhenFinished(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{failure: &core.DeliveryError{Code: 230020}}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	j, err := scanJob(a.store.db.QueryRow(`SELECT ` + jobCols + ` FROM jobs`))
	if err != nil {
		t.Fatal(err)
	}
	if err = a.store.notice(j, noticeStalled, "stalled"); err != nil {
		t.Fatal(err)
	}
	// An earlier send attempt had an unknown outcome; it must not be retried.
	if _, err = a.store.db.Exec(`UPDATE outbox SET state='uncertain' WHERE kind=?`, noticeStalled); err != nil {
		t.Fatal(err)
	}
	f.finish("T1", "FINAL", false)
	if err = a.watchJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND state='skipped'`, noticeStalled) != 1 {
		t.Fatal("stale notice still pending after the result")
	}
}

func TestQuestionsBecomeTextAndAnswerIsNextMessage(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	accept(t, a, p, incoming("A", "DM", "q", "ask me"))
	step(t, a)
	f.mu.Lock()
	turn := &f.threads["T1"].turns[0]
	turn.Items = append(turn.Items, codexItem{Type: "agentMessage", Phase: "final_answer", Delivery: "async", Text: "颜色？", Questions: []codexQuestion{{Title: "颜色？", Options: []string{"红色", "蓝色"}}}})
	f.mu.Unlock()
	f.finish("T1", "请回答上面的问题。", false)
	step(t, a)
	step(t, a)
	var body string
	if err := a.store.db.QueryRow(`SELECT body FROM outbox WHERE kind='result'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "请回答上面的问题。") || !strings.Contains(body, "颜色？\n1. 红色\n2. 蓝色") || strings.Count(body, "颜色？") != 1 {
		t.Fatal("question not forwarded as text", body)
	}
	answer := incoming("A", "DM", "a", "2")
	answer.ConversationOrigin.ParentID = "bot-" + p.sent[len(p.sent)-1].uuid
	accept(t, a, p, answer)
	step(t, a)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adds != 2 || f.threads["T1"].turns[1].Items[0].Content[0].Text != privateRoutingContext+"\n\n2" {
		t.Fatal("answer not sent as the next message of the same conversation")
	}
}

func TestFinalPhaseIsRequired(t *testing.T) {
	for _, phase := range []string{"analysis", "commentary"} {
		r := classify(codexTurn{Status: "completed", Items: []codexItem{{Type: "agentMessage", Phase: phase, Text: "PROCESS_MUST_NOT_LEAK"}}})
		if r.Text != "" {
			t.Fatalf("phase %q leaked: %q", phase, r.Text)
		}
	}
	r := classify(codexTurn{Status: "completed", Items: []codexItem{{Type: "agentMessage", Phase: "commentary", Text: "progress"}, {Type: "agentMessage", Phase: "final_answer", Text: "final"}}})
	if r.Text != "final" || r.Category != "" {
		t.Fatal(r)
	}
	// Histories without phases keep only the last text.
	r = classify(codexTurn{Status: "completed", Items: []codexItem{{Type: "agentMessage", Text: "first"}, {Type: "agentMessage", Text: "last"}}})
	if r.Text != "last" {
		t.Fatal(r)
	}
}

func TestFirstCreationEvidenceRequiresSameText(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	f.threads["T3"] = uiThread("T3", "  hello\n\nworld \n")
	f.threads["T4"] = uiThread("T4", "hello world and more")
	f.threads["T5"] = &fakeThread{}
	f.threads["T6"] = &fakeThread{turns: []codexTurn{{ID: "t6", Status: "inProgress", StartedAt: time.Now().Unix()}}}
	ctx := context.Background()
	if turn, err := a.firstCreationTurn(ctx, "T3", "hello world"); err != nil || turn.ID != "ui-turn-T3" {
		t.Fatal("composer whitespace changes rejected", err)
	}
	if _, err := a.firstCreationTurn(ctx, "T4", "hello world"); !errors.Is(err, errCreationMismatch) {
		t.Fatal("different text accepted", err)
	}
	// Neither can rule the conversation out: it may still become the new one.
	if _, err := a.firstCreationTurn(ctx, "T5", "hello world"); err == nil || errors.Is(err, errCreationMismatch) {
		t.Fatal("conversation without a first turn accepted or ruled out", err)
	}
	if _, err := a.firstCreationTurn(ctx, "missing", "hello world"); err == nil || errors.Is(err, errCreationMismatch) {
		t.Fatal("unreadable conversation accepted or ruled out", err)
	}
	if _, err := a.firstCreationTurn(ctx, "T6", "hello world"); err == nil || errors.Is(err, errCreationMismatch) {
		t.Fatal("first turn without its user message accepted or ruled out", err)
	}
}

func TestCreationGivesUpOnlyAfterTenMinutesWithoutEvidence(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error { return nil }}, nil // Desktop never created it.
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_verifying'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE job='ingress:app:tenant:first'`) != 0 {
		t.Fatal("missing conversation reported before Desktop could write it")
	}
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-120`); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_uncertain'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='creation_reconciling'`) != 1 {
		t.Fatal("slow creation not reported as reconciling")
	}
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-600`); err != nil {
		t.Fatal(err)
	}
	// A new conversation that never becomes readable, such as a subagent,
	// does not keep the creation open past ten minutes.
	a.creationIndex = func(ctx context.Context) ([]string, error) {
		ids, err := f.ids(ctx)
		return append(ids, "T9"), err
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_failed'`) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND body LIKE '%再执行一次%'`, noticeCreationLost) != 1 {
		t.Fatal("creation without evidence never became retryable, or the risk of retrying was not explained")
	}
	if err := a.RetryConversationCreation(context.Background(), "ingress:app:tenant:first", ""); err != nil {
		t.Fatal(err)
	}
}

func TestAmbiguousCreationGivesUpAsPossiblyExecuted(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt)
			f.threads["T4"] = uiThread("T4", prompt)
			f.mu.Unlock()
			return nil
		}}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_verifying' AND error='creation-candidates-ambiguous'`) != 1 || count(t, a.store, `SELECT count(*) FROM bindings`) != 0 {
		t.Fatal("ambiguous creation bound a conversation")
	}
	if _, err := a.store.db.Exec(`UPDATE jobs SET submitted=submitted-700`); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_failed' AND error=?`, errCreationLost.Error()) != 1 || count(t, a.store, `SELECT count(*) FROM outbox WHERE kind=? AND body LIKE '%可能已经执行%'`, noticeCreationLost) != 1 {
		t.Fatal("ambiguous creation kept the entry blocked or hid the risk of retrying")
	}
}

func TestIdenticalFirstMessagesFromTwoEntriesBindTheirOwnConversations(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	created := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error {
			created++
			id := fmt.Sprintf("N%d", created)
			f.mu.Lock()
			f.threads[id] = uiThread(id, prompt)
			if created == 1 {
				f.threads[id] = &fakeThread{} // Its first turn is written late.
			}
			f.mu.Unlock()
			return nil
		}}, nil
	}
	if err := a.HandleConversation(context.Background(), p, incoming("A", "DM", "a", "你好")); err != nil {
		t.Fatal(err)
	}
	group := incoming("A", "G", "b", "你好")
	group.ConversationOrigin.ChatType = "group"
	if err := a.HandleConversation(context.Background(), p, group); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	step(t, a)
	f.mu.Lock()
	f.threads["N1"] = uiThread("N1", "你好")
	f.mu.Unlock()
	for i := 0; i < 3; i++ {
		step(t, a)
	}
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE id='ingress:app:tenant:a' AND thread='N1'`) != 1 || count(t, a.store, `SELECT count(*) FROM jobs WHERE id='ingress:app:tenant:b' AND thread='N2'`) != 1 {
		t.Fatal("an entry was bound to the other entry's conversation", created)
	}
}

func TestRetryLeavesNoticeBeingSentToFinish(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	attempts := 0
	a.prepareNew = func(_ context.Context, prompt string) (desktopDraft, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("permission-required")
		}
		return &fakeDraft{submit: func() error {
			f.mu.Lock()
			f.threads["T3"] = uiThread("T3", prompt)
			f.mu.Unlock()
			return nil
		}}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	if err := a.advanceCreation(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Feishu is still delivering the failure notice when the user retries.
	if _, err := a.store.db.Exec(`UPDATE outbox SET state='sending' WHERE kind=?`, noticeCreationFailed); err != nil {
		t.Fatal(err)
	}
	if err := a.RetryConversationCreation(context.Background(), "ingress:app:tenant:first", ""); err != nil {
		t.Fatal(err)
	}
	// Feishu then rejects it.
	if _, err := a.store.db.Exec(`UPDATE outbox SET state='blocked' WHERE kind LIKE 'create_failed%'`); err != nil {
		t.Fatal(err)
	}
	step(t, a)
	f.finish("T3", "FINAL", false)
	step(t, a)
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM outbox WHERE kind='result' AND body='FINAL' AND state='sent'`) != 1 {
		t.Fatal("notice rejected during a retry held back the result")
	}
}

func TestSecondMissNeedsAFreshHistoryRead(t *testing.T) {
	f := newFake(t)
	a := testAgent(t, f)
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind T1"))
	f.mu.Lock()
	f.threads["T1"].unloaded = true
	f.mu.Unlock()
	a.wakeThread = nil
	accept(t, a, p, incoming("A", "DM", "m", "hello"))
	step(t, a)
	f.mu.Lock()
	f.threads["T1"].queue = nil
	f.mu.Unlock()
	step(t, a)
	for id := range a.watch.missedAt {
		a.watch.missedAt[id] = time.Now().Add(-9500 * time.Millisecond)
	}
	f.mu.Lock()
	f.slowQueue = 700 * time.Millisecond
	f.mu.Unlock()
	step(t, a) // History is read 9.5 s after the first miss; the queue read ends after 10 s.
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='pending'`) != 1 {
		t.Fatal("history read less than ten seconds after the first miss ended the message")
	}
}

func TestDraftNotSentFailsBeforeAnyReconciliation(t *testing.T) {
	a := testAgent(t, newFake(t))
	p := &fakePlatform{}
	a.prepareNew = func(context.Context, string) (desktopDraft, error) {
		return &fakeDraft{submit: func() error { return fmt.Errorf("%w: desktop-draft-changed-before-send", errDraftNotSent) }}, nil
	}
	accept(t, a, p, incoming("A", "DM", "first", "original"))
	step(t, a)
	if count(t, a.store, `SELECT count(*) FROM jobs WHERE state='create_failed'`) != 1 {
		t.Fatal("draft that was never sent is not retryable")
	}
}

// Opt in only with an explicitly authorized disposable Desktop conversation.
// This uses the installed Desktop's codex program and wakes the real Desktop.
func TestLiveQueueAuthorizedDesktopThread(t *testing.T) {
	thread := os.Getenv("BRODGE_TEST_DESKTOP_THREAD")
	if thread == "" {
		t.Skip("requires an explicitly authorized Desktop thread")
	}
	a, err := New(map[string]any{"language": "zh", "state_dir": filepath.Join(t.TempDir(), "state")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	a.metadataRoot, _ = desktopStateRoot()
	p := &fakePlatform{}
	accept(t, a, p, incoming("A", "DM", "bind", "/bind "+thread))
	token := fmt.Sprintf("BRODGE-LIVE-%d", time.Now().UnixNano())
	accept(t, a, p, incoming("A", "DM", "live", "只回复 "+token+"，不要做别的。"))
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		step(t, a)
		p.mu.Lock()
		for _, d := range p.sent {
			if d.o.MessageID == "live" && strings.Contains(d.text, token) {
				p.mu.Unlock()
				return
			}
		}
		p.mu.Unlock()
		time.Sleep(2 * time.Second)
	}
	var state, e string
	_ = a.store.db.QueryRow(`SELECT state,error FROM jobs WHERE prompt LIKE ?`, "%"+token+"%").Scan(&state, &e)
	t.Fatal("no result from Desktop", state, e)
}

// Opt in only when a disposable new Desktop conversation is authorized. The
// test binary must run as the signed Brodge app, which has Accessibility.
func TestLiveCreateDesktopConversation(t *testing.T) {
	if os.Getenv("BRODGE_TEST_CREATE") != "1" {
		t.Skip("requires an explicitly authorized new Desktop conversation")
	}
	a, err := New(map[string]any{"language": "zh", "state_dir": filepath.Join(t.TempDir(), "state")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	p := &fakePlatform{}
	token := fmt.Sprintf("BRODGE-CREATE-OK-%d", time.Now().UnixNano())
	accept(t, a, p, incoming("A", "DM", "create", "只回复 "+token+"，不要做别的。"))
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		step(t, a)
		var thread, state, e string
		_ = a.store.db.QueryRow(`SELECT thread,state,error FROM jobs WHERE id='ingress:app:tenant:create'`).Scan(&thread, &state, &e)
		t.Logf("thread=%s state=%s error=%s", thread, state, e)
		if state == "finished" || state == "create_failed" {
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, d := range p.sent {
				t.Logf("reply: %s", d.text)
			}
			if state != "finished" || e != "" || len(p.sent) == 0 || !strings.Contains(p.sent[len(p.sent)-1].text, token) {
				t.Fatal("creation did not return the requested reply", state, e)
			}
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatal("creation timed out")
}
