package codexdesktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
)

// A message accepted behind a failed /fallback must not run on the old binding.
const failedFallbackRevision = -1

func (a *Agent) consumeInbox(ctx context.Context) error {
	var app, tenant, message, source, platform, body, acceptedThread, afterBinding, handoffFrom string
	var mediaJSON string
	var acceptedRevision int
	err := a.store.db.QueryRow(`SELECT app,tenant,message,source,platform,body,bound_thread,bound_revision,after_binding,media,handoff_from FROM inbox i WHERE state='ready' AND (after_binding='' OR EXISTS(SELECT 1 FROM inbox prior WHERE prior.app=i.app AND prior.tenant=i.tenant AND prior.message=i.after_binding AND prior.state='done')) ORDER BY rowid LIMIT 1`).Scan(&app, &tenant, &message, &source, &platform, &body, &acceptedThread, &acceptedRevision, &afterBinding, &mediaJSON, &handoffFrom)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var origin core.ConversationOrigin
	if json.Unmarshal([]byte(source), &origin) != nil {
		return fmt.Errorf("invalid-inbox-origin")
	}
	a.mu.Lock()
	p := a.platforms[platform]
	a.mu.Unlock()
	sender, ok := p.(core.DurableConversationPlatform)
	if !ok || !sender.AcceptConversationOrigin(origin) {
		_, err = a.store.db.Exec(`UPDATE inbox SET state='blocked' WHERE app=? AND tenant=? AND message=?`, app, tenant, message)
		return err
	}
	var media []core.ConversationMedia
	if err = json.Unmarshal([]byte(mediaJSON), &media); err != nil {
		return err
	}
	if len(media) == 0 && origin.ParentID != "" && !strings.HasPrefix(strings.TrimSpace(body), "/") {
		if resolver, ok := p.(core.ConversationMediaPlatform); ok {
			media, err = resolver.ResolveConversationMedia(ctx, origin)
			if err != nil {
				return a.rejectMedia(app, tenant, message, source, platform, err)
			}
		}
	}
	if len(media) > 0 {
		media, err = a.prepareMedia(ctx, p, origin, media)
		if err != nil {
			return a.rejectMedia(app, tenant, message, source, platform, err)
		}
		if _, err = a.store.db.Exec(`UPDATE inbox SET media=? WHERE app=? AND tenant=? AND message=?`, marshalMedia(media), app, tenant, message); err != nil {
			return err
		}
	}
	a.i18n.DetectAndSet(body)
	key := originKey(origin)
	fields := strings.Fields(body)
	command := ""
	if len(fields) > 0 && strings.HasPrefix(fields[0], "/") {
		command = strings.ToLower(fields[0])
	}
	validatedThread := ""
	validationError := ""
	if command == "/fallback" && len(fields) == 1 {
		err = a.store.db.QueryRow(`SELECT thread FROM fallbacks WHERE origin=?`, key).Scan(&validatedThread)
		switch {
		case err == sql.ErrNoRows:
			validationError = "这个聊天还没有设置备用会话。"
		case err != nil:
			return err
		default:
			if _, e := a.codex.queued(ctx, validatedThread); e != nil {
				validationError = "备用会话队列暂时不可用，当前绑定未变。"
			}
		}
	}
	if (command == "/bind" || command == "/switch") && len(fields) == 2 {
		validatedThread, err = parseThread(fields[1])
		if err != nil {
			validationError = a.i18n.T(core.MsgDesktopBindUsage)
		} else if command == "/switch" && !a.store.linked(key, validatedThread) {
			validationError = a.i18n.T(core.MsgDesktopAllowed)
		} else if a.codex.checkThread(ctx, validatedThread) != nil {
			validationError = a.i18n.T(core.MsgDesktopOffline)
		}
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	if err = tx.QueryRow(`SELECT state FROM inbox WHERE app=? AND tenant=? AND message=?`, app, tenant, message).Scan(&state); err != nil {
		return err
	}
	if state != "ready" {
		return nil
	}
	if afterBinding != "" {
		if err = tx.QueryRow(`SELECT bound_thread,bound_revision,handoff_from FROM inbox WHERE app=? AND tenant=? AND message=? AND state='done'`, app, tenant, afterBinding).Scan(&acceptedThread, &acceptedRevision, &handoffFrom); err != nil {
			return fmt.Errorf("resolve earlier binding: %w", err)
		}
	}
	responseID := "ingress:" + app + ":" + tenant + ":" + message
	reply := func(text string) error { return a.store.output(tx, responseID, "reply", source, platform, text) }
	var thread, currentHandoff string
	var revision int
	bindingErr := tx.QueryRow(currentBinding, key).Scan(&thread, &revision, &currentHandoff)
	if bindingErr != nil && bindingErr != sql.ErrNoRows {
		return bindingErr
	}
	switch command {
	case "/fallback":
		if len(fields) != 1 {
			validationError = "请单独发送 /fallback 切到这个聊天的备用会话。"
		}
		if validationError == "" {
			var currentFallback string
			err = tx.QueryRow(`SELECT thread FROM fallbacks WHERE origin=?`, key).Scan(&currentFallback)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if validatedThread != currentFallback {
				validationError = "备用会话设置已变更，请重新发送 /fallback。"
			}
		}
		if validationError != "" {
			acceptedRevision = failedFallbackRevision
			err = reply(validationError)
			break
		}
		acceptedThread, acceptedRevision, handoffFrom = thread, revision, currentHandoff
		title := a.commandThreadTitles(ctx, validatedThread)[validatedThread]
		if thread == validatedThread {
			text := "当前已在备用会话：" + title
			if origin.ChatType == "p2p" && currentHandoff == "" {
				text += "。没有记录上一次切换的来源。要查旧任务，请告诉我任务名和当时的要求。"
			}
			err = reply(text)
			break
		}
		if err = bindTx(tx, key, validatedThread); err != nil {
			return err
		}
		acceptedThread, acceptedRevision, handoffFrom = validatedThread, revision+1, thread
		message := "已切到备用会话：" + title + "。接下来发的新消息会进这里；旧任务不会自动重做。"
		if thread != "" {
			var outstanding int
			if err = tx.QueryRow(`SELECT count(*) FROM jobs WHERE origin=? AND thread=? AND state IN ('queued','submitting','submit_unknown','pending','running')`, key, thread).Scan(&outstanding); err != nil {
				return err
			}
			if outstanding > 0 {
				message += fmt.Sprintf("\n原会话还有 %d 条未结束的消息，仍可能执行或回传结果。", outstanding)
			}
			message += "\n切回原会话：/switch " + thread
		}
		err = reply(message)
	case "/bind", "/switch":
		if len(fields) != 2 {
			err = reply(a.i18n.T(core.MsgDesktopBindUsage))
		} else if validationError != "" {
			err = reply(validationError)
		} else {
			err = bindTx(tx, key, validatedThread)
			if errors.Is(err, errPrivateFallback) {
				err = reply(err.Error())
			} else if err == nil {
				if err = tx.QueryRow(currentBinding, key).Scan(&acceptedThread, &acceptedRevision, &handoffFrom); err != nil {
					return err
				}
				err = reply(a.i18n.Tf(core.MsgDesktopBound, a.commandThreadTitles(ctx, validatedThread)[validatedThread]))
			}
		}
	case "/list":
		rows, e := tx.Query(`SELECT thread FROM binding_threads WHERE origin=? ORDER BY rowid`, key)
		if e != nil {
			return e
		}
		var ids []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			ids = append(ids, id)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if len(ids) == 0 {
			err = reply(a.i18n.T(core.MsgDesktopUnbound))
		} else {
			titles := a.commandThreadTitles(ctx, ids...)
			entries := make([]string, 0, len(ids))
			for _, id := range ids {
				label := titles[id]
				if id == thread {
					label = "▶ " + label
				}
				entries = append(entries, label+"\n/switch "+id)
			}
			current := a.i18n.T(core.MsgDesktopUnbound)
			if bindingErr == nil {
				current = a.i18n.Tf(core.MsgDesktopCurrent, titles[thread])
			}
			err = reply(a.i18n.Tf(core.MsgDesktopList, strings.Join(entries, "\n\n")) + "\n\n" + current)
		}
	case "/current":
		if bindingErr == sql.ErrNoRows {
			err = reply(a.i18n.T(core.MsgDesktopUnbound))
		} else {
			err = reply(a.i18n.Tf(core.MsgDesktopCurrent, a.commandThreadTitles(ctx, thread)[thread]))
		}
	case "/help":
		err = reply(a.i18n.T(core.MsgDesktopHelp))
	case "":
		thread, revision = acceptedThread, acceptedRevision
		if revision == failedFallbackRevision {
			err = reply("刚才切换备用会话失败，这条消息没有提交。请先用 /current 核对会话，再决定是否重发。")
		} else if strings.TrimSpace(body) == "" && len(media) == 0 {
			err = reply(a.i18n.T(core.MsgDesktopText))
		} else if thread == "" {
			// The first input stays durable while UI creates and submits its turn.
			// Following unbound inputs depend on this inbox row, not a mutable binding.
			if strings.HasPrefix(body, privateMessageHeader) {
				body = "【飞书原消息】\n\n" + body
			}
			_, err = tx.Exec(`INSERT INTO jobs(id,origin,source,platform,thread,revision,prompt,client_message,state,media) VALUES(?,?,?,?,'',0,?,?,'create_pending',?)`, responseID, key, source, platform, body, uuid.NewString(), marshalMedia(media))
			if err == nil {
				_, err = tx.Exec(`UPDATE inbox SET state='creating' WHERE app=? AND tenant=? AND message=?`, app, tenant, message)
			}
			if err != nil {
				return err
			}
			return tx.Commit()
		} else {
			err = a.acceptText(tx, origin, key, source, platform, thread, revision, body, media, reply)
		}
	case "/unsupported-attachment":
		err = reply(a.i18n.T(core.MsgDesktopMediaUnsupported))
	default:
		err = reply(a.i18n.T(core.MsgDesktopUnsupported))
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE inbox SET state='done',bound_thread=?,bound_revision=?,handoff_from=? WHERE app=? AND tenant=? AND message=?`, acceptedThread, acceptedRevision, handoffFrom, app, tenant, message); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Agent) acceptText(tx *sql.Tx, o core.ConversationOrigin, key, source, platform, thread string, revision int, body string, media []core.ConversationMedia, reply func(string) error) error {
	// Normal replies can follow a recorded bot message. Topic parent/root is
	// ambiguous and cannot identify a nested reply; ordinary text uses binding.
	replyJob := ""
	if o.ParentID != "" && o.ThreadID == "" && o.RootID == "" {
		var targetSource string
		// A card already has a verified receipt while an edit is pending.
		err := tx.QueryRow(`SELECT job,source FROM outbox WHERE message=? AND (state='sent' OR kind IN ('card','result:card'))`, o.ParentID).Scan(&replyJob, &targetSource)
		if err == nil {
			var target core.ConversationOrigin
			if err = json.Unmarshal([]byte(targetSource), &target); err != nil {
				return err
			}
			if originKey(target) != key {
				return reply(a.i18n.T(core.MsgDesktopForeign))
			}
			var targetThread, state, category, previousPrompt string
			var onFallback bool
			err = tx.QueryRow(`SELECT thread,state,error,prompt,EXISTS(SELECT 1 FROM fallbacks WHERE origin=? AND thread=?) FROM jobs WHERE id=? AND origin=?`, key, thread, replyJob, key).Scan(&targetThread, &state, &category, &previousPrompt, &onFallback)
			if err == nil {
				if onFallback && thread != targetThread {
					if state != "finished" || category == "" {
						return reply("引用的消息属于原会话。要在备用会话继续，请直接发一条新消息说明要做什么。")
					}
					// Only carry the task the user explicitly quoted, not the original turn's history.
					body = fmt.Sprintf("用户引用了原会话的一条报错。原请求（仅供核对，执行结果未确认）：%q\n请先核对已有结果，避免重复执行。用户这次说：%s", previewText(previousPrompt, 1200), body)
				} else {
					thread = targetThread
				}
			} else if err != sql.ErrNoRows {
				return err
			}
		} else if err != sql.ErrNoRows {
			return err
		}
	}
	id := uuid.NewString()
	if _, err := tx.Exec(`INSERT INTO jobs(id,origin,source,platform,thread,revision,prompt,client_message,state,media) VALUES(?,?,?,?,?,?,?,?,'queued',?)`, id, key, source, platform, thread, revision, body, uuid.NewString(), marshalMedia(media)); err != nil {
		return err
	}
	return a.startCard(tx, id, source, platform, body)
}
