package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// ──────────────── 群内命令 ────────────────

// cmdActivate 处理 /add — 激活当前群组（仅限管理员）
func (a *App) cmdActivate(ctx context.Context, m *models.Message) error {
	if !isGroup(m.Chat) {
		return a.reply(ctx, m, "⚠️ 此命令只能在群组中使用。", nil)
	}
	if !a.isAdmin(m.From.ID) {
		return nil
	}
	if a.store.IsGroupActivated(m.Chat.ID) {
		return a.reply(ctx, m, "✅ 当前群组已经激活过了。", nil)
	}
	if !a.store.ActivateGroup(m.Chat.ID, groupTitle(m.Chat)) {
		return a.reply(ctx, m, "⚠️ 数据库写入失败，请检查后台日志。", nil)
	}
	return a.replyMode(ctx, m,
		"🚀 **激活成功！**\n\n当前群组已启用 BarkBot 推送功能。\n现在群组成员在此群聊天中 `@绑定了身份的同事` 即可弹出推送按钮。",
		nil, models.ParseModeMarkdownV1)
}

// cmdDeactivate 处理 /del — 取消激活当前群组（仅限管理员）
func (a *App) cmdDeactivate(ctx context.Context, m *models.Message) error {
	if !isGroup(m.Chat) {
		return a.reply(ctx, m, "⚠️ 此命令只能在群组中使用。", nil)
	}
	if !a.isAdmin(m.From.ID) {
		return nil
	}
	if !a.store.IsGroupActivated(m.Chat.ID) {
		return a.reply(ctx, m, "⚠️ 当前群组未激活，无需停用。", nil)
	}
	if !a.store.DeactivateGroup(m.Chat.ID) {
		return a.reply(ctx, m, "⚠️ 停用失败，请检查后台日志。", nil)
	}
	return a.replyMode(ctx, m, "⛔ **已停用！**\n\n本群组已关闭 BarkBot 监听。", nil, models.ParseModeMarkdownV1)
}

// ──────────────── 维护已加入的群组列表 ────────────────

// noteGroup 记录群组 ID 到日志，首次见到该群或群名变化时登记到列表
func (a *App) noteGroup(c models.Chat) {
	log.Printf("INFO 群组消息 - 群组: %s (ID: %d)", c.Title, c.ID)
	title := groupTitle(c)

	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seen[c.ID] != title && a.store.UpsertKnownGroup(c.ID, title) {
		a.seen[c.ID] = title
	}
}

// forgetGroup 清理群组记录和缓存，重新入群后可再次登记
func (a *App) forgetGroup(chatID int64) {
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	a.store.ForgetGroup(chatID)
	delete(a.seen, chatID)
}

// trackMembership 监听 Bot 自身的入群 / 退群：入群登记，退群移除并取消激活
func (a *App) trackMembership(change *models.ChatMemberUpdated) {
	c := change.Chat
	if !isGroup(c) {
		return
	}
	switch change.NewChatMember.Type {
	case models.ChatMemberTypeLeft, models.ChatMemberTypeBanned:
		a.forgetGroup(c.ID)
		log.Printf("INFO Bot 已离开群组: %s (ID: %d)", c.Title, c.ID)
	default:
		a.store.UpsertKnownGroup(c.ID, groupTitle(c))
		log.Printf("INFO Bot 已加入群组: %s (ID: %d)", c.Title, c.ID)
	}
}

// trackMigration 普通群升级为超级群时 chat_id 会变，把记录和激活状态迁移到新 ID
func (a *App) trackMigration(m *models.Message) {
	oldID, newID, title := m.Chat.ID, m.MigrateToChatID, groupTitle(m.Chat)
	activated := a.store.IsGroupActivated(oldID)
	a.forgetGroup(oldID)
	a.store.UpsertKnownGroup(newID, title)
	if activated {
		a.store.ActivateGroup(newID, title)
	}
	log.Printf("INFO 群组已升级为超级群: %s (%d → %d)", title, oldID, newID)
}

// ──────────────── 群组管理面板（私聊 Bot） ────────────────

func (a *App) showGroupList(ctx context.Context, q *models.CallbackQuery) error {
	refresh := row(button("🔄 刷新", "menu:groups"))
	groups := a.store.Groups()
	if len(groups) == 0 {
		return a.edit(ctx, q,
			"👥 群组管理\n\n暂无群组记录。\n\n"+
				"把 Bot 拉进群后会自动出现在这里；Bot 之前就在的群，等群里有人发一条消息后也会出现。",
			keyboard(refresh, row(backToMenu)))
	}

	active := 0
	var rows [][]models.InlineKeyboardButton
	for _, g := range groups {
		mark := "⚪"
		if g.Activated || a.cfg.AllowedGroups[g.ChatID] {
			mark = "✅"
			active++
		}
		rows = append(rows, row(button(mark+" "+g.Title, fmt.Sprintf("grp:view:%d", g.ChatID))))
	}
	rows = append(rows, refresh, row(backToMenu))

	err := a.edit(ctx, q,
		fmt.Sprintf("👥 群组管理\n\n已加入 %d 个群组，其中 %d 个已启用推送。\n✅ 已启用　⚪ 未启用\n\n点击群组进行管理：", len(groups), active),
		keyboard(rows...))
	// 点「刷新」但内容没变化时 Telegram 会报 not modified，忽略即可
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "not modified") {
		return nil
	}
	return err
}

