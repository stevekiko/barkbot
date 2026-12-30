package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
)

// editFields 可修改的字段对应的图标和中文名
var editFields = map[string]struct{ emoji, label string }{
	fieldDisplayName: {"📝", "显示名称"},
	fieldUsername:    {"🔗", "Telegram 用户名"},
	fieldBarkKey:     {"🔑", "Bark Key"},
}

// Telegram 用户名格式：字母开头，仅含字母、数字、下划线，4~32 位
var usernamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{3,31}$`)

const memberGone = "⚠️ 该成员已被删除"

// normalizeUsername 去掉 @ 并转小写
func normalizeUsername(s string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(s), "@"))
}

// ──────────────── 成员列表 ────────────────

var markdownEscaper = func() *strings.Replacer {
	var pairs []string
	for _, c := range "_*[]()~`>#+-=|{}.!" {
		pairs = append(pairs, string(c), `\`+string(c))
	}
	return strings.NewReplacer(pairs...)
}()

// memberList 生成成员列表的文本（MarkdownV2）和按钮，无成员时按钮为 nil
func (a *App) memberList() (string, *models.InlineKeyboardMarkup) {
	members := a.store.Members()
	if len(members) == 0 {
		return "📋 *成员列表*\n\n_暂无成员，请先添加_", nil
	}
	lines := []string{"📋 *成员列表*\n"}
	var rows [][]models.InlineKeyboardButton
	for i, m := range members {
		lines = append(lines, fmt.Sprintf("`%d`\\. %s  \\(@%s\\)",
			i+1, markdownEscaper.Replace(m.DisplayName), markdownEscaper.Replace(m.Username)))
		rows = append(rows, row(
			button("✏️ "+m.DisplayName, "edit:"+m.Username),
			button("🔔", "test:"+m.Username),
			button("🗑", "del:"+m.Username),
		))
	}
	rows = append(rows, row(backToMenu))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

func (a *App) showMemberList(ctx context.Context, q *models.CallbackQuery) error {
	text, kb := a.memberList()
	fallback := kb
	if kb == nil {
		kb, fallback = keyboard(row(addMember), row(backToMenu)), keyboard(row(backToMenu))
	}
	err := a.editMode(ctx, q, text, kb, models.ParseModeMarkdown)
	if err == nil {
		return nil
	}
	// 格式解析失败时，降级为纯文本显示
	log.Printf("ERROR 显示成员列表失败，改用纯文本: %v", err)
	plain := strings.NewReplacer("*", "", `\`, "", "`", "", "_", "").Replace(text)
	return a.edit(ctx, q, plain, fallback)
}

// ──────────────── 添加成员（分步输入） ────────────────

func (a *App) addStart(ctx context.Context, q *models.CallbackQuery, key sessionKey) error {
	if err := a.edit(ctx, q, "➕ 添加成员\n\n请输入 Telegram 用户名（不含 @）：", keyboard(row(cancelInput))); err != nil {
		return err
	}
	a.sessions.set(key, session{step: stepAddUsername})
	return nil
}

// onSessionInput 处理分步输入中收到的文字
func (a *App) onSessionInput(ctx context.Context, m *models.Message, s session) error {
	key := sessionKey{m.Chat.ID, m.From.ID}
	value := strings.TrimSpace(m.Text)

	switch s.step {
	case stepAddUsername:
		username := normalizeUsername(m.Text)
		if username == "" {
			return a.reply(ctx, m, "⚠️ 用户名不能为空，请重新输入：", nil)
		}
		if _, exists := a.store.Member(username); exists {
			return a.reply(ctx, m, fmt.Sprintf("⚠️ @%s 已存在，请输入其他用户名：", username), nil)
		}
		a.sessions.set(key, session{step: stepAddDisplayName, username: username})
		return a.reply(ctx, m, fmt.Sprintf("👤 用户名: @%s\n\n请输入显示名称：", username), keyboard(row(cancelInput)))

	case stepAddDisplayName:
		if value == "" {
			return a.reply(ctx, m, "⚠️ 显示名称不能为空，请重新输入：", nil)
		}
		s.step, s.displayName = stepAddBarkKey, value
		a.sessions.set(key, s)
		return a.reply(ctx, m, fmt.Sprintf("📝 显示名称: %s\n\n请输入 Bark Key：", value), keyboard(row(cancelInput)))

	case stepAddBarkKey:
		if value == "" {
			return a.reply(ctx, m, "⚠️ Bark Key 不能为空，请重新输入：", nil)
		}
		a.sessions.delete(key)
		if !a.store.AddMember(s.username, s.displayName, value) {
			return a.reply(ctx, m, fmt.Sprintf("⚠️ 添加失败，@%s 可能已存在", s.username), keyboard(row(backToMenu)))
		}
		return a.reply(ctx, m,
			fmt.Sprintf("✅ 成员添加成功\n\n👤 %s\n🔗 @%s\n🔑 Bark Key 已保存", s.displayName, s.username),
			keyboard(row(button("📋 查看成员列表", "menu:list")), row(backToMenu)))

	case stepEditValue:
		return a.editInput(ctx, m, key, s, value)
	}
	return nil
}

