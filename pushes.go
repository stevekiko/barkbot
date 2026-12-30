package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// 推送确认与自动升级
//
// 每次群内推送成功后登记一条记录，等待对方点「我已收到」。
// 超过设定时间未确认就升一级重新推送：普通 → 优先 → 紧急，确认或停止后不再升级。

const (
	escalationCheck  = 5 * time.Second  // 检查到期记录的间隔
	escalationGrace  = time.Minute      // 重启后至少等待这么久再升级，留出重新点确认的时间
	escalationExpiry = 30 * time.Minute // 超出正常升级用时这么久仍未完成的，不再继续（如推送持续失败、Bot 长时间离线）
	pushRetention    = 30 * 24 * time.Hour
)

var errMessageGone = errors.New("群内消息已不可用")

func (p Push) escalating() bool { return !p.NextAt.IsZero() }

// pushText 群内推送消息的内容，status 为最后一行的当前状态
func pushText(p Push, memberName, status string) string {
	text := fmt.Sprintf("✅ 通知已发送\n\n📨 %s → %s\n👤 发送人: %s\n🕐 %s",
		levelLabels[p.Level], memberName, p.SenderName, p.History)
	return text + "\n\n" + status
}

// waitingStatus 等待确认时的状态，会继续升级时附上规则说明
func (a *App) waitingStatus(p Push, memberName string) string {
	status := fmt.Sprintf("⏳ 等待 %s 确认", memberName)
	if p.escalating() {
		status += fmt.Sprintf("，%s 前未确认将自动升级为 %s\n\n"+
			"ℹ️ 升级说明\n"+
			"• 每 %d 分钟未确认自动升一级：普通 → 优先 → 紧急\n"+
			"• 升到紧急会绕过静音，以最大音量持续响铃\n"+
			"• %s 点「我已收到」后不再升级",
			p.NextAt.Format("15:04"), levelLabels[p.Level+1], int(a.cfg.EscalateAfter.Minutes()), memberName)
	}
	if p.Note != "" {
		status = p.Note + "\n" + status
	}
	return status
}

func pushKeyboard(p Push) *models.InlineKeyboardMarkup {
	id := strconv.FormatInt(p.ID, 10)
	buttons := row(button("✅ 我已收到", "ack:"+id))
	if p.escalating() {
		buttons = append(buttons, button("🔕 停止升级", "hold:"+id))
	}
	return keyboard(buttons)
}

// scheduleNext 设置下一次升级时间；已是最高级别或关闭了自动升级时清空
func (a *App) scheduleNext(p *Push) {
	p.NextAt = time.Time{}
	if a.cfg.EscalateAfter > 0 && p.Level < levelCritical {
		p.NextAt = a.now().Add(a.cfg.EscalateAfter)
	}
}

// trackPush 登记刚发出的推送，并把群内消息更新为等待确认
func (a *App) trackPush(ctx context.Context, q *models.CallbackQuery, m Member, level int, sender string) error {
	chatID, messageID := callbackMessage(q)
	p := Push{
		MemberID: m.ID, ChatID: chatID, MessageID: messageID, SenderID: q.From.ID, SenderName: sender,
		Level: level, History: a.now().Format("15:04"), CreatedAt: a.now(),
	}
	a.scheduleNext(&p)
	if !a.store.AddPush(&p) {
		// 推送已经发出，登记失败时只是不能确认和升级
		return a.edit(ctx, q, pushText(p, m.DisplayName, "⚠️ 登记失败，本次无法确认和自动升级"), nil)
	}
	err := a.editPush(ctx, p, m.DisplayName, a.waitingStatus(p, m.DisplayName), pushKeyboard(p))
	if err != nil && p.escalating() {
		// 按钮没能显示出来，对方无法确认，不能放任它自动升级
		p.NextAt = time.Time{}
		a.store.SavePush(p)
	}
	return err
}

func (a *App) editPush(ctx context.Context, p Push, memberName, status string, kb *models.InlineKeyboardMarkup) error {
	params := &bot.EditMessageTextParams{ChatID: p.ChatID, MessageID: p.MessageID, Text: pushText(p, memberName, status)}
	if kb != nil {
		params.ReplyMarkup = kb
	}
	_, err := a.tg.EditMessageText(ctx, params)
	return err
}

