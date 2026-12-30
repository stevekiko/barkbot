package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	adminID   = int64(1)
	userID    = int64(2)
	privateID = int64(1)
	groupID   = int64(-100)
)

// fakeTelegram 记录 Bot 发出的请求
type fakeTelegram struct {
	mu    sync.Mutex
	calls []string          // "方法 文本"
	fail  map[string]string // 方法 -> 要返回的错误响应
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	_ = r.ParseMultipartForm(1 << 20)
	f.mu.Lock()
	f.calls = append(f.calls, strings.TrimSpace(method+" "+r.FormValue("text")))
	failure := f.fail[method]
	f.mu.Unlock()
	switch {
	case failure != "":
		fmt.Fprint(w, failure)
	case method == "sendMessage" || method == "editMessageText":
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":5,"date":1,"chat":{"id":1,"type":"private"}}}`)
	default:
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	}
}

// take 取出并清空已记录的请求
func (f *fakeTelegram) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func newTestApp(t *testing.T) (*App, *fakeTelegram) {
	t.Helper()
	tg := &fakeTelegram{fail: map[string]string{}}
	srv := httptest.NewServer(tg)
	t.Cleanup(srv.Close)
	store, err := openStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	client := newBarkClient()
	client.retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	app, err := newApp(Config{BotToken: "1:x", AdminIDs: []int64{adminID}, AllowedGroups: map[int64]bool{}}, store, client, bot.WithServerURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	app.username = "testbot"
	return app, tg
}

// registerMember 添加一个推送到指定假 Bark 服务器的成员
func registerMember(t *testing.T, a *App, username, barkServer string) {
	t.Helper()
	if !a.store.AddMember(username, "N", "SECRETKEY") {
		t.Fatal("添加成员失败")
	}
	if _, err := a.store.db.Exec(`UPDATE members SET bark_server = ? WHERE telegram_username = ?`, barkServer, username); err != nil {
		t.Fatal(err)
	}
}

func textUpdate(chatID, from int64, text string) *models.Update {
	m := &models.Message{ID: 9, From: &models.User{ID: from, FirstName: "U"}, Text: text, Entities: mentionEntities(text)}
	m.Chat = models.Chat{ID: chatID, Type: models.ChatTypePrivate}
	if chatID < 0 {
		m.Chat.Type, m.Chat.Title = models.ChatTypeSupergroup, "群"
	}
	return &models.Update{Message: m}
}

func mentionEntities(text string) (entities []models.MessageEntity) {
	units := utf16.Encode([]rune(text))
	for i := 0; i < len(units); i++ {
		kind := models.MessageEntityType("")
		if units[i] == '@' {
			kind = models.MessageEntityTypeMention
		} else if units[i] == '/' && i == 0 {
			kind = models.MessageEntityTypeBotCommand
		}
		if kind == "" {
			continue
		}
		end := i + 1
		for end < len(units) && units[end] != ' ' {
			end++
		}
		entities = append(entities, models.MessageEntity{Type: kind, Offset: i, Length: end - i})
		i = end
	}
	return entities
}

func clickUpdate(chatID, from int64, data string) *models.Update {
	q := &models.CallbackQuery{ID: "q", From: models.User{ID: from, FirstName: "U"}, Data: data}
	q.Message.Message = &models.Message{ID: 7, Chat: models.Chat{ID: chatID, Title: "群"}}
	return &models.Update{CallbackQuery: q}
}

func hasCall(calls []string, want string) bool {
	for _, c := range calls {
		if strings.Contains(c, want) {
			return true
		}
	}
	return false
}

func TestAddAndEditMember(t *testing.T) {
	a, tg := newTestApp(t)
	ctx := context.Background()
	send := func(text string) []string {
		a.handle(ctx, textUpdate(privateID, adminID, text))
		return tg.take()
	}
	click := func(data string) []string {
		a.handle(ctx, clickUpdate(privateID, adminID, data))
		return tg.take()
	}

	click("menu:add")
	send("@Alice")
	send("爱丽丝")
	if calls := send("KEY"); !hasCall(calls, "成员添加成功") {
		t.Fatalf("添加失败: %v", calls)
	}
	a.store.AddMember("other", "O", "K")

	click("edit:alice")
	click("editfield:telegram_username")
	for input, want := range map[string]string{"a:b": "格式不正确", "@ALICE": "与当前相同", "Other": "已被其他成员使用"} {
		if calls := send(input); !hasCall(calls, want) {
			t.Errorf("输入 %q 应提示 %q，实际 %v", input, want, calls)
		}
	}
	if calls := send("@New_Name"); !hasCall(calls, "@alice → @new_name") {
		t.Fatalf("改名失败: %v", calls)
	}
	if m, ok := a.store.Member("NEW_NAME"); !ok || m.DisplayName != "爱丽丝" || m.BarkKey != "KEY" {
		t.Fatalf("改名后资料不完整: %+v %v", m, ok)
	}

	// 离开流程后，之后的文字不应再被当成输入
	click("edit:new_name")
	click("editfield:display_name")
	click("menu:back")
	if calls := send("误输入"); len(calls) != 0 {
		t.Errorf("离开流程后仍有响应: %v", calls)
	}
	if calls := click("editfield:display_name"); !hasCall(calls, "操作已过期") {
		t.Errorf("过期按钮应给出提示: %v", calls)
	}
}

func TestNonAdminCannotUsePanel(t *testing.T) {
	a, tg := newTestApp(t)
	a.store.AddMember("alice", "A", "K")
	for _, data := range []string{"menu:add", "delyes:alice", "edit:alice", "testpush:alice:1", "grp:leaveyes:-100"} {
		a.handle(context.Background(), clickUpdate(privateID, userID, data))
		if calls := tg.take(); len(calls) != 1 || calls[0] != "answerCallbackQuery" {
			t.Errorf("%s: 非管理员不应触发操作: %v", data, calls)
		}
	}
	if _, ok := a.store.Member("alice"); !ok {
		t.Error("非管理员删除了成员")
	}
}

func TestMention(t *testing.T) {
	a, tg := newTestApp(t)
	ctx := context.Background()
	a.store.AddMember("alice", "A", "K")

	a.handle(ctx, textUpdate(groupID, userID, "@alice"))
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("未激活的群不应响应: %v", calls)
	}
	a.store.ActivateGroup(groupID, "群")
	for text, want := range map[string]int{"hi @Alice": 1, "🔥🔥 @alice": 1, "@alice @ALICE": 1, "@nobody": 0, "alice": 0} {
		a.handle(ctx, textUpdate(groupID, userID, text))
		if calls := tg.take(); len(calls) != want {
			t.Errorf("%q 应弹出 %d 条，实际 %v", text, want, calls)
		}
	}

	// 图片说明文字里的 @ 不触发
	u := textUpdate(groupID, userID, "@alice")
	u.Message.Caption, u.Message.CaptionEntities = u.Message.Text, u.Message.Entities
	u.Message.Text, u.Message.Entities = "", nil
	a.handle(ctx, u)
	if calls := tg.take(); len(calls) != 0 {
		t.Errorf("说明文字不应触发: %v", calls)
	}
}

