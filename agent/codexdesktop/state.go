package codexdesktop

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
var upstreamStatus = regexp.MustCompile(`(?i)(?:"(?:httpStatusCode|status_code|status)"\s*:\s*|\b(?:http|status(?: code)?)\s+)(?:429|502|503|504)\b`)

func parseThread(s string) (string, error) {
	if strings.HasPrefix(s, "codex://") {
		u, err := url.Parse(s)
		if err != nil || u.Host != "threads" || u.User != nil || u.Fragment != "" || (u.Query().Get("hostId") != "" && u.Query().Get("hostId") != "local") {
			return "", fmt.Errorf("invalid-thread")
		}
		s = strings.TrimPrefix(u.Path, "/")
	}
	if !idPattern.MatchString(s) {
		return "", fmt.Errorf("invalid-thread")
	}
	return s, nil
}

type turnResult struct {
	Category, Text string
}

// classify reads a completed turn. Questions asked through Desktop's question
// form become plain text; the user answers with a new message.
func classify(t codexTurn) turnResult {
	var r turnResult
	var finals, others, questions []string
	for _, item := range t.Items {
		if item.Type != "agentMessage" {
			continue
		}
		if len(item.Questions) > 0 {
			for _, q := range item.Questions {
				questions = append(questions, questionText(q))
			}
			continue
		}
		if item.Delivery == "async" {
			continue
		}
		switch item.Phase {
		case "final_answer":
			finals = append(finals, item.Text)
		case "":
			// Older histories do not mark phases; keep only the last text.
			others = []string{item.Text}
		}
	}
	if len(finals) == 0 {
		finals = others
	}
	r.Text = strings.Join(append(finals, questions...), "\n\n")
	if len(t.Error) > 0 && string(t.Error) != "null" {
		r.Category = "native-error"
		s := strings.ToLower(string(t.Error))
		if strings.Contains(s, "content_filter") {
			r.Category = "content-filter"
		} else if strings.Contains(s, "invalid_encrypted_content") || strings.Contains(s, "invalid signature in thinking block") || strings.Contains(s, "thinking block must be present") || strings.Contains(s, "expected `thinking` or `redacted_thinking`") {
			r.Category = "history-incompatible"
		} else if upstreamStatus.MatchString(s) || strings.Contains(s, "rate_limit_exceeded") || strings.Contains(s, "too many requests") || strings.Contains(s, "overloaded_error") || strings.Contains(s, "service unavailable") {
			r.Category = "upstream-unavailable"
		} else if strings.Contains(s, "stream disconnected") || strings.Contains(s, "incomplete response") {
			r.Category = "stream-error"
		}
		if r.Text == "" {
			r.Text = turnErrorMessage(t)
		}
	}
	if r.Category == "" && strings.Contains(r.Text, "I'm sorry, but I cannot assist with that request.") {
		r.Category = "refusal-observed"
	}
	if r.Category == "" && t.Status != "completed" {
		r.Category = t.Status
	}
	return r
}

func turnErrorMessage(t codexTurn) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(t.Error, &e) != nil {
		return ""
	}
	return e.Message
}

func questionText(q codexQuestion) string {
	text := q.Title
	for i, option := range q.Options {
		text += fmt.Sprintf("\n%d. %s", i+1, option)
	}
	if len(q.Options) > 0 {
		text += "\n回复编号、选项名，或填写自己的答案。"
	}
	return text
}
