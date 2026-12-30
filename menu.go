package main

import (
	"context"

	"github.com/go-telegram/bot/models"
)

const mainMenuText = "🔔 BarkBot 管理面板\n\n选择操作："

const helpText = "ℹ️ 使用帮助\n\n" +
	"【管理面板（私聊 Bot）】\n" +
	"➕ 添加成员 — 分步引导添加\n" +
	"📋 成员列表 — 查看 / 修改 / 删除\n" +
	"👥 群组管理 — 查看已加入的群组，启用 / 停用 / 退出\n" +
	"🔔 测试推送 — 向成员发送测试通知\n\n" +
	"【群组使用】\n" +
	"把 Bot 拉进群后，在「群组管理」里启用（或在群内发送 /add）\n" +
	"在群组中 @成员 即可触发推送按钮\n" +
	"点击按钮选择通知级别即可推送\n" +
	"对方点「我已收到」确认；超时未确认会自动升级：普通 → 优先 → 紧急\n" +
	"不想继续升级时，发送人可点「停止升级」\n\n" +
	"【通知级别说明】\n" +
	"📢 普通 — 正常通知提醒\n" +
	"⚡ 优先 — 突破专注/勿扰模式\n" +
	"🚨 紧急 — 绕过静音，最大音量持续响铃\n\n" +
	"⚠️ 紧急通知会二次确认，请勿滥用！"

// 多处复用的导航按钮
var (
	backToMenu   = button("⬅️ 返回主菜单", "menu:back")
	addMember    = button("➕ 添加成员", "menu:add")
	cancelInput  = button("❌ 取消", "conv:cancel")
	backToGroups = button("⬅️ 返回群组列表", "menu:groups")
)

func mainMenuKeyboard() *models.InlineKeyboardMarkup {
	return keyboard(
		row(addMember, button("📋 成员列表", "menu:list")),
		row(button("👥 群组管理", "menu:groups")),
		row(button("🔔 测试推送", "menu:test"), button("ℹ️ 使用帮助", "menu:help")),
	)
}

// cmdStart 处理 /start — 仅管理员可使用，显示主菜单
func (a *App) cmdStart(ctx context.Context, m *models.Message) error {
	if !a.isAdmin(m.From.ID) {
		return a.reply(ctx, m, "⛔ 仅管理员可使用此 Bot", nil)
	}
	a.sessions.delete(sessionKey{m.Chat.ID, m.From.ID})
	return a.reply(ctx, m, mainMenuText, mainMenuKeyboard())
}
