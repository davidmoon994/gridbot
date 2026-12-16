// GridBot：移动网格自动交易机器人
//
// 架构参考 NOFX（https://github.com/NoFxAiOS/nofx）的"策略提议 + 代码层风控强制执行"
// 模式，但决策层不是大模型，而是经典的移动网格算法：
//   - 网格中心跟随 EMA 移动
//   - 网格间距按 ATR 动态调整
//   - 价格偏离网格过远时自动重新居中
//   - 所有下单都必须经过独立的风控引擎（杠杆、仓位、保证金、回撤、熔断）
//
// 交易所 API Key 不写在配置文件/代码里，而是通过 Web 控制台绑定/解绑，
// 保存在本地 SQLite 数据库中，重启后自动按上次绑定的交易所恢复连接。
// Web 控制台本身需要账号密码登录才能访问。
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gridbot/auth"
	"gridbot/bots"
	"gridbot/config"
	"gridbot/exchange/virtual"
	"gridbot/exfactory"
	"gridbot/server"
	"gridbot/store"
)

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()

	authMgr := auth.New(st)
	srv := server.New(authMgr)

	// 机器人：每个机器人属于一个已绑定的交易所账号（币安/OKX API），资金类型二选一：
	//   小金库 = 虚拟资金，用该账号所在交易所的真实行情、该账号的真实费率和交易规则，订单不会发到交易所；
	//   实盘   = 用该账号的 API 真实下单。
	// 账号凭证保存在数据库的 trading_accounts 表里，在控制台里绑定/解绑。
	botSvc := bots.New(bots.Deps{
		Store:     st,
		DataDir:   filepath.Dir(cfg.DBPath),
		RecordDir: cfg.MarketRecordDir,
		Logf:      log.Printf,
		Reader: func(exchangeType string) (virtual.MarketReader, error) {
			// 只读行情通道：不带 Key 的适配器，只会调用公开的行情/规则接口。
			return exfactory.PublicReader(exchangeType)
		},
		BuildAccount: exfactory.BuildAccount,
	})
	srv.AttachBots(botSvc.Handler())
	botSvc.RestoreEnabled()
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		<-ch
		log.Printf("收到退出信号，正在保存虚拟机器人状态…")
		botSvc.Shutdown()
		st.Close()
		os.Exit(0)
	}()
	if hasAccount, _ := authMgr.HasAccount(); !hasAccount {
		log.Printf("尚未创建管理账户，首次访问会自动跳转到初始化页面 /setup.html")
	}

	useTLS := cfg.TLSCertFile != "" && cfg.TLSKeyFile != ""
	warnIfExposedWithoutTLS(cfg.ListenAddr, useTLS)

	if useTLS {
		log.Printf("GridBot 启动，Web 控制台: %s", displayAddr("https", cfg.ListenAddr))
		if err := http.ListenAndServeTLS(cfg.ListenAddr, cfg.TLSCertFile, cfg.TLSKeyFile, srv.Handler()); err != nil {
			log.Fatalf("HTTPS 服务退出: %v", err)
		}
		return
	}

	log.Printf("GridBot 启动，Web 控制台: %s", displayAddr("http", cfg.ListenAddr))
	if err := http.ListenAndServe(cfg.ListenAddr, srv.Handler()); err != nil {
		log.Fatalf("HTTP 服务退出: %v", err)
	}
}

// displayAddr 把监听地址拼成一个可以直接在浏览器打开的URL。
// ListenAddr 可能是 ":3000"（仅端口）或 "127.0.0.1:3000"（含主机名）两种写法，
// 统一处理成正确的展示形式，避免出现 "127.0.0.1127.0.0.1:3000" 这种重复拼接。
func displayAddr(scheme, listenAddr string) string {
	if strings.HasPrefix(listenAddr, ":") {
		return scheme + "://127.0.0.1" + listenAddr
	}
	return scheme + "://" + listenAddr
}

// warnIfExposedWithoutTLS 在监听地址明显不是"仅本机可访问"、又没有配置 TLS 证书时，
// 打印一条醒目的警告。API Key、登录密码这些敏感信息在没有 TLS 的情况下会明文
// 走网络，只在 127.0.0.1/localhost（流量根本不出本机）时才是安全的。
func warnIfExposedWithoutTLS(listenAddr string, useTLS bool) {
	if useTLS {
		return
	}
	isLocalOnly := strings.HasPrefix(listenAddr, "127.0.0.1:") ||
		strings.HasPrefix(listenAddr, "localhost:") ||
		strings.HasPrefix(listenAddr, "[::1]:")
	if isLocalOnly {
		return
	}
	log.Printf("=====================================================================")
	log.Printf("⚠️  警告：监听地址 %s 不是仅本机可访问，但没有配置 TLS 证书。", listenAddr)
	log.Printf("⚠️  这意味着登录密码、交易所 API Key 等敏感信息会以明文形式在网络中传输，")
	log.Printf("⚠️  任何能监听到这段网络流量的人都可能截获它们。")
	log.Printf("⚠️  如果只在本机使用，请把 listen_addr 改回 \"127.0.0.1:端口\"；")
	log.Printf("⚠️  如果确实需要让局域网/公网访问，请在配置文件中设置 tls_cert_file/tls_key_file 启用 HTTPS。")
	log.Printf("=====================================================================")
}
