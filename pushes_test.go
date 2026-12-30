package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

// escalationTest 一条已发出的普通推送，时间和 Bark 服务器均可控
type escalationTest struct {
	*App
	t      *testing.T
	tg     *fakeTelegram
	mu     sync.Mutex
	levels []string // Bark 收到的级别
	status int      // Bark 返回的状态码
	body   string
	clock  time.Time
}

func newEscalationTest(t *testing.T) *escalationTest {
	e := &escalationTest{t: t, status: 200, clock: time.Date(2026, 1, 1, 14, 0, 0, 0, time.Local)}
	e.App, e.tg = newTestApp(t)
	e.cfg.EscalateAfter = 3 * time.Minute
	e.now = func() time.Time { return e.clock }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.levels = append(e.levels, p["level"].(string))
		w.WriteHeader(e.status)
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(srv.Close)
	registerMember(t, e.App, "alice", srv.URL)
	e.store.ActivateGroup(groupID, "群")
	e.click(userID, "sender", "push:alice:1")
	return e
}

func (e *escalationTest) click(from int64, username, data string) []string {
	u := clickUpdate(groupID, from, data)
	u.CallbackQuery.From.Username = username
	e.handle(context.Background(), u)
	return e.tg.take()
}

// advance 时间前进并执行到期的升级
func (e *escalationTest) advance(d time.Duration) []string {
	e.clock = e.clock.Add(d)
	e.escalateDue()
	if !e.queue.wait(5 * time.Second) {
		e.t.Fatal("升级未完成")
	}
	return e.tg.take()
}

func (e *escalationTest) expectLevels(want ...string) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Equal(e.levels, want) {
		e.t.Errorf("Bark 收到 %v，期望 %v", e.levels, want)
	}
}

func TestEscalateToCriticalThenAck(t *testing.T) {
	e := newEscalationTest(t)
	e.advance(2 * time.Minute)
	e.expectLevels("active")
	p, _ := e.store.Push(1)
	if text := e.waitingStatus(p, "N"); !strings.Contains(text, "每 3 分钟未确认自动升一级") {
		t.Errorf("缺少升级说明: %s", text)
	}
	if calls := e.advance(time.Minute); !hasCall(calls, "14:03 未确认，自动升级为 ⚡ 优先") || !hasCall(calls, "14:06 前未确认将自动升级为 🚨 紧急") {
		t.Errorf("升级后的消息不对: %v", calls)
	}
	if calls := e.advance(3 * time.Minute); !hasCall(calls, "紧急推送记录") {
		t.Errorf("升到紧急时应通知管理员: %v", calls)
	}
	e.advance(time.Hour)
	e.expectLevels("active", "timeSensitive", "critical")
	if calls := e.click(5, "Alice", "ack:1"); !hasCall(calls, "✅ N 已确认收到 15:06") {
		t.Errorf("最高级别时仍应能确认: %v", calls)
	}
}

func TestAckStopsEscalation(t *testing.T) {
	e := newEscalationTest(t)
	if calls := e.click(userID, "sender", "ack:1"); len(calls) != 1 || !hasCall(calls, "只有 N 本人可以确认") {
		t.Errorf("他人不应能确认: %v", calls)
	}
	// 改了用户名后，新用户名仍能确认
	e.store.UpdateMember("alice", fieldUsername, "alice_new")
	if calls := e.click(5, "Alice_New", "ack:1"); !hasCall(calls, "已确认收到") {
		t.Errorf("本人应能确认: %v", calls)
	}
	e.advance(10 * time.Minute)
	e.expectLevels("active")
}

func TestHoldStopsEscalation(t *testing.T) {
	for name, tc := range map[string]struct {
		id       int64
		username string
		allowed  bool
	}{"发送人": {userID, "sender", true}, "管理员": {adminID, "boss", true}, "本人": {5, "alice", true}, "其他人": {6, "", false}} {
		t.Run(name, func(t *testing.T) {
			e := newEscalationTest(t)
			if calls := e.click(tc.id, tc.username, "hold:1"); hasCall(calls, "已停止自动升级") != tc.allowed {
				t.Errorf("停止升级的权限不对: %v", calls)
			}
			e.advance(3 * time.Minute)
			if tc.allowed {
				e.expectLevels("active")
				if calls := e.click(5, "alice", "ack:1"); !hasCall(calls, "已确认收到") {
					t.Errorf("停止升级后仍应能确认: %v", calls)
				}
			} else {
				e.expectLevels("active", "timeSensitive")
			}
		})
	}
}