// ──────────────── 编辑成员 ────────────────

func (a *App) editMenu(ctx context.Context, q *models.CallbackQuery, key sessionKey, username string) error {
	m, ok := a.store.Member(username)
	if !ok {
		return a.edit(ctx, q, memberGone, nil)
	}
	a.sessions.set(key, session{step: stepEditValue, username: username})

	masked := "***" // Bark Key 脱敏显示，只展示前 6 位
	if len([]rune(m.BarkKey)) > 6 {
		masked = truncate(m.BarkKey, 6) + "..."
	}
	return a.edit(ctx, q,
		fmt.Sprintf("✏️ 修改成员信息\n\n👤 %s\n🔗 @%s\n🔑 %s\n\n选择要修改的字段：", m.DisplayName, username, masked),
		keyboard(
			row(button("📝 修改名称", "editfield:"+fieldDisplayName), button("🔗 修改用户名", "editfield:"+fieldUsername)),
			row(button("🔑 修改 Bark Key", "editfield:"+fieldBarkKey)),
			row(button("⬅️ 返回列表", "menu:list")),
		))
}

func (a *App) editSelectField(ctx context.Context, q *models.CallbackQuery, key sessionKey, field string) error {
	s, ok := a.sessions.get(key)
	info, valid := editFields[field]
	if !ok || s.step != stepEditValue || !valid {
		// 按钮上没有成员信息，Bot 重启或离开过该流程后无法继续
		return a.alert(ctx, q, "⚠️ 操作已过期，请从成员列表重新进入")
	}
	if err := a.answer(ctx, q); err != nil {
		return err
	}
	s.field = field
	a.sessions.set(key, s)

	hint := ""
	if field == fieldUsername {
		hint = "（不含 @）"
	}
	return a.edit(ctx, q, fmt.Sprintf("%s 请输入新的%s%s：", info.emoji, info.label, hint), keyboard(row(cancelInput)))
}

func (a *App) editInput(ctx context.Context, m *models.Message, key sessionKey, s session, value string) error {
	// 用户名需校验格式和重复，不通过时留在当前步骤重新输入
	if s.field == fieldUsername {
		value = normalizeUsername(value)
		if problem := a.checkNewUsername(s.username, value); problem != "" {
			return a.reply(ctx, m, problem, keyboard(row(cancelInput)))
		}
	}

	a.sessions.delete(key)
	if value == "" || s.field == "" {
		return a.reply(ctx, m, "⚠️ 操作失败，请重试", nil)
	}
	if !a.store.UpdateMember(s.username, s.field, value) {
		return a.reply(ctx, m, "⚠️ 更新失败", nil)
	}
	text := fmt.Sprintf("✅ 已更新 @%s 的%s", s.username, editFields[s.field].label)
	if s.field == fieldUsername {
		text = fmt.Sprintf("✅ 用户名已更新：@%s → @%s", s.username, value)
	}
	return a.reply(ctx, m, text, keyboard(row(button("📋 返回列表", "menu:list"), button("⬅️ 主菜单", "menu:back"))))
}

// checkNewUsername 校验新用户名，返回提示文案，空字符串表示通过
func (a *App) checkNewUsername(current, next string) string {
	if !usernamePattern.MatchString(next) {
		return "⚠️ 用户名格式不正确（字母开头，仅含字母、数字、下划线，4~32 位），请重新输入："
	}
	if next == current {
		return "⚠️ 新用户名与当前相同，请重新输入："
	}
	if _, exists := a.store.Member(next); exists {
		return fmt.Sprintf("⚠️ @%s 已被其他成员使用，请重新输入：", next)
	}
	return ""
}

