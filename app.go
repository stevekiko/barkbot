package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	pollTimeout  = 30 * time.Second // 长轮询等待时间
	drainTimeout = 8 * time.Second  // 退出时等待进行中操作的时间（小于 docker stop 的 10 秒）
)

// App 机器人主体：接收更新、路由到各功能，并统一处理错误
type App struct {
	cfg      Config
	store    *Store
	bark     *BarkClient
	tg       *bot.Bot
	username string // Bot 自己的用户名（小写）
	now      func() time.Time

	sessions sessions
	queue    chatQueue

	escalatingIDs sync.Map // 已排队等待升级的推送 ID，避免重复排队

	seenMu sync.Mutex
	seen   map[int64]string // 已登记过的群组 {chat_id: 群名}，避免每条群消息都写库
}

func newApp(cfg Config, store *Store, bark *BarkClient, opts ...bot.Option) (*App, error) {
	a := &App{cfg: cfg, store: store, bark: bark, now: time.Now, seen: map[int64]string{}}
	opts = append([]bot.Option{
		bot.WithSkipGetMe(), // 由 run 负责，网络异常时可重试
		bot.WithHTTPClient(pollTimeout, &http.Client{Timeout: pollTimeout + 5*time.Second}),
		// 显式订阅所需的更新类型：Telegram 会记住上一次的设置，
		// 不指定的话，若曾被改成只收消息，按钮回调会一直收不到
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query", "my_chat_member"}),
		bot.WithNotAsyncHandlers(), // 处理函数只负责排队，保证入队顺序
		bot.WithDefaultHandler(func(_ context.Context, _ *bot.Bot, u *models.Update) { a.enqueue(u) }),
		bot.WithErrorsHandler(func(err error) { log.Printf("WARN 接收更新异常: %v", err) }),
	}, opts...)

	tg, err := bot.New(cfg.BotToken, opts...)
	if err != nil {
		return nil, err
	}
	a.tg = tg
	return a, nil
}