func TestPush(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int
		body     string
		want     error
		requests int32
	}{
		{"成功", []int{200}, "", nil, 1},
		{"重试后成功", []int{502, 200}, "", nil, 2},
		{"服务器异常", []int{503}, "", errBarkServer, 3},
		{"Key 不存在", []int{400}, "failed to get device token", errBarkKey, 1},
		{"设备令牌失效", []int{500}, "push failed: BadDeviceToken", errBarkKey, 1},
		{"请求被拒绝", []int{404}, "", errBarkRejected, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(n.Add(1)) - 1
				w.WriteHeader(tc.statuses[min(i, len(tc.statuses)-1)])
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := &BarkClient{http: srv.Client(), retryDelays: []time.Duration{time.Millisecond, time.Millisecond}}
			if err := c.Push(context.Background(), Member{BarkKey: "K", BarkServer: srv.URL}, levelNormal); err != tc.want {
				t.Errorf("得到 %v，期望 %v", err, tc.want)
			}
			if n.Load() != tc.requests {
				t.Errorf("请求了 %d 次，期望 %d", n.Load(), tc.requests)
			}
		})
	}

	t.Run("网络故障", func(t *testing.T) {
		srv := httptest.NewServer(nil)
		srv.Close()
		c := &BarkClient{http: http.DefaultClient, retryDelays: []time.Duration{time.Millisecond}}
		if err := c.Push(context.Background(), Member{BarkKey: "K", BarkServer: srv.URL}, levelNormal); err != errBarkNetwork {
			t.Errorf("得到 %v", err)
		}
	})
}

