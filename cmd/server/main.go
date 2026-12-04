// main.go trae2api-web 入口：加载配置 → 构建 pool → 起 HTTP 服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"trae2api-web/internal/auth"
	"trae2api-web/internal/pool"
	"trae2api-web/internal/scheduler"
	"trae2api-web/internal/server"
	"trae2api-web/internal/upstream"
)

func main() {
	// run 内完成全部 defer（含 usage 落盘）；错误在此统一转成非零退出码。
	if err := run(); err != nil {
		log.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "config.json", "path to config json")
	flag.Parse()

	cfg, err := Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.validateCredentials(); err != nil {
		return err
	}
	sessionKey, err := server.LoadSessionKey(cfg.SessionKeyFile)
	if err != nil {
		return fmt.Errorf("load session key: %w", err)
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		return fmt.Errorf("load auths: %w", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)
	migrateDeviceIDs(auths)

	p := pool.New(cfg.StateFile)
	p.SyncToDir(auths) // 对齐：剔除 state.json 中已删除 auth 文件的幽灵账号

	up := upstream.New()
	up.HTTP.Timeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	// 流式客户端无总超时，仅用首字节兜底（时长由 SSE 流本身决定）。
	if tr, ok := up.StreamHTTP.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	}

	sch := scheduler.New(scheduler.Config{
		Pool:         p,
		Upstream:     up,
		CheckinHour:  cfg.Schedule.CheckinHour,
		RefreshHours: cfg.Schedule.RefreshHours,
		RefreshSkew:  24 * time.Hour,
	})

	// 启动补签：进程在今日签到点之后才起来（重启/宕机）时，Run 主循环会
	// 把下一次签到排到明天；此处立即补一次避免当天漏签。签到幂等
	// （已签到自动跳过 CheckinStatus），不会重复领取。
	if time.Now().Hour() >= cfg.Schedule.CheckinHour {
		sch.RunCheckinNow()
	}

	usage, err := server.OpenUsageStore(cfg.UsageFile)
	if err != nil {
		log.Printf("usage log disabled (%v) — fallback to memory only", err)
		usage = server.NewUsageStore()
	}
	defer func() {
		if err := usage.Close(); err != nil {
			log.Printf("close usage log: %v", err)
		}
	}()

	h := server.NewHandler(server.Config{
		Pool:          p,
		Upstream:      up,
		AdminPassword: cfg.AdminPassword,
		SessionKey:    sessionKey,
		SessionTTL:    cfg.SessionTTL,
		AuthDir:       cfg.AuthDir,
		PlanCooldown:  cfg.PlanCreditDur,
		SoftCooldown:  cfg.SoftRateDur,
		ErrThreshold:  cfg.Cooldown.ErrThresh,
		ErrCooldown:   cfg.ErrCooldownDur,
		DefaultModel:  cfg.DefaultModel,
		Usage:         usage,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sch.Run(ctx)
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	// 第二个 http.Server：监听 CallbackPort（默认 18080），只处理 /authorize 回调。
	// 复用同一 Handler（/authorize 已在主 mux 注册）。
	// cfg.CallbackPort == "0" 时不启动（纯手动粘贴模式）。
	var cbSrv *http.Server
	if cfg.CallbackPort != "" && cfg.CallbackPort != "0" {
		cbSrv = &http.Server{
			Addr:              "127.0.0.1:" + cfg.CallbackPort,
			Handler:           h,
			ReadHeaderTimeout: 30 * time.Second,
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ctx.Done()
			sc, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = cbSrv.Shutdown(sc)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("trae2api-web callback server on 127.0.0.1:%s (TRAE login /authorize)", cfg.CallbackPort)
			if err := cbSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				// 端口被占用（login.sh / 旧实例）不致命，降级为手动粘贴模式。
				log.Printf("callback server (:%s) failed: %v — web 登录降级为手动粘贴回调链接", cfg.CallbackPort, err)
			}
		}()
	}

	log.Printf("trae2api-web listening on %s (login=%v)", cfg.Listen, cfg.AdminPassword != "")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		// 返回错误而非 log.Fatalf：os.Exit 会跳过 defer，导致 usage 日志未落盘。
		// 失败路径同样要 drain：先取消 ctx，再等调度器与回调服务退出，最后才走 defer usage.Close()。
		stop()
		wg.Wait()
		return fmt.Errorf("http: %w", err)
	}
	// 等待主服务、回调服务与调度器全部退出后再返回，确保 defer usage.Close() 拿到全部记录。
	wg.Wait()
	log.Printf("bye")
	return nil
}

// migrateDeviceIDs 存量设备号迁移：hex32 是历史遗留错误形态，会被上游
// 签到接口拒为 9074（见 internal/auth/device.go 的实测记录）。启动时
// 一次性换成 16 位纯数字并原子落盘。判重维度是账号（实测换 id 后
// checked_in 状态保留），不会造成重复签到。
func migrateDeviceIDs(auths []*auth.Auth) {
	for _, a := range auths {
		newID, changed := auth.NormalizeDeviceID(a.DeviceID)
		if !changed {
			continue
		}
		log.Printf("migrate device id %s: hex32 → 16-digit (checkin 9074 fix)", a.UID)
		a.DeviceID = newID
		if err := a.SaveAtomic(); err != nil {
			// 换号失败不阻塞启动：签到仍会 9074，但对话通道不受影响。
			log.Printf("migrate device id %s save: %v", a.UID, err)
		}
	}
}