// run 连接 Telegram 并持续处理更新，直到 ctx 取消
func (a *App) run(ctx context.Context) error {
	err := retryUntilOnline(ctx, func() error {
		me, err := a.tg.GetMe(ctx)
		if err != nil {
			return err
		}
		a.username = strings.ToLower(me.Username)
		// 启动时丢弃积压消息，避免重启后连环处理旧消息
		_, err = a.tg.DeleteWebhook(ctx, &bot.DeleteWebhookParams{DropPendingUpdates: true})
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	log.Printf("INFO BarkBot 已启动 (@%s)", a.username)
	go a.escalationLoop(ctx)
	a.tg.Start(ctx)

	log.Print("INFO 正在退出，等待进行中的操作完成")
	if !a.queue.wait(drainTimeout) {
		log.Print("WARN 仍有操作未完成，强制退出")
	}
	return nil
}

// retryUntilOnline 网络异常时持续重试；Token 无效等确定性错误直接返回
func retryUntilOnline(ctx context.Context, fn func() error) error {
	delay := time.Second
	for {
		err := fn()
		if err == nil || errors.Is(err, bot.ErrorUnauthorized) || errors.Is(err, bot.ErrorNotFound) {
			return err
		}
		log.Printf("WARN 连接 Telegram 失败，%v 后重试: %v", delay, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
}

// ──────────────── 路由 ────────────────

// enqueue 按会话排队：同一聊天内按顺序处理，不同聊天互不阻塞
func (a *App) enqueue(u *models.Update) {
	var chatID int64
	switch {
	case u.Message != nil:
		chatID = u.Message.Chat.ID
	case u.CallbackQuery != nil:
		chatID, _ = callbackMessage(u.CallbackQuery)
	case u.MyChatMember != nil:
		chatID = u.MyChatMember.Chat.ID
	default:
		return
	}
	// 不使用轮询的 ctx：收到退出信号后，已开始的推送仍应完成
	a.queue.push(chatID, func() { a.handle(context.Background(), u) })
}

func (a *App) handle(ctx context.Context, u *models.Update) {
	switch {
	case u.CallbackQuery != nil:
		a.guard(ctx, u, func() error { return a.onCallback(ctx, u.CallbackQuery) })
	case u.MyChatMember != nil:
		a.guard(ctx, u, func() error { a.trackMembership(u.MyChatMember); return nil })
	case u.Message != nil:
		a.guard(ctx, u, func() error { return a.onMessage(ctx, u.Message) })
		if u.Message.Text != "" && isGroup(u.Message.Chat) {
			a.guard(ctx, u, func() error { a.noteGroup(u.Message.Chat); return nil })
		}
	}
}

func (a *App) onMessage(ctx context.Context, m *models.Message) error {
	if m.MigrateToChatID != 0 {
		a.trackMigration(m)
		return nil
	}
	if m.Text == "" || m.From == nil {
		return nil
	}

	cmd, isCommand := parseCommand(m)
	if !isCommand {
		// 分步输入（添加 / 编辑成员）优先
		if s, ok := a.sessions.get(sessionKey{m.Chat.ID, m.From.ID}); ok {
			return a.onSessionInput(ctx, m, s)
		}
	} else if cmd.target == "" || cmd.target == a.username {
		switch cmd.name {
		case "start":
			return a.cmdStart(ctx, m)
		case "add":
			return a.cmdActivate(ctx, m)
		case "del":
			return a.cmdDeactivate(ctx, m)
		}
	}
	return a.onMention(ctx, m)
}

func (a *App) onCallback(ctx context.Context, q *models.CallbackQuery) error {
	action, arg, _ := strings.Cut(q.Data, ":")

	// 群组推送按钮：群内任何人可用
	switch action {
	case "push", "critical_yes", "critical_no":
		return a.onPushCallback(ctx, q, action, arg)
	case "ack", "hold":
		return a.onAckCallback(ctx, q, action, arg)
	}

	// 以下均为管理面板操作
	if !a.isAdmin(q.From.ID) {
		return a.answer(ctx, q)
	}
	key := callbackSessionKey(q)
	if action == "editfield" {
		return a.editSelectField(ctx, q, key, arg)
	}

	// 点击面板上的其他按钮即离开当前的分步输入，避免之后的文字被误当成输入
	a.sessions.delete(key)

	if action == "delyes" { // 该操作用弹窗应答，单独处理
		return a.deleteExecute(ctx, q, arg)
	}
	if err := a.answer(ctx, q); err != nil {
		return err
	}
	switch action {
	case "menu":
		switch arg {
		case "add":
			return a.addStart(ctx, q, key)
		case "list":
			return a.showMemberList(ctx, q)
		case "groups":
			return a.showGroupList(ctx, q)
		case "test":
			return a.testSelectMember(ctx, q)
		case "help":
			return a.edit(ctx, q, helpText, keyboard(row(backToMenu)))
		case "back":
			return a.edit(ctx, q, mainMenuText, mainMenuKeyboard())
		}
	case "conv": // conv:cancel
		return a.edit(ctx, q, mainMenuText, mainMenuKeyboard())
	case "edit":
		return a.editMenu(ctx, q, key, arg)
	case "del":
		return a.deleteConfirm(ctx, q, arg)
	case "test":
		return a.testSelectLevel(ctx, q, arg)
	case "testpush":
		return a.testExecute(ctx, q, arg)
	case "grp":
		return a.onGroupCallback(ctx, q, arg)
	}
	return nil
}

// ──────────────── 错误处理 ────────────────

// guard 执行处理函数，捕获错误和 panic，保证 Bot 不会崩溃
func (a *App) guard(ctx context.Context, u *models.Update, fn func() error) {
	var stack string
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err, stack = fmt.Errorf("panic: %v", r), string(debug.Stack())
			}
		}()
		return fn()
	}()
	if err == nil {
		return
	}
	if stack == "" && !needsReport(err) {
		log.Printf("WARN 请求 Telegram 失败: %v", err)
		return
	}
	log.Printf("ERROR 处理更新时发生异常: %v\n%s", err, stack)

	// 通知触发错误的用户（尽力而为）
	switch {
	case u.CallbackQuery != nil:
		_ = a.alert(ctx, u.CallbackQuery, "⚠️ 操作出错，请重试")
	case u.Message != nil:
		_ = a.reply(ctx, u.Message, "⚠️ 处理出错，请重试", nil)
	}

	// 向管理员发送错误报告
	text := "🐛 Bot 异常\n\n错误: " + html.EscapeString(truncate(err.Error(), 1000))
	if stack != "" {
		text += "\n\n<pre>" + html.EscapeString(truncate(stack, 1000)) + "</pre>"
	}
	for _, id := range a.cfg.AdminIDs {
		_, _ = a.tg.SendMessage(ctx, &bot.SendMessageParams{ChatID: id, Text: text, ParseMode: models.ParseModeHTML})
	}
}

// needsReport 网络异常和 Telegram 拒绝的请求（如内容未变化、按钮过期）只记日志，
// 被禁言、触发限流等需要人工处理的错误才上报
func needsReport(err error) bool {
	var limited *bot.TooManyRequestsError
	return errors.As(err, &limited) ||
		errors.Is(err, bot.ErrorForbidden) ||
		errors.Is(err, bot.ErrorUnauthorized)
}

// ──────────────── Telegram 辅助 ────────────────

func (a *App) isAdmin(userID int64) bool { return slices.Contains(a.cfg.AdminIDs, userID) }

func isGroup(c models.Chat) bool {
	return c.Type == models.ChatTypeGroup || c.Type == models.ChatTypeSupergroup
}

// groupEnabled 群组是否启用推送：.env 白名单固定启用，其余需先激活
func (a *App) groupEnabled(chatID int64) bool {
	return a.cfg.AllowedGroups[chatID] || a.store.IsGroupActivated(chatID)
}

func fullName(u models.User) string {
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

func groupTitle(c models.Chat) string {
	if c.Title == "" {
		return unknownGroup
	}
	return c.Title
}

// callbackMessage 按钮所在的消息（消息太旧时 Telegram 只给出 ID）
func callbackMessage(q *models.CallbackQuery) (chatID int64, messageID int) {
	switch {
	case q.Message.Message != nil:
		return q.Message.Message.Chat.ID, q.Message.Message.ID
	case q.Message.InaccessibleMessage != nil:
		return q.Message.InaccessibleMessage.Chat.ID, q.Message.InaccessibleMessage.MessageID
	}
	return q.From.ID, 0
}

func (a *App) answer(ctx context.Context, q *models.CallbackQuery) error {
	_, err := a.tg.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: q.ID})
	return err
}