func TestCriticalPush(t *testing.T) {
	a, tg := newTestApp(t)
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}))
	defer srv.Close()
	registerMember(t, a, "alice", srv.URL)
	ctx := context.Background()

	for hour, quiet := range map[int]bool{7: true, 8: false, 21: false, 22: true} {
		a.now = func() time.Time { return time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC) }
		a.handle(ctx, clickUpdate(groupID, userID, "push:alice:3"))
		if calls := tg.take(); !hasCall(calls, "紧急通知确认") || hasCall(calls, "休息时间") != quiet {
			t.Errorf("%d 点的确认文案不对: %v", hour, calls)
		}
	}
	if payload != nil {
		t.Fatal("确认前不应推送")
	}
	a.handle(ctx, clickUpdate(groupID, userID, "critical_yes:alice"))
	if calls := tg.take(); payload["level"] != "critical" || !hasCall(calls, "通知已发送") || !hasCall(calls, "紧急推送记录") {
		t.Errorf("紧急推送不完整: %v %v", payload, calls)
	}
}

func TestErrorReporting(t *testing.T) {
	a, tg := newTestApp(t)
	u := textUpdate(groupID, userID, "x")
	a.guard(context.Background(), u, func() error { panic("boom") })
	if calls := tg.take(); !hasCall(calls, "处理出错") || !hasCall(calls, "panic: boom") {
		t.Errorf("panic 应提示用户并上报管理员: %v", calls)
	}

	// 按钮过期、内容未变化等只记日志
	tg.fail["answerCallbackQuery"] = `{"ok":false,"error_code":400,"description":"query is too old"}`
	a.handle(context.Background(), clickUpdate(groupID, userID, "push:alice:1"))
	if calls := tg.take(); len(calls) != 1 {
		t.Errorf("过期按钮不应继续处理或上报: %v", calls)
	}
}

func TestGroupMigration(t *testing.T) {
	a, _ := newTestApp(t)
	a.store.UpsertKnownGroup(groupID, "群")
	a.store.ActivateGroup(groupID, "群")
	u := textUpdate(groupID, userID, "")
	u.Message.MigrateToChatID = -1001
	a.handle(context.Background(), u)
	if g := a.store.Groups(); len(g) != 1 || g[0] != (Group{-1001, "群", true}) {
		t.Errorf("迁移结果不对: %+v", g)
	}
}

// 同一聊天按顺序执行，不同聊天互不阻塞
func TestChatQueue(t *testing.T) {
	var q chatQueue
	release := make(chan struct{})
	var got []int
	q.push(1, func() { <-release })
	for i := range 50 {
		q.push(1, func() { got = append(got, i) })
	}
	other := make(chan struct{})
	q.push(2, func() { close(other) })
	select {
	case <-other:
	case <-time.After(2 * time.Second):
		t.Fatal("其他聊天被阻塞")
	}
	if q.wait(10 * time.Millisecond) {
		t.Fatal("仍有任务时 wait 应超时")
	}
	close(release)
	if !q.wait(2 * time.Second) {
		t.Fatal("任务未完成")
	}
	for i, v := range got {
		if i != v {
			t.Fatalf("顺序错误: %v", got)
		}
	}
	if len(got) != 50 {
		t.Fatalf("只执行了 %d 个", len(got))
	}
}
