package codexdesktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// The codex program bundled with Desktop. Using it keeps the queue and history
// schema at Desktop's own version; nothing in Desktop is modified.
const defaultCodexPath = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"

// Brodge only adds messages to Codex's shared queue and reads history. Any
// other method could load a conversation or start a turn outside Desktop.
var codexMethods = map[string]bool{"thread/queue/add": true, "thread/queue/list": true, "thread/turns/list": true}

// errNotSent means the request never reached codex, so retrying cannot repeat it.
var errNotSent = errors.New("codex-request-not-sent")

// errNoResponse means codex may have applied the request; callers must reconcile.
var errNoResponse = errors.New("codex-no-response")

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type codexProcess struct {
	stdin  io.WriteCloser
	lines  chan []byte
	done   chan struct{}
	stop   func()
	nextID int
	write  sync.Mutex
}

// codexServer owns one private `codex app-server` child. Requests are
// serialized; a timeout or broken pipe discards the process and the next
// request starts a new one.
type codexServer struct {
	mu      sync.Mutex
	path    string
	launch  func(path string) (io.WriteCloser, io.ReadCloser, func(), error)
	timeout time.Duration
	proc    *codexProcess
	stamp   time.Time
	agent   string // userAgent reported by the running codex
}

func newCodexServer(path string) *codexServer {
	if path == "" {
		path = defaultCodexPath
	}
	return &codexServer{path: path, launch: launchCodex, timeout: 15 * time.Second}
}

func launchCodex(path string) (io.WriteCloser, io.ReadCloser, func(), error) {
	cmd := exec.Command(path, "app-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	stop := func() {
		// Closing stdin lets codex exit normally; kill only if it does not.
		_ = stdin.Close()
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}
	return stdin, stdout, stop, nil
}

func (s *codexServer) start(ctx context.Context) (*codexProcess, error) {
	info, err := os.Stat(s.path)
	if err != nil {
		return nil, fmt.Errorf("codex-unavailable: %w", err)
	}
	if s.proc != nil {
		select {
		case <-s.proc.done:
			s.closeLocked() // codex exited; start a new one.
		default:
			// A Desktop update replaces the bundled program; follow its new schema.
			if !info.ModTime().Equal(s.stamp) {
				s.closeLocked()
			}
		}
	}
	if s.proc != nil {
		return s.proc, nil
	}
	stdin, stdout, stop, err := s.launch(s.path)
	if err != nil {
		return nil, fmt.Errorf("codex-start-failed: %w", err)
	}
	p := &codexProcess{stdin: stdin, lines: make(chan []byte, 16), done: make(chan struct{}), stop: stop}
	go p.read(stdout)
	result, err := p.call(ctx, s.timeout, "initialize", map[string]any{"clientInfo": map[string]string{"name": "brodge", "title": "Brodge", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}})
	if err != nil {
		p.stop()
		return nil, fmt.Errorf("codex-initialize-failed: %w", err)
	}
	var userAgent struct {
		UserAgent string `json:"userAgent"`
	}
	_ = json.Unmarshal(result, &userAgent)
	if err = p.send(ctx, s.timeout, map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		p.stop()
		return nil, fmt.Errorf("codex-initialize-failed: %w", err)
	}
	s.proc, s.stamp, s.agent = p, info.ModTime(), userAgent.UserAgent
	return p, nil
}

// userAgent starts codex if needed and returns the version it reports.
func (s *codexServer) userAgent(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.start(ctx); err != nil {
		return "", err
	}
	return s.agent, nil
}

