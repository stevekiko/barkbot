package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 通知级别
const (
	levelNormal   = 1 // 普通通知
	levelPriority = 2 // 优先通知 — 突破专注模式
	levelCritical = 3 // 紧急通知 — 绕过静音，最大音量，持续响铃
)

// barkPayloads 每个级别对应的 Bark API 参数
var barkPayloads = map[int]map[string]any{
	levelNormal: {
		"title": "消息提醒",
		"body":  "你有一条新消息待查看",
		"level": "active",
	},
	levelPriority: {
		"title": "重要提醒",
		"body":  "你有一条重要消息，请尽快查看",
		"level": "timeSensitive",
		"sound": "multiwayinvitation",
	},
	levelCritical: {
		"title":  "紧急通知",
		"body":   "有紧急事项需要你立即处理！",
		"level":  "critical",
		"volume": 10,      // 音量最大（0-10）
		"call":   "1",     // 持续响铃（类似来电）
		"sound":  "alarm", // 闹钟铃声
	},
}

// levelLabels 通知级别的中文标签（用于界面展示）
var levelLabels = map[int]string{
	levelNormal:   "📢 普通",
	levelPriority: "⚡ 优先",
	levelCritical: "🚨 紧急",
}

// 推送失败原因，文案直接展示给用户
var (
	errBarkKey      = errors.New("Bark Key 无效或已失效，请检查 Bark Key")
	errBarkNetwork  = errors.New("连接 Bark 服务器失败（已自动重试），请稍后再试")
	errBarkServer   = errors.New("Bark 服务器暂时异常（已自动重试），请稍后再试")
	errBarkRejected = errors.New("Bark 服务器拒绝了请求，请查看日志")
	errBarkUnknown  = errors.New("推送时发生未知错误，请查看日志")
)

// BarkClient Bark 推送客户端
type BarkClient struct {
	http        *http.Client
	retryDelays []time.Duration // 每次重试前的等待时间，长度即最多重试次数
}

func newBarkClient() *BarkClient {
	return &BarkClient{
		http:        &http.Client{Timeout: 5 * time.Second},
		retryDelays: []time.Duration{time.Second, 2 * time.Second},
	}
}

// Push 向成员的设备推送通知，网络故障或服务器异常时自动重试。
// 返回的错误可直接展示给用户。
func (c *BarkClient) Push(ctx context.Context, m Member, level int) error {
	payload, ok := barkPayloads[level]
	if !ok {
		payload = barkPayloads[levelNormal]
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("ERROR Bark 推送异常: %v", err)
		return errBarkUnknown
	}

	attempts := len(c.retryDelays) + 1
	for attempt := 1; ; attempt++ {
		reason, detail, retry := c.send(ctx, m, body)
		if reason == nil {
			return nil
		}
		// Bark Key 等同于密码，不写入日志
		log.Printf("WARN Bark 推送失败（第 %d/%d 次）: %s", attempt, attempts, strings.ReplaceAll(detail, m.BarkKey, "***"))
		if !retry || attempt == attempts {
			return reason
		}
		select {
		case <-ctx.Done():
			return reason
		case <-time.After(c.retryDelays[attempt-1]):
		}
	}
}

// send 发送一次请求，返回失败原因、日志详情、是否值得重试
func (c *BarkClient) send(ctx context.Context, m Member, body []byte) (reason error, detail string, retry bool) {
	endpoint := strings.TrimRight(m.BarkServer, "/") + "/" + m.BarkKey
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errBarkUnknown, withoutURL(err), false
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return errBarkNetwork, withoutURL(err), true
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK {
		return nil, "", false
	}
	if err != nil {
		return errBarkNetwork, withoutURL(err), true
	}

	detail = fmt.Sprintf("HTTP %d %s", resp.StatusCode, truncate(string(text), 200))
	reason, retry = classifyBarkFailure(resp.StatusCode, string(text))
	return reason, detail, retry
}

func classifyBarkFailure(status int, body string) (reason error, retry bool) {
	// Key 不存在，或设备已卸载 / 重装 Bark 导致令牌失效，重试没有意义
	flat := strings.ReplaceAll(strings.ToLower(body), " ", "")
	if strings.Contains(flat, "devicetoken") || strings.Contains(flat, "unregistered") {
		return errBarkKey, false
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return errBarkServer, true
	}
	return errBarkRejected, false
}

// withoutURL 去掉错误里的请求地址（地址中含 Bark Key）
func withoutURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// truncate 按字符截断
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