// ──────────────── 删除成员 ────────────────

func (a *App) deleteConfirm(ctx context.Context, q *models.CallbackQuery, username string) error {
	m, ok := a.store.Member(username)
	if !ok {
		return a.edit(ctx, q, memberGone, nil)
	}
	return a.edit(ctx, q,
		fmt.Sprintf("🗑 确认删除\n\n确定要删除 %s（@%s）吗？\n此操作不可恢复！", m.DisplayName, username),
		keyboard(row(button("✅ 确定删除", "delyes:"+username), button("❌ 取消", "menu:list"))))
}

func (a *App) deleteExecute(ctx context.Context, q *models.CallbackQuery, username string) error {
	result := "⚠️ 删除失败"
	if a.store.RemoveMember(username) {
		result = "✅ 已删除"
	}
	if err := a.alert(ctx, q, result); err != nil {
		return err
	}

	// 刷新成员列表
	text, kb := a.memberList()
	if kb == nil {
		return a.edit(ctx, q, "📋 成员列表\n\n暂无成员", keyboard(row(addMember), row(backToMenu)))
	}
	err := a.editMode(ctx, q, text, kb, models.ParseModeMarkdown)
	if err == nil {
		return nil
	}
	log.Printf("ERROR 刷新成员列表失败: %v", err)
	return a.edit(ctx, q, "📋 成员列表（已更新）", keyboard(row(button("📋 刷新列表", "menu:list")), row(backToMenu)))
}

// ──────────────── 测试推送 ────────────────

func (a *App) testSelectMember(ctx context.Context, q *models.CallbackQuery) error {
	members := a.store.Members()
	if len(members) == 0 {
		return a.edit(ctx, q, "暂无成员，请先添加", keyboard(row(addMember), row(backToMenu)))
	}
	var rows [][]models.InlineKeyboardButton
	for _, m := range members {
		rows = append(rows, row(button(fmt.Sprintf("🔔 %s（@%s）", m.DisplayName, m.Username), "test:"+m.Username)))
	}
	rows = append(rows, row(backToMenu))
	return a.edit(ctx, q, "🔔 测试推送\n\n选择要推送的成员：", keyboard(rows...))
}

func (a *App) testSelectLevel(ctx context.Context, q *models.CallbackQuery, username string) error {
	m, ok := a.store.Member(username)
	if !ok {
		return a.edit(ctx, q, memberGone, nil)
	}
	data := "testpush:" + username
	return a.edit(ctx, q,
		fmt.Sprintf("🔔 测试推送\n\n目标: %s\n\n选择通知级别：\n\n", m.DisplayName)+
			"📢 普通 — 正常通知提醒\n⚡ 优先 — 突破专注模式\n🚨 紧急 — 绕过静音，持续响铃",
		keyboard(
			row(button("📢 普通", data+":1")),
			row(button("⚡ 优先", data+":2")),
			row(button("🚨 紧急（绕过静音）", data+":3")),
			row(backToMenu),
		))
}

func (a *App) testExecute(ctx context.Context, q *models.CallbackQuery, arg string) error {
	username, level, ok := parseTarget(arg)
	if !ok {
		return nil
	}
	m, exists := a.store.Member(username)
	if !exists {
		return a.edit(ctx, q, memberGone, nil)
	}
	text := fmt.Sprintf("✅ 推送成功\n\n目标: %s\n级别: %s", m.DisplayName, levelLabels[level])
	if err := a.bark.Push(ctx, m, level); err != nil {
		text = fmt.Sprintf("❌ 推送失败\n\n目标: %s\n原因: %v", m.DisplayName, err)
	}
	return a.edit(ctx, q, text, keyboard(
		row(button("🔔 继续测试", "menu:test")),
		row(button("📋 成员列表", "menu:list"), button("⬅️ 主菜单", "menu:back")),
	))
}

// parseTarget 解析按钮数据中的 <用户名>:<级别>
func parseTarget(arg string) (username string, level int, ok bool) {
	username, raw, found := strings.Cut(arg, ":")
	level, err := strconv.Atoi(raw)
	if !found || err != nil || levelLabels[level] == "" {
		return "", 0, false
	}
	return username, level, true
}