func (p *codexProcess) read(stdout io.ReadCloser) {
	defer close(p.done)
	r := bufio.NewReaderSize(stdout, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(line, &m) == nil {
				switch {
				case m.Method != "" && len(m.ID) > 0:
					// Brodge never loads a conversation, so it has nothing to approve.
					// Reply without blocking this reader on a pending write.
					go p.send(context.Background(), 15*time.Second, map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "unsupported by Brodge"}})
				case m.Method == "" && len(m.ID) > 0:
					select {
					case p.lines <- line:
					default: // No caller waits for an unexpected response.
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// errWriteTimeout means codex stopped reading its input; part of the line may
// have been written.
var errWriteTimeout = errors.New("codex-write-timeout")

// send writes one line. A codex that stops reading cannot block the caller:
// the write is abandoned after the timeout and the caller discards the
// process, which unblocks the write.
func (p *codexProcess) send(ctx context.Context, timeout time.Duration, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	written := make(chan error, 1)
	go func() {
		p.write.Lock()
		defer p.write.Unlock()
		_, err := p.stdin.Write(append(b, '\n'))
		written <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err = <-written:
		return err
	case <-timer.C:
		return errWriteTimeout
	case <-ctx.Done():
		return errWriteTimeout
	}
}

func (p *codexProcess) call(ctx context.Context, timeout time.Duration, method string, params any) (json.RawMessage, error) {
	p.nextID++
	id := p.nextID
	if err := p.send(ctx, timeout, map[string]any{"id": id, "method": method, "params": params}); errors.Is(err, errWriteTimeout) {
		return nil, errNoResponse
	} else if err != nil {
		// A failed pipe write leaves no complete request line for codex to run.
		return nil, errNotSent
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line := <-p.lines:
			var m struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if json.Unmarshal(line, &m) != nil || m.ID != id {
				continue
			}
			if m.Error != nil {
				return nil, m.Error
			}
			return m.Result, nil
		case <-p.done:
			return nil, errNoResponse
		case <-timer.C:
			return nil, errNoResponse
		case <-ctx.Done():
			return nil, errNoResponse
		}
	}
}

func (s *codexServer) call(ctx context.Context, method string, params, out any) error {
	if !codexMethods[method] {
		return fmt.Errorf("codex-method-not-allowed: %s", method)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.start(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", errNotSent, err)
	}
	result, err := p.call(ctx, s.timeout, method, params)
	var rejected *rpcError
	if err != nil && !errors.As(err, &rejected) {
		// The process state is unknown after a lost response; start over.
		s.closeLocked()
	}
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(result, out)
}

func (s *codexServer) closeLocked() {
	if s.proc != nil {
		s.proc.stop()
		s.proc = nil
	}
}

func (s *codexServer) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

type codexInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
}

type codexQuestion struct {
	Title   string   `json:"title"`
	Options []string `json:"options"`
}

type codexItem struct {
	*DelegationItem
	Type      string          `json:"type"`
	ClientID  string          `json:"clientId"`
	Content   []codexInput    `json:"content"`
	Text      string          `json:"text"`
	Phase     string          `json:"phase"`
	Delivery  string          `json:"delivery"`
	Questions []codexQuestion `json:"questions"`
}

// Keep only the type of unrelated items. Different item types reuse fields
// such as content and output with incompatible shapes.
func (item *codexItem) UnmarshalJSON(data []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	if head.Type == "mcpToolCall" || head.Type == "functionCallOutput" {
		*item = codexItem{Type: head.Type, DelegationItem: decodeDelegationItem(data)}
		return nil
	}
	if head.Type != "userMessage" && head.Type != "agentMessage" {
		*item = codexItem{Type: head.Type}
		return nil
	}
	type plain codexItem
	if err := json.Unmarshal(data, (*plain)(item)); err != nil {
		return err
	}
	item.DelegationItem = nil
	return nil
}

type codexTurn struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	StartedAt   int64           `json:"startedAt"`
	CompletedAt int64           `json:"completedAt"`
	Error       json.RawMessage `json:"error"`
	Items       []codexItem     `json:"items"`
}

// hasClient reports whether a user message in this turn carries the client
// message ID. Desktop keeps the ID when it merges a queued message into a turn.
func (t codexTurn) hasClient(id string) bool {
	for _, item := range t.Items {
		if item.Type == "userMessage" && item.ClientID == id {
			return true
		}
	}
	return false
}

func (s *codexServer) queueAdd(ctx context.Context, thread string, input []codexInput, clientID string) error {
	return s.call(ctx, "thread/queue/add", map[string]any{"threadId": thread, "input": input, "clientUserMessageId": clientID}, nil)
}

// queued returns the client message IDs waiting in a conversation's queue.
func (s *codexServer) queued(ctx context.Context, thread string) (map[string]bool, error) {
	ids := map[string]bool{}
	cursor := ""
	for {
		var page struct {
			Data []struct {
				ClientUserMessageID string `json:"clientUserMessageId"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		params := map[string]any{"threadId": thread}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := s.call(ctx, "thread/queue/list", params, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Data {
			ids[item.ClientUserMessageID] = true
		}
		if page.NextCursor == "" {
			return ids, nil
		}
		cursor = page.NextCursor
	}
}

type turnPage struct {
	Data       []codexTurn `json:"data"`
	NextCursor string      `json:"nextCursor"`
}

func (s *codexServer) turnPage(ctx context.Context, thread, cursor string, limit int, full, oldestFirst bool) (turnPage, error) {
	params := map[string]any{"threadId": thread, "limit": limit, "sortDirection": "desc", "itemsView": "summary"}
	if full {
		params["itemsView"] = "full"
	}
	if oldestFirst {
		params["sortDirection"] = "asc"
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	var page turnPage
	err := s.call(ctx, "thread/turns/list", params, &page)
	return page, err
}

// recentTurns returns turns newest first, down to the first turn that started
// before since. Turns without a start time never end the search. since=0
// reads the whole history.
func (s *codexServer) recentTurns(ctx context.Context, thread string, since int64) ([]codexTurn, error) {
	var turns []codexTurn
	cursor, limit := "", 5
	for {
		page, err := s.turnPage(ctx, thread, cursor, limit, false, false)
		if err != nil {
			return nil, err
		}
		turns = append(turns, page.Data...)
		for _, t := range page.Data {
			if since > 0 && t.StartedAt > 0 && t.StartedAt < since {
				return turns, nil
			}
		}
		if page.NextCursor == "" {
			return turns, nil
		}
		cursor, limit = page.NextCursor, 20
	}
}

// fullTurn reads one recent turn with every item.
func (s *codexServer) fullTurn(ctx context.Context, thread, id string) (codexTurn, error) {
	cursor := ""
	for {
		page, err := s.turnPage(ctx, thread, cursor, 5, true, false)
		if err != nil {
			return codexTurn{}, err
		}
		for _, t := range page.Data {
			if t.ID == id {
				return t, nil
			}
		}
		if page.NextCursor == "" {
			return codexTurn{}, fmt.Errorf("turn-not-found")
		}
		cursor = page.NextCursor
	}
}

// checkThread confirms that a conversation exists and its history is readable.
// It never loads the conversation.
func (s *codexServer) checkThread(ctx context.Context, thread string) error {
	_, err := s.turnPage(ctx, thread, "", 1, false, false)
	return err
}