// onAckCallback 处理「我已收到」（ack:<id>）和「停止升级」（hold:<id>）
func (a *App) onAckCallback(ctx context.Context, q *models.CallbackQuery, action, arg string) error {
	id, _ := strconv.ParseInt(arg, 10, 64)
	p, ok := a.store.Push(id)
	chatID, _ := callbackMessage(q)
	if !ok || p.ChatID != chatID {
		return a.alert(ctx, q, "⚠️ 该通知记录已过期")
	}
	m, ok := a.store.MemberByID(p.MemberID)
	if !ok {
		return a.alert(ctx, q, "⚠️ 该成员已被移除")
	}
	if p.Acked {
		return a.answer(ctx, q)
	}

	isTarget := strings.EqualFold(q.From.Username, m.Username)
	now, status := a.now().Format("15:04"), ""
	var kb *models.InlineKeyboardMarkup
	switch action {
	case "ack":
		if !isTarget {
			return a.alert(ctx, q, fmt.Sprintf("只有 %s 本人可以确认", m.DisplayName))
		}
		p.Acked, p.NextAt = true, time.Time{}
		status = fmt.Sprintf("✅ %s 已确认收到 %s", m.DisplayName, now)
	case "hold":
		if !isTarget && q.From.ID != p.SenderID && !a.isAdmin(q.From.ID) {
			return a.alert(ctx, q, "只有发送人、被通知的人或管理员可以停止升级")
		}
		if !p.escalating() {
			return a.answer(ctx, q)
		}
		p.NextAt = time.Time{}
		p.Note = fmt.Sprintf("🔕 %s 已停止自动升级 %s", fullName(q.From), now)
		status, kb = a.waitingStatus(p, m.DisplayName), pushKeyboard(p)
	}

	// 先保存再更新界面：即使界面更新失败，也不会继续升级
	if !a.store.SavePush(p) {
		return a.alert(ctx, q, "⚠️ 保存失败，请重试")
	}
	answerErr := a.answer(ctx, q)
	return errors.Join(a.editPush(ctx, p, m.DisplayName, status, kb), answerErr)
}

// ──────────────── 自动升级 ────────────────

// escalationLoop 定时检查到期未确认的推送，直到 ctx 取消
func (a *App) escalationLoop(ctx context.Context) {
	a.store.PrunePushes(a.now().Add(-pushRetention))
	// 重启期间点的「我已收到」会丢失，延后到期时间，让对方有机会重新点
	a.store.PostponePushes(a.now().Add(escalationGrace))

	ticker := time.NewTicker(escalationCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.escalateDue()
		}
	}
}

// escalateDue 把到期的记录排进所在群的队列，与该群的按钮点击串行，避免刚确认又升级
func (a *App) escalateDue() {
	for _, p := range a.store.DuePushes(a.now()) {
		if _, queued := a.escalatingIDs.LoadOrStore(p.ID, true); queued {
			continue
		}
		a.queue.push(p.ChatID, func() {
			defer a.escalatingIDs.Delete(p.ID)
			defer func() {
				if r := recover(); r != nil {
					log.Printf("ERROR 自动升级异常: %v", r)
				}
			}()
			a.escalate(context.Background(), p.ID)
		})
	}
}

func (a *App) escalate(ctx context.Context, id int64) {
	// 排队期间可能已确认或停止，以数据库为准
	p, ok := a.store.Push(id)
	if !ok || !p.escalating() || p.NextAt.After(a.now()) {
		return
	}
	if err := a.escalateOnce(ctx, &p); err != nil {
		log.Printf("WARN 推送 %d 停止自动升级: %v", p.ID, err)
		p.NextAt = time.Time{}
		a.store.SavePush(p)
	}
}

// escalateOnce 升级一次，返回错误表示不应再继续升级
func (a *App) escalateOnce(ctx context.Context, p *Push) error {
	m, ok := a.store.MemberByID(p.MemberID)
	if !ok {
		return errors.New("成员已被移除")
	}
	stop := func(reason string) error {
		p.NextAt, p.Note = time.Time{}, "⚠️ 已停止自动升级: "+reason
		_ = a.editPush(ctx, *p, m.DisplayName, a.waitingStatus(*p, m.DisplayName), pushKeyboard(*p))
		return errors.New(reason)
	}
	if !a.groupEnabled(p.ChatID) {
		return stop("本群推送已停用")
	}
	if a.now().Sub(p.CreatedAt) > 2*a.cfg.EscalateAfter+escalationExpiry {
		return stop("已超过时限")
	}

	// 先更新消息再响铃：消息已被删除时对方无法确认，不应再打扰
	next := p.Level + 1
	err := a.editPush(ctx, *p, m.DisplayName, fmt.Sprintf("⬆️ 未确认，正在升级为 %s…", levelLabels[next]), pushKeyboard(*p))
	if notInGroup(err) && !strings.Contains(strings.ToLower(err.Error()), "not modified") {
		return fmt.Errorf("%w: %v", errMessageGone, err)
	}

	now := a.now().Format("15:04")
	if err := a.bark.Push(ctx, m, next); err != nil {
		if errors.Is(err, errBarkKey) {
			return stop(err.Error())
		}
		// 临时故障：保持当前级别，下个周期再试
		p.Note = fmt.Sprintf("⚠️ %s 升级推送失败: %v", now, err)
		a.scheduleNext(p)
	} else {
		a.store.LogPush(m.Username, next, p.SenderID)
		p.Level, p.Note = next, ""
		p.History += fmt.Sprintf("\n⬆️ %s 未确认，自动升级为 %s", now, levelLabels[next])
		a.scheduleNext(p)
	}
	if !a.store.SavePush(*p) {
		return errors.New("保存失败")
	}
	if err := a.editPush(ctx, *p, m.DisplayName, a.waitingStatus(*p, m.DisplayName), pushKeyboard(*p)); err != nil {
		log.Printf("WARN 更新推送消息失败: %v", err)
	}
	if p.Level == levelCritical {
		title, _ := a.store.GroupTitle(p.ChatID)
		a.notifyAdmins(ctx, m, fmt.Sprintf("%s (ID: %d)，未确认自动升级", p.SenderName, p.SenderID), title)
	}
	return nil
}