// alert 以弹窗形式应答按钮点击
func (a *App) alert(ctx context.Context, q *models.CallbackQuery, text string) error {
	_, err := a.tg.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: q.ID, Text: text, ShowAlert: true})
	return err
}

func (a *App) edit(ctx context.Context, q *models.CallbackQuery, text string, kb *models.InlineKeyboardMarkup) error {
	return a.editMode(ctx, q, text, kb, "")
}

func (a *App) editMode(ctx context.Context, q *models.CallbackQuery, text string, kb *models.InlineKeyboardMarkup, mode models.ParseMode) error {
	chatID, messageID := callbackMessage(q)
	p := &bot.EditMessageTextParams{ChatID: chatID, MessageID: messageID, Text: text, ParseMode: mode}
	if kb != nil { // 避免把 nil 指针装进接口
		p.ReplyMarkup = kb
	}
	_, err := a.tg.EditMessageText(ctx, p)
	return err
}

func (a *App) reply(ctx context.Context, m *models.Message, text string, kb *models.InlineKeyboardMarkup) error {
	return a.replyMode(ctx, m, text, kb, "")
}

// replyMode 回复消息：群组中引用原消息，话题群中回到原话题
func (a *App) replyMode(ctx context.Context, m *models.Message, text string, kb *models.InlineKeyboardMarkup, mode models.ParseMode) error {
	p := &bot.SendMessageParams{ChatID: m.Chat.ID, Text: text, ParseMode: mode}
	if m.Chat.Type != models.ChatTypePrivate {
		p.ReplyParameters = &models.ReplyParameters{MessageID: m.ID}
	}
	if m.IsTopicMessage {
		p.MessageThreadID = m.MessageThreadID
	}
	if kb != nil {
		p.ReplyMarkup = kb
	}
	_, err := a.tg.SendMessage(ctx, p)
	return err
}

