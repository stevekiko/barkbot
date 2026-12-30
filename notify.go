package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// onMention 处理群组中的 @提醒：为每个已注册的成员弹出通知级别按钮。
// 只看文字消息，图片等媒体的说明文字不触发。
func (a *App) onMention(ctx context.Context, m *models.Message) error {
	if !isGroup(m.Chat) {
		return nil
	}
	usernames := mentions(m)
	if len(usernames) == 0 {
		return nil
	}
	// .env 白名单固定启用，其余群组需先激活
	if !a.cfg.AllowedGroups[m.Chat.ID] && !a.store.IsGroupActivated(m.Chat.ID) {
		return nil
	}

	for _, username := range usernames {
		member, ok := a.store.Member(username)
		if !ok {
			continue
		}
		data := "push:" + username
		err := a.reply(ctx, m,
			fmt.Sprintf("📨 通知 %s（@%s）\n\n选择通知级别：", member.DisplayName, username),
			keyboard(
				row(button("📢 普通", data+":1"), button("⚡ 优先", data+":2")),
				row(button("🚨 紧急（绕过静音）", data+":3")),
			))
		if err != nil {
			return err
		}
	}
	return nil
}

// mentions 提取消息中 @ 的用户名（小写、去重，保持出现顺序）
func mentions(m *models.Message) []string {
	units := utf16.Encode([]rune(m.Text))
	seen := map[string]bool{}
	var names []string
	for _, e := range m.Entities {
		if e.Type != models.MessageEntityTypeMention {
			continue
		}
		name := strings.ToLower(strings.TrimPrefix(entityText(units, e), "@"))
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// onPushCallback 处理推送按钮：
//   - push:<用户名>:<级别>     发起推送
//   - critical_yes:<用户名>    确认紧急推送
//   - critical_no:<用户名>     取消紧急推送
func (a *App) onPushCallback(ctx context.Context, q *models.CallbackQuery, action, arg string) error {
	if err := a.answer(ctx, q); err != nil {
		return err
	}
	switch action {
	case "critical_yes":
		return a.doPush(ctx, q, arg, levelCritical)
	case "critical_no":
		name := arg
		if m, ok := a.store.Member(arg); ok {
			name = m.DisplayName
		}
		return a.edit(ctx, q, fmt.Sprintf("❌ 已取消向 %s 发送紧急通知", name), nil)
	}

	username, level, ok := parseTarget(arg)
	if !ok {
		return nil
	}
	if level == levelCritical { // 紧急通知需要二次确认
		return a.confirmCritical(ctx, q, username)
	}
	return a.doPush(ctx, q, username, level)
}

func (a *App) confirmCritical(ctx context.Context, q *models.CallbackQuery, username string) error {
	m, ok := a.store.Member(username)
	if !ok {
		return a.edit(ctx, q, fmt.Sprintf("⚠️ @%s 已被移除", username), nil)
	}
	warning := ""
	if hour := a.now().Hour(); hour >= 22 || hour < 8 { // 休息时段额外警告
		warning = "\n\n🌙 当前是休息时间，请三思！"
	}
	return a.edit(ctx, q,
		fmt.Sprintf("⚠️ 紧急通知确认\n\n你即将向 %s 发送 🚨紧急通知：\n\n", m.DisplayName)+
			"• 绕过对方静音和勿扰模式\n• 以最大音量持续响铃 30 秒\n• 管理员会收到通知记录\n\n"+
			"⛔ 请确认这是真正紧急的事项\n不要无故打扰别人休息！"+warning,
		keyboard(row(
			button("✅ 确认发送", "critical_yes:"+username),
			button("❌ 我再想想", "critical_no:"+username),
		)))
}

// doPush 执行推送。成功后记录日志，紧急推送额外通知所有管理员
func (a *App) doPush(ctx context.Context, q *models.CallbackQuery, username string, level int) error {
	m, ok := a.store.Member(username)
	if !ok {
		return a.edit(ctx, q, fmt.Sprintf("⚠️ @%s 已被移除", username), nil)
	}
	if err := a.bark.Push(ctx, m, level); err != nil {
		return a.edit(ctx, q, fmt.Sprintf("❌ 推送失败\n\n目标: %s\n原因: %v", m.DisplayName, err), nil)
	}

	a.store.LogPush(username, level, q.From.ID)
	sender := strings.TrimSpace(q.From.FirstName + " " + q.From.LastName)
	err := a.edit(ctx, q, fmt.Sprintf("✅ 通知已发送\n\n📨 %s → %s\n👤 发送人: %s\n🕐 %s",
		levelLabels[level], m.DisplayName, sender, a.now().Format("15:04")), nil)

	// 即使群内消息更新失败，紧急推送也要留下记录
	if level == levelCritical {
		a.notifyAdmins(ctx, q, m, sender)
	}
	return err
}

// notifyAdmins 紧急推送后私聊通知所有管理员
func (a *App) notifyAdmins(ctx context.Context, q *models.CallbackQuery, m Member, sender string) {
	chatTitle := unknownGroup
	if q.Message.Message != nil {
		chatTitle = groupTitle(q.Message.Message.Chat)
	} else if q.Message.InaccessibleMessage != nil {
		chatTitle = groupTitle(q.Message.InaccessibleMessage.Chat)
	}
	text := fmt.Sprintf("🚨 紧急推送记录\n\n👤 发送人: %s (ID: %d)\n🎯 目标: %s (@%s)\n💬 群组: %s\n🕐 时间: %s",
		sender, q.From.ID, m.DisplayName, m.Username, chatTitle, a.now().Format("2006-01-02 15:04:05"))
	for _, id := range a.cfg.AdminIDs {
		if _, err := a.tg.SendMessage(ctx, &bot.SendMessageParams{ChatID: id, Text: text}); err != nil {
			log.Printf("WARN 无法通知管理员 %d: %v", id, err)
		}
	}
}
