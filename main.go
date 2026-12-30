// BarkBot — 在 Telegram 群组中 @成员，通过 Bark 向对方的 iOS 设备推送通知
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	_ "time/tzdata" // 内置时区数据，精简镜像里 TZ 也能生效
)

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("ERROR %v", err)
	}
	store, err := openStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("ERROR %v", err)
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, err := newApp(cfg, store, newBarkClient())
	if err != nil {
		log.Printf("ERROR 启动失败: %v", err)
		return
	}
	if err := app.run(ctx); err != nil {
		log.Printf("ERROR 启动失败: %v", err)
	}
}
