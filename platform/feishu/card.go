package feishu

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func (p *Platform) ReplyCard(ctx context.Context, origin core.ConversationOrigin, uuid string, card core.ConversationCard) (string, error) {
	if !p.AcceptConversationOrigin(origin) {
		return "", fmt.Errorf("feishu: invalid card origin")
	}
	return p.replyBody(ctx, origin, uuid, "interactive", renderCard(card))
}

func (p *Platform) UpdateCard(ctx context.Context, origin core.ConversationOrigin, message string, card core.ConversationCard) error {
	if !p.AcceptConversationOrigin(origin) || message == "" {
		return fmt.Errorf("feishu: invalid card target")
	}
	body := larkim.NewPatchMessageReqBodyBuilder().Content(renderCard(card)).Build()
	req := larkim.NewPatchMessageReqBuilder().MessageId(message).Body(body).Build()
	resp, err := p.client.Im.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu: card update outcome unknown")
	}
	if !resp.Success() {
		return &core.DeliveryError{Code: resp.Code}
	}
	return nil
}

func renderCard(c core.ConversationCard) string {
	type element = map[string]any
	plain := func(text string) element { return element{"tag": "plain_text", "content": text} }
	color, status := "blue", "⏳ 处理中"
	switch {
	case c.TrackingLost:
		color, status = "orange", "⚠️ 跟踪中断"
	case c.NoResult:
		color, status = "orange", "⚠️ 暂无结果"
	case c.Failed:
		color, status = "red", "❌ 执行失败"
	case c.Done && c.Forwarded:
		color, status = "green", "📨 已转达"
	case c.Done:
		color, status = "green", "✅ 已完成"
	case c.WaitingApproval:
		color, status = "orange", "⏸ 等待授权"
	case c.Dispatch != "" && c.StartedAt == 0:
		status = "📨 已派发"
	case c.Dispatch != "":
		status = "⏳ 执行中"
	}
	end := c.CompletedAt
	if !c.Done {
		end = c.RefreshedAt
	}
	if !c.WaitingApproval && c.StartedAt > 0 && end >= c.StartedAt {
		status += " · " + (time.Duration(end-c.StartedAt) * time.Second).String()
	}
	if c.Title != "" {
		status += " · " + c.Title
	}
	var elements []element
	if !c.Done || c.StepCount > 0 {
		title, description := "执行过程", "准备中…"
		if c.StartedAt > 0 {
			description = "正在处理…"
		}
		if c.StepCount > 0 {
			title = fmt.Sprintf("执行过程（%d 步）", c.StepCount)
			description = "• " + strings.Join(c.Steps, "\n• ")
			if c.StepCount > len(c.Steps) {
				description = fmt.Sprintf("最近 %d 步\n", len(c.Steps)) + description
			}
		}
		elements = append(elements, element{
			"tag": "collapsible_panel", "expanded": !c.Done,
			"header": element{"title": plain(title), "icon": element{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"}, "icon_position": "right", "icon_expanded_angle": 180},
			"border": element{"color": "grey", "corner_radius": "8px"}, "padding": "8px 12px 8px 12px",
			"elements": []element{{"tag": "div", "text": plain(description)}},
		})
	}
	if c.Done {
		elements = append(elements, element{"tag": "markdown", "content": c.Answer})
	} else if c.WaitingApproval {
		elements = append(elements, element{"tag": "div", "text": plain("请在 Mac 的 Codex 执行会话中确认授权。")})
	} else if c.StepCount > 0 && c.LastProgressAt > 0 && c.RefreshedAt >= c.LastProgressAt {
		age := c.RefreshedAt - c.LastProgressAt
		progress := "刚刚有新进展"
		if age >= 60 {
			progress = fmt.Sprintf("上次进展 %d 分 %d 秒前", age/60, age%60)
		} else if age > 0 {
			progress = fmt.Sprintf("上次进展 %d 秒前", age)
		}
		elements = append(elements, element{"tag": "markdown", "content": "<font color='grey'>🕐 " + progress + "</font>"})
	} else {
		elements = append(elements, element{"tag": "markdown", "content": "<font color='grey'>等待回答…</font>"})
	}
	if c.StartedAt > 0 && c.Tools >= 0 {
		footer := fmt.Sprintf("工具调用 %d 次", c.Tools)
		if c.Model != "" {
			footer += " · " + c.Model
		}
		elements = append(elements, element{"tag": "hr"}, element{"tag": "div", "text": element{"tag": "plain_text", "content": footer, "text_size": "notation", "text_color": "grey"}})
	}
	return marshalBody(element{
		"schema": "2.0", "config": element{"update_multi": true, "summary": element{"content": status}},
		"header": element{"template": color, "title": plain(status)},
		"body":   element{"elements": elements},
	})
}