func TestDoubleClickPushesOnce(t *testing.T) {
	e := newEscalationTest(t)
	e.click(userID, "sender", "push:alice:1")
	e.expectLevels("active")
}

// 对方已无法确认，或不该再打扰时，不能继续响铃
func TestEscalationAborts(t *testing.T) {
	cases := map[string]func(e *escalationTest){
		"消息被删除": func(e *escalationTest) {
			e.tg.fail["editMessageText"] = `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`
		},
		"群组已停用":   func(e *escalationTest) { e.store.DeactivateGroup(groupID) },
		"成员已移除":   func(e *escalationTest) { e.store.RemoveMember("alice") },
		"长时间离线":   func(e *escalationTest) { e.clock = e.clock.Add(2 * time.Hour) },
		"关闭了自动升级": nil,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEscalationTest(t)
			if setup == nil {
				e.cfg.EscalateAfter = 0
				e.store.db.Exec(`DELETE FROM pushes`)
				e.levels = nil
				if calls := e.click(userID, "sender", "push:alice:1"); !hasCall(calls, "等待 N 确认") || hasCall(calls, "升级") {
					t.Errorf("关闭后不应提示升级: %v", calls)
				}
			} else {
				setup(e)
			}
			e.advance(3 * time.Minute)
			delete(e.tg.fail, "editMessageText")
			e.advance(3 * time.Minute)
			e.expectLevels("active")
		})
	}
}

func TestEscalationPushFailure(t *testing.T) {
	t.Run("临时故障下次再试", func(t *testing.T) {
		e := newEscalationTest(t)
		e.status = 503
		if calls := e.advance(3 * time.Minute); !hasCall(calls, "升级推送失败") {
			t.Errorf("应显示失败原因: %v", calls)
		}
		e.status, e.levels = 200, nil
		e.advance(3 * time.Minute)
		e.expectLevels("timeSensitive")
	})
	t.Run("Key 失效则停止", func(t *testing.T) {
		e := newEscalationTest(t)
		e.status, e.body = 400, "failed to get device token"
		if calls := e.advance(3 * time.Minute); !hasCall(calls, "已停止自动升级") {
			t.Errorf("应提示已停止: %v", calls)
		}
		e.advance(3 * time.Minute)
		e.expectLevels("active", "timeSensitive")
	})
}

// 按钮没能显示时，对方无法确认，不应自动升级
func TestNoEscalationWithoutButtons(t *testing.T) {
	e := newEscalationTest(t)
	e.store.db.Exec(`DELETE FROM pushes`)
	e.levels = nil
	e.tg.fail["editMessageText"] = `{"ok":false,"error_code":500,"description":"Internal"}`
	e.click(userID, "sender", "push:alice:1")
	delete(e.tg.fail, "editMessageText")
	e.advance(3 * time.Minute)
	e.expectLevels("active")
}

func TestRestartKeepsPendingPush(t *testing.T) {
	e := newEscalationTest(t)
	e.clock = e.clock.Add(5 * time.Minute) // Bot 停机期间已到期
	e.store.PostponePushes(e.clock.Add(escalationGrace))
	e.advance(0)
	e.expectLevels("active")
	e.advance(escalationGrace)
	e.expectLevels("active", "timeSensitive")
}

// 已到期、正在排队时对方确认了，不应再升级
func TestAckWhileEscalationQueued(t *testing.T) {
	e := newEscalationTest(t)
	release := make(chan struct{})
	e.queue.push(groupID, func() { <-release })
	u := clickUpdate(groupID, 5, "ack:1")
	u.CallbackQuery.From = models.User{ID: 5, Username: "alice"}
	e.enqueue(u)
	e.clock = e.clock.Add(3 * time.Minute)
	e.escalateDue()
	e.escalateDue()
	close(release)
	e.queue.wait(5 * time.Second)
	e.expectLevels("active")
}