// onGroupCallback 处理群组管理按钮（grp:<动作>:<chat_id>）
func (a *App) onGroupCallback(ctx context.Context, q *models.CallbackQuery, arg string) error {
	action, rawID, _ := strings.Cut(arg, ":")
	chatID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return nil
	}
	title, known := a.store.GroupTitle(chatID)
	if !known {
		title = unknownGroup
	}

	switch action {
	case "view":
		return a.showGroup(ctx, q, chatID, "")

	case "on":
		notice := "🚀 已启用推送。"
		if !a.store.ActivateGroup(chatID, title) {
			notice = "⚠️ 启用失败，请检查后台日志。"
		}
		return a.showGroup(ctx, q, chatID, notice)

	case "off":
		a.store.DeactivateGroup(chatID)
		return a.showGroup(ctx, q, chatID, "⛔ 已停用推送。")

	case "leave": // 退群不可撤销（需要重新被拉进群），先二次确认
		return a.edit(ctx, q,
			fmt.Sprintf("🚪 确定让 Bot 退出群组「%s」吗？\n\n退出后该群的推送会停用，要恢复需要重新把 Bot 拉进群。", title),
			keyboard(row(
				button("✅ 确定退出", fmt.Sprintf("grp:leaveyes:%d", chatID)),
				button("❌ 取消", fmt.Sprintf("grp:view:%d", chatID)),
			)))

	case "leaveyes":
		_, err := a.tg.LeaveChat(ctx, &bot.LeaveChatParams{ChatID: chatID})
		if err != nil && !notInGroup(err) { // 本来就不在群里时，直接清理记录
			log.Printf("ERROR 退出群组 %d 失败: %v", chatID, err)
			return a.edit(ctx, q, "⚠️ 退出群组失败，请稍后重试。", keyboard(row(backToGroups)))
		}
		a.forgetGroup(chatID)
		return a.edit(ctx, q, "✅ 已退出该群组。", keyboard(row(backToGroups)))

	case "forget":
		a.forgetGroup(chatID)
		return a.edit(ctx, q, "🗑 已移除该群组记录。", keyboard(row(backToGroups)))
	}
	return nil
}

// notInGroup Telegram 明确表示 Bot 不在该群
func notInGroup(err error) bool {
	return errors.Is(err, bot.ErrorForbidden) || errors.Is(err, bot.ErrorBadRequest)
}

// showGroup 渲染单个群组的详情页
func (a *App) showGroup(ctx context.Context, q *models.CallbackQuery, chatID int64, notice string) error {
	title, known := a.store.GroupTitle(chatID)

	// 向 Telegram 实时查询，确认 Bot 还在群里，并刷新群名 / 人数
	inGroup, memberCount := true, -1
	chat, err := a.tg.GetChat(ctx, &bot.GetChatParams{ChatID: chatID})
	if err == nil {
		if chat.Title != "" && chat.Title != title {
			title, known = chat.Title, true
			a.store.UpsertKnownGroup(chatID, title)
		}
		var n int
		if n, err = a.tg.GetChatMemberCount(ctx, &bot.GetChatMemberCountParams{ChatID: chatID}); err == nil {
			memberCount = n
		}
	}
	if err != nil {
		if notInGroup(err) {
			inGroup = false
		} else { // 网络抖动等情况：不下结论，照常显示已保存的信息
			log.Printf("WARN 查询群组 %d 信息失败: %v", chatID, err)
		}
	}
	if !known {
		if !inGroup {
			return a.edit(ctx, q, "⚠️ 该群组记录已不存在。", keyboard(row(backToGroups)))
		}
		title = unknownGroup
	}

	fixed, activated := a.cfg.AllowedGroups[chatID], a.store.IsGroupActivated(chatID)
	status := "⚪ 未启用"
	switch {
	case fixed:
		status = "✅ 已启用（.env 白名单固定）"
	case activated:
		status = "✅ 已启用"
	}

	text := fmt.Sprintf("👥 %s\n\nID: %d\n推送: %s", title, chatID, status)
	if memberCount >= 0 {
		text += fmt.Sprintf("\n人数: %d", memberCount)
	}
	if !inGroup {
		text += "\n\n⚠️ Bot 已不在该群组中，可以移除这条记录。"
	}
	if notice != "" {
		text += "\n\n" + notice
	}

	id := strconv.FormatInt(chatID, 10)
	var rows [][]models.InlineKeyboardButton
	if !inGroup {
		rows = append(rows, row(button("🗑 移除记录", "grp:forget:"+id)))
	} else {
		switch {
		case fixed: // 白名单里的群由 .env 控制，面板不提供开关
		case activated:
			rows = append(rows, row(button("⛔ 停用推送", "grp:off:"+id)))
		default:
			rows = append(rows, row(button("🚀 启用推送", "grp:on:"+id)))
		}
		rows = append(rows, row(button("🚪 退出群组", "grp:leave:"+id)))
	}
	rows = append(rows, row(backToGroups))
	return a.edit(ctx, q, text, keyboard(rows...))
}
