package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config 运行配置，来自环境变量或 .env 文件
type Config struct {
	BotToken      string
	AdminIDs      []int64 // 管理员 Telegram User ID，保持配置顺序
	DBPath        string
	AllowedGroups map[int64]bool // 固定启用的群组白名单
	EscalateAfter time.Duration  // 推送未确认多久后自动升级，0 表示关闭
}

func loadConfig() (Config, error) {
	_ = godotenv.Load() // .env 可选；已存在的环境变量优先

	cfg := Config{
		BotToken:      strings.TrimSpace(os.Getenv("BOT_TOKEN")),
		DBPath:        os.Getenv("DB_PATH"),
		AllowedGroups: map[int64]bool{},
	}
	if cfg.BotToken == "" {
		return cfg, fmt.Errorf("BOT_TOKEN 未设置，请在 .env 文件中配置")
	}
	if cfg.DBPath == "" {
		cfg.DBPath = "barkbot.db"
	}

	var err error
	if cfg.AdminIDs, err = parseIDs("ADMIN_IDS"); err != nil {
		return cfg, err
	}
	groups, err := parseIDs("ALLOWED_GROUPS")
	if err != nil {
		return cfg, err
	}
	for _, id := range groups {
		cfg.AllowedGroups[id] = true
	}
	minutes := 3
	if raw := strings.TrimSpace(os.Getenv("ESCALATE_MINUTES")); raw != "" {
		if minutes, err = strconv.Atoi(raw); err != nil || minutes < 0 || minutes > 60 {
			return cfg, fmt.Errorf("ESCALATE_MINUTES 配置有误: %q，应为 0~60 的整数", raw)
		}
	}
	cfg.EscalateAfter = time.Duration(minutes) * time.Minute
	return cfg, nil
}

// parseIDs 解析逗号分隔的 ID 列表
func parseIDs(name string) ([]int64, error) {
	var ids []int64
	for _, part := range strings.Split(os.Getenv(name), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s 配置有误: %q 不是数字 ID", name, part)
		}
		ids = append(ids, id)
	}
	return ids, nil
}
