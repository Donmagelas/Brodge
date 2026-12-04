package codexdesktop

import (
	"context"
)

// Preflight starts Desktop's bundled codex program and, for an explicit
// conversation, reads its latest turn. It never sends a message, loads a
// conversation or reads authentication files.
func Preflight(ctx context.Context, codex, thread string) (map[string]any, error) {
	out := map[string]any{"initialized": false, "history_loaded": false, "send_attempted": false}
	if thread != "" {
		var err error
		if thread, err = parseThread(thread); err != nil {
			return out, err
		}
	}
	s := newCodexServer(codex)
	defer s.Close()
	agent, err := s.userAgent(ctx)
	if err != nil {
		return out, err
	}
	out["initialized"] = true
	out["user_agent"] = agent
	if thread == "" {
		return out, nil
	}
	page, err := s.turnPage(ctx, thread, "", 1, false, false)
	if err != nil {
		return out, err
	}
	out["history_loaded"] = true
	if len(page.Data) > 0 {
		out["latest_turn_status"] = page.Data[0].Status
		out["latest_turn_completed"] = page.Data[0].CompletedAt != 0
	}
	return out, nil
}