func button(text, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: text, CallbackData: data}
}

func row(buttons ...models.InlineKeyboardButton) []models.InlineKeyboardButton { return buttons }

func keyboard(rows ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// entityText 取出实体对应的文字。Telegram 的偏移按 UTF-16 计算，不能直接按字符截取
func entityText(units []uint16, e models.MessageEntity) string {
	if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > len(units) {
		return ""
	}
	return string(utf16.Decode(units[e.Offset : e.Offset+e.Length]))
}

type command struct{ name, target string }

// parseCommand 解析开头的命令，如 /add 或 /add@bot
func parseCommand(m *models.Message) (command, bool) {
	if len(m.Entities) == 0 || m.Entities[0].Type != models.MessageEntityTypeBotCommand || m.Entities[0].Offset != 0 {
		return command{}, false
	}
	text := entityText(utf16.Encode([]rune(m.Text)), m.Entities[0])
	name, target, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(text), "/"), "@")
	return command{name, target}, true
}

// ──────────────── 分步输入会话 ────────────────

type step int

const (
	stepAddUsername step = iota
	stepAddDisplayName
	stepAddBarkKey
	stepEditValue
)

// session 一次未完成的添加 / 编辑操作
type session struct {
	step        step
	username    string // 添加：新成员用户名；编辑：正在编辑的成员
	displayName string
	field       string // 编辑：选中的字段
}

type sessionKey struct{ chatID, userID int64 }

func callbackSessionKey(q *models.CallbackQuery) sessionKey {
	chatID, _ := callbackMessage(q)
	return sessionKey{chatID, q.From.ID}
}

type sessions struct {
	mu sync.Mutex
	m  map[sessionKey]session
}

func (s *sessions) get(k sessionKey) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[k]
	return v, ok
}

func (s *sessions) set(k sessionKey, v session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[sessionKey]session{}
	}
	s.m[k] = v
}

func (s *sessions) delete(k sessionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, k)
}

// ──────────────── 按聊天排队 ────────────────

// chatQueue 同一聊天的任务串行执行，不同聊天并行
type chatQueue struct {
	mu      sync.Mutex
	pending map[int64][]func() // 键存在表示该聊天正有协程在处理
	wg      sync.WaitGroup
}

func (c *chatQueue) push(chatID int64, task func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = map[int64][]func(){}
	}
	c.wg.Add(1)
	tasks, running := c.pending[chatID]
	if running {
		c.pending[chatID] = append(tasks, task)
		return
	}
	c.pending[chatID] = nil
	go c.drain(chatID, task)
}

func (c *chatQueue) drain(chatID int64, task func()) {
	for {
		task()
		c.wg.Done()

		c.mu.Lock()
		tasks := c.pending[chatID]
		if len(tasks) == 0 {
			delete(c.pending, chatID)
			c.mu.Unlock()
			return
		}
		task, c.pending[chatID] = tasks[0], tasks[1:]
		c.mu.Unlock()
	}
}

// wait 等待所有任务完成，超时返回 false
func (c *chatQueue) wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { c.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
