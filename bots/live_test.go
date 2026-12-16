package bots

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"gridbot/exchange"
	"gridbot/exchange/virtual"
	"gridbot/store"
	"gridbot/strategy/rotating"
)

// fakeReal 用虚拟交易所充当“真实账号”：它实现 exchange.Exchange，
// 再补上真实适配器才有的持仓模式检查和费率读取。行情通过 Hub 推给它。
type fakeReal struct {
	*virtual.Virtual
	hedge       bool
	balErr      error // 非 nil 时 GetBalances 报错（模拟 API Key 无效 / 没权限）
	panicTicker bool  // true 时 GetTicker 会 panic（模拟策略/适配器里的 bug）
}

func (f *fakeReal) IsHedgeMode(ctx context.Context) (bool, error) { return f.hedge, nil }
func (f *fakeReal) GetAccountRules(ctx context.Context, symbol string) (*exchange.AccountRules, error) {
	return &exchange.AccountRules{MakerFee: 0.0002, TakerFee: 0.0005, MaintMarginRate: 0.005, MaxLeverage: 50}, nil
}
func (f *fakeReal) GetBalances(ctx context.Context) ([]exchange.Balance, error) {
	if f.balErr != nil {
		return nil, f.balErr
	}
	return f.Virtual.GetBalances(ctx)
}
func (f *fakeReal) GetTicker(ctx context.Context, symbol string) (*exchange.Ticker, error) {
	if f.panicTicker {
		panic("模拟的适配器 bug")
	}
	return f.Virtual.GetTicker(ctx, symbol)
}

// addAccount 在测试环境里“绑定”一个真实账号：写入 trading_accounts，并登记它的替身交易所。
func (r *rig) addAccount(id, name string, balance float64, hedge bool) *fakeReal {
	return r.addAccountOn(id, name, "binance_futures", balance, hedge)
}

func (r *rig) addAccountOn(id, name, exchangeType string, balance float64, hedge bool) *fakeReal {
	r.t.Helper()
	v := virtual.New(virtual.Config{Name: "fake-" + id, QuoteAsset: "USDC", Principal: balance, Leverage: 10,
		OrderLatency: time.Millisecond, CancelLatency: time.Millisecond}, stubReader{}, virtual.Hooks{})
	r.svc.Hub().Subscribe("ETHUSDC", v.Handle)
	f := &fakeReal{Virtual: v, hedge: hedge}
	if r.fakes == nil {
		r.fakes = map[string]*fakeReal{}
	}
	key := "KEY-" + id + "-0000"
	r.fakes[key] = f
	if err := r.st.SaveAccount(store.TradingAccount{ID: id, Name: name, ExchangeType: exchangeType, APIKey: key, APISecret: "secret-" + id, HedgeMode: true, CreatedAt: r.clock}); err != nil {
		r.t.Fatal(err)
	}
	return f
}

// liveSpec 是实盘（真实资金）机器人的规格；vaultSpec 是挂在某个账号下的小金库（虚拟资金）机器人。
func liveSpec(name, accountID string) Spec {
	s := rotatingSpec(name)
	s.AccountID, s.RunMode, s.ConfirmedLive = accountID, RunLive, true
	return s
}

func vaultSpec(name, accountID string) Spec {
	s := rotatingSpec(name)
	s.AccountID, s.RunMode = accountID, RunVault
	return s
}

func openByPrefix(f *fakeReal, prefix string) (entries, tps int) {
	oo, _ := f.GetOpenOrders(context.Background(), "ETHUSDC")
	for _, o := range oo {
		if !strings.HasPrefix(o.ClientOrderID, prefix) {
			continue
		}
		if o.ClientOrderID[len(prefix)] == 'E' {
			entries++
		} else {
			tps++
		}
	}
	return
}

// ---------- 规格与参数冻结 ----------

func TestRunModeSpecValidation(t *testing.T) {
	s := rotatingSpec("a")
	got, err := s.Normalize()
	if err != nil || got.IsReal() || got.RunMode != RunVault {
		t.Fatalf("没填资金类型应是小金库: mode=%q err=%v", got.RunMode, err)
	}
	// 小金库挂在账号下：不下真实订单，不需要确认
	s.AccountID = "acc-1"
	if got, err = s.Normalize(); err != nil || got.IsReal() {
		t.Fatalf("账号下的小金库机器人应合法且不是实盘: %v", err)
	}
	// 实盘：必须选账号、必须确认
	s.RunMode = RunLive
	if _, err = s.Normalize(); err == nil || !strings.Contains(err.Error(), "确认") {
		t.Fatalf("实盘没有确认应被拒绝: %v", err)
	}
	s.ConfirmedLive = true
	if got, err = s.Normalize(); err != nil || !got.IsReal() {
		t.Fatalf("确认后应合法: %v", err)
	}
	s.AccountID = ""
	if _, err = s.Normalize(); err == nil || !strings.Contains(err.Error(), "账号") {
		t.Fatalf("实盘没选账号应被拒绝: %v", err)
	}
	s.AccountID, s.RunMode = "acc-1", "paper"
	if _, err = s.Normalize(); err == nil {
		t.Fatalf("未知资金类型应被拒绝")
	}
	// 新旧两个策略在两种资金类型下都可选（旧策略在 OKX 实盘的限制在启动时检查，见 TestLegacyLive...）
	legacy := rotatingSpec("old")
	legacy.StrategyType, legacy.Params, legacy.AccountID, legacy.RunMode, legacy.ConfirmedLive = StrategyLegacy, json.RawMessage(`{}`), "acc-1", RunLive, true
	if _, err = legacy.Normalize(); err != nil {
		t.Fatalf("旧策略在实盘下也应是可选的: %v", err)
	}
}

// 创建时冻结：保存的参数必须是“完整的”，之后代码里的默认值怎么改都不影响这个机器人。
func TestCreateFreezesParams(t *testing.T) {
	r := newRig(t)
	spec := rotatingSpec("冻结")
	spec.Params = json.RawMessage(`{"step_abs":5,"amount_quote":60}`) // 只填必填参数，其余都靠默认值
	id, err := r.svc.Create(spec)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := r.st.GetBot(id)
	var saved Spec
	if err := json.Unmarshal([]byte(rec.SpecJSON), &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.ParamsFrozen {
		t.Fatalf("创建后应已冻结")
	}
	var kv map[string]any
	_ = json.Unmarshal(saved.Params, &kv)
	rt := reflect.TypeOf(rotating.Config{})
	for i := 0; i < rt.NumField(); i++ {
		tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		if _, ok := kv[tag]; !ok {
			t.Errorf("冻结后的参数缺少字段 %q：以后它的默认值一变，这个机器人的行为就会跟着变", tag)
		}
	}
	// 冻结前后得到的策略配置必须完全一致
	before, _ := spec.Normalize()
	cfgBefore, _ := before.RotatingConfig()
	cfgAfter, err := saved.RotatingConfig()
	if err != nil || !reflect.DeepEqual(cfgBefore, cfgAfter) {
		t.Fatalf("冻结不能改变配置:\n前 %+v\n后 %+v\nerr=%v", cfgBefore, cfgAfter, err)
	}
	// 已冻结的参数不再套用代码里的初始默认值（比如停机线 0.2、重锚 6 格）
	saved.Params = json.RawMessage(`{"step_abs":5,"amount_quote":60,"base_orders":6,"round_limit":20,"idle_reanchor_grids":-1,"id_prefix":"rg"}`)
	cfg, err := saved.RotatingConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StopLineRatio != 0 || cfg.IdleReanchorGrids == 6 {
		t.Errorf("已冻结的参数不应再套用默认的停机线/重锚: stop=%v idle=%v", cfg.StopLineRatio, cfg.IdleReanchorGrids)
	}

	// 旧策略同样冻结
	old := rotatingSpec("旧")
	old.StrategyType, old.Params = StrategyLegacy, json.RawMessage(`{"grid_count":6}`)
	id2, err := r.svc.Create(old)
	if err != nil {
		t.Fatal(err)
	}
	rec2, _ := r.st.GetBot(id2)
	var saved2 Spec
	_ = json.Unmarshal([]byte(rec2.SpecJSON), &saved2)
	var kv2 map[string]any
	_ = json.Unmarshal(saved2.Params, &kv2)
	if kv2["grid_count"].(float64) != 6 || kv2["ema_period"].(float64) != 20 || kv2["stop_loss_pct"].(float64) != 15 {
		t.Errorf("旧策略冻结后应包含用户值和全部默认值: %v", kv2)
	}
}

func TestLivePrefixIsValidAndDistinct(t *testing.T) {
	a, b := livePrefix("bot-1796467754329"), livePrefix("bot-1796467326784")
	if a == b {
		t.Fatalf("不同机器人的前缀必须不同: %s %s", a, b)
	}
	// 同一毫秒创建的两个机器人，ID 只差一个 x 后缀，前缀也必须不同
	if livePrefix("bot-1796467754329") == livePrefix("bot-1796467754329x") {
		t.Fatalf("只差后缀的两个 ID 前缀不能相同")
	}
	if livePrefix("bot-1796467754329") != livePrefix("bot-1796467754329") {
		t.Fatalf("同一个 ID 的前缀必须稳定（重启后要靠它认领自己的订单）")
	}
	for _, p := range []string{a, b, livePrefix("x"), livePrefix("bot-7")} {
		if !strings.HasPrefix(p, "rg") || len(p) < 4 || len(p) > 16 {
			t.Errorf("前缀不合法: %q", p)
		}
		// OKX 的订单号只允许字母数字：前缀里不能有会被清洗掉的符号
		for _, c := range p {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				t.Errorf("前缀 %q 含有非字母数字字符 %q，OKX 会把它清洗掉导致对账认不出自己的单", p, c)
			}
		}
	}
}

// ---------- 账号绑定 ----------

func TestBindAccountValidation(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	good := r.fakeKey("GOODKEY12345678", 5000, true)
	_ = good

	cases := []struct {
		name string
		req  BindRequest
		want string
	}{
		{"不支持的交易所", BindRequest{Name: "x", ExchangeType: "kraken", APIKey: "a", APISecret: "b"}, "不支持"},
		{"缺名称", BindRequest{Name: " ", ExchangeType: "binance_futures", APIKey: "a", APISecret: "b"}, "名称"},
		{"缺 Secret", BindRequest{Name: "x", ExchangeType: "binance_futures", APIKey: "a"}, "API Secret"},
		{"OKX 缺 Passphrase", BindRequest{Name: "x", ExchangeType: "okx", APIKey: "a", APISecret: "b"}, "Passphrase"},
		{"Key 无效连不上", BindRequest{Name: "x", ExchangeType: "binance_futures", APIKey: "BADKEY", APISecret: "b"}, "Key 无效"},
	}
	for _, c := range cases {
		if _, err := r.svc.BindAccount(ctx, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 应被拒绝并提到 %q, got %v", c.name, c.want, err)
		}
	}
	if l, _ := r.st.ListAccounts(); len(l) != 0 {
		t.Fatalf("被拒绝的绑定不能留下任何账号: %d", len(l))
	}

	// API 校验失败（没权限 / IP 不在白名单）
	bad := r.fakeKey("NOPERM1234567890", 5000, true)
	bad.balErr = errors.New("-2015 Invalid API-key, IP, or permissions")
	if _, err := r.svc.BindAccount(ctx, BindRequest{Name: "没权限", ExchangeType: "binance_futures", APIKey: "NOPERM1234567890", APISecret: "s"}); err == nil ||
		!strings.Contains(err.Error(), "白名单") {
		t.Errorf("API 校验失败应提示检查权限和 IP 白名单: %v", err)
	}
	// 账号不是双向持仓
	one := r.fakeKey("ONEWAY1234567890", 5000, false)
	_ = one
	if _, err := r.svc.BindAccount(ctx, BindRequest{Name: "单向", ExchangeType: "binance_futures", APIKey: "ONEWAY1234567890", APISecret: "s"}); err == nil ||
		!strings.Contains(err.Error(), "双向持仓") {
		t.Errorf("单向持仓账号应被拒绝: %v", err)
	}

	// 成功：返回的信息里没有凭证，只有首尾几位
	v, err := r.svc.BindAccount(ctx, BindRequest{Name: "币安主账号", ExchangeType: "binance_futures", APIKey: "GOODKEY12345678", APISecret: "TOPSECRET"})
	if err != nil {
		t.Fatalf("合法账号应绑定成功: %v", err)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "TOPSECRET") || strings.Contains(string(b), "GOODKEY12345678") || !strings.Contains(v.KeyHint, "GOOD") {
		t.Errorf("返回内容不能含完整 Key/Secret: %s", b)
	}
	// 重名
	if _, err := r.svc.BindAccount(ctx, BindRequest{Name: "币安主账号", ExchangeType: "binance_futures", APIKey: "GOODKEY12345678", APISecret: "s"}); err == nil ||
		!strings.Contains(err.Error(), "叫「币安主账号」") {
		t.Errorf("重名应被拒绝: %v", err)
	}
}

// fakeKey 登记一个只按 API Key 识别的替身（还没写进 trading_accounts，用于测试“绑定”本身）。
func (r *rig) fakeKey(key string, balance float64, hedge bool) *fakeReal {
	v := virtual.New(virtual.Config{Name: "fake-" + key, QuoteAsset: "USDC", Principal: balance, Leverage: 10}, stubReader{}, virtual.Hooks{})
	f := &fakeReal{Virtual: v, hedge: hedge}
	if r.fakes == nil {
		r.fakes = map[string]*fakeReal{}
	}
	r.fakes[key] = f
	return f
}

// 通过 HTTP 接口走一遍：绑定、列表、解绑，并确认任何响应里都不会出现凭证。
func TestAccountHTTPRoutesNeverLeakSecrets(t *testing.T) {
	r := newRig(t)
	r.fakeKey("HTTPKEY123456789", 5000, true)
	h := r.svc.Handler()
	do := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	code, body := do("POST", "/api/accounts", `{"name":"HTTP账号","exchange_type":"binance_futures","api_key":"HTTPKEY123456789","api_secret":"SUPERSECRETVALUE"}`)
	if code != 200 {
		t.Fatalf("绑定应成功: %d %s", code, body)
	}
	code, list := do("GET", "/api/accounts", "")
	if code != 200 || !strings.Contains(list, "HTTP账号") {
		t.Fatalf("列表应包含刚绑定的账号: %d %s", code, list)
	}
	for _, leak := range []string{"SUPERSECRETVALUE", "HTTPKEY123456789", "api_secret", "passphrase"} {
		if strings.Contains(body, leak) || strings.Contains(list, leak) {
			t.Errorf("响应里不应出现 %q", leak)
		}
	}
	code, body = do("POST", "/api/accounts", `{"name":"坏的","exchange_type":"okx","api_key":"a","api_secret":"b"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "Passphrase") {
		t.Errorf("OKX 缺 Passphrase 应返回 400: %d %s", code, body)
	}
}

// ---------- 启动前检查 ----------

func TestLiveStartRefusals(t *testing.T) {
	r := newRig(t)
	r.price(2000)

	// 1) 账号不存在：创建时就被拒绝；账号后来被解绑：启动时被拒绝
	if _, err := r.svc.Create(liveSpec("没有这个账号", "acc-missing")); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("创建时就应拒绝不存在的账号: %v", err)
	}
	r.addAccount("acc-gone", "会被解绑的账号", 5000, true)
	id, err := r.svc.Create(liveSpec("找不到账号", "acc-gone"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.st.DeleteAccount("acc-gone") // 模拟账号后来被解绑
	if err := r.svc.Start(id); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("账号已被解绑应拒绝启动: %v", err)
	}

	// 2) 账号后来被改成了单向持仓
	f := r.addAccount("acc-1", "币安主账号", 5000, false)
	id1, _ := r.svc.Create(liveSpec("单向", "acc-1"))
	if err := r.svc.Start(id1); err == nil || !strings.Contains(err.Error(), "双向持仓") {
		t.Fatalf("单向持仓应拒绝: %v", err)
	}
	f.hedge = true

	// 3) 该交易对上已有挂单
	if _, err := f.PlaceOrder(context.Background(), exchange.OrderRequest{Symbol: "ETHUSDC", Side: exchange.SideBuy, PositionSide: exchange.PositionLong,
		Type: exchange.OrderTypeLimit, Price: 1500, Quantity: 0.05, ClientOrderID: "manual1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Start(id1); err == nil || !strings.Contains(err.Error(), "已有 1 张挂单") {
		t.Fatalf("已有挂单应拒绝: %v", err)
	}
	oo, _ := f.GetOpenOrders(context.Background(), "ETHUSDC")
	for _, o := range oo {
		_ = f.CancelOrder(context.Background(), "ETHUSDC", o.ExchangeOrderID)
	}
	r.price(2000)

	// 4) 该交易对上已有持仓
	if _, err := f.PlaceOrder(context.Background(), exchange.OrderRequest{Symbol: "ETHUSDC", Side: exchange.SideBuy, PositionSide: exchange.PositionLong,
		Type: exchange.OrderTypeMarket, Quantity: 0.05}); err != nil {
		t.Fatal(err)
	}
	r.price(2000)
	if err := r.svc.Start(id1); err == nil || !strings.Contains(err.Error(), "已有持仓") {
		t.Fatalf("已有持仓应拒绝: %v", err)
	}
	if r.svc.IsRunning(id1) {
		t.Fatalf("拒绝启动后不应在运行")
	}
	if rec, _ := r.st.GetBot(id1); rec == nil || rec.Enabled {
		t.Fatalf("拒绝启动后不应被标记为启用（重启后不会被自动拉起）")
	}
}

func TestLiveStartRefusesInsufficientBalance(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	r.addAccount("acc-1", "小账户", 500, true) // 分配资金 1000 > 可用 500
	id, _ := r.svc.Create(liveSpec("余额不足", "acc-1"))
	if err := r.svc.Start(id); err == nil || !strings.Contains(err.Error(), "可用余额") {
		t.Fatalf("余额不足应拒绝: %v", err)
	}
}

// ---------- 多机器人并行、互不影响 ----------

// 同一账号同一交易对只允许一个机器人；但不同账号上的同一交易对、
// 以及虚拟机器人，可以同时运行，各自的订单、台账互相独立。
func TestMultipleBotsRunIndependently(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	fa := r.addAccount("acc-a", "币安主账号", 5000, true)
	fb := r.addAccount("acc-b", "币安子账号", 5000, true)

	idA := r.createStart(liveSpec("机器人A", "acc-a"))
	idB := r.createStart(liveSpec("机器人B", "acc-b"))
	idV := r.createStart(rotatingSpec("虚拟C"))
	for _, id := range []string{idA, idB, idV} {
		if !r.svc.IsRunning(id) {
			t.Fatalf("%s 应在运行", id)
		}
	}
	// 同账号同交易对的第二个机器人被拒绝
	dup, _ := r.svc.Create(liveSpec("重复A", "acc-a"))
	if err := r.svc.Start(dup); err == nil || !strings.Contains(err.Error(), "只允许一个机器人") {
		t.Fatalf("同账号同交易对应拒绝: %v", err)
	}

	pa, pb := livePrefix(idA), livePrefix(idB)
	if ea, _ := openByPrefix(fa, pa); ea != 6 {
		t.Fatalf("A 应在自己的账号挂 6 张单, got %d", ea)
	}
	if ea, _ := openByPrefix(fa, pb); ea != 0 {
		t.Fatalf("A 的账号里不应有 B 的订单")
	}
	if eb, _ := openByPrefix(fb, pb); eb != 6 {
		t.Fatalf("B 应在自己的账号挂 6 张单, got %d", eb)
	}

	// 让行情只成交 A 账号的买单：B 账号的替身不再收行情，所以 B 不会有任何成交
	r.step(idA)
	r.step(idB)
	r.step(idV)
	r.price(2000)
	r.price(1994.8)
	r.step(idA)
	r.step(idB)
	r.step(idV)
	dA, _ := r.svc.Get(context.Background(), idA)
	dV, _ := r.svc.Get(context.Background(), idV)
	if dA.Summary.AccountName != "币安主账号" || dV.Summary.AccountName != "虚拟金库" {
		t.Errorf("摘要里的账号名不对: %q %q", dA.Summary.AccountName, dV.Summary.AccountName)
	}
	if len(dA.Rotating.Lots) == 0 || len(dV.Rotating.Lots) == 0 {
		t.Fatalf("A 和 虚拟C 都应该成交了: A=%d V=%d", len(dA.Rotating.Lots), len(dV.Rotating.Lots))
	}

	// 停掉 A，不影响 B 和虚拟C
	if err := r.svc.Stop(idA); err != nil {
		t.Fatal(err)
	}
	if !r.svc.IsRunning(idB) || !r.svc.IsRunning(idV) {
		t.Fatalf("停掉 A 不应影响 B 和 虚拟C")
	}
	r.step(idB)
	r.step(idV)

	// 删除账号：还有机器人在用时拒绝
	if err := r.svc.DeleteAccount("acc-b"); err == nil || !strings.Contains(err.Error(), "机器人B") {
		t.Fatalf("还有机器人在用的账号不能解绑: %v", err)
	}
	list, _ := r.svc.ListAccounts()
	counts := map[string]int{}
	for _, a := range list {
		counts[a.ID] = a.BotCount
	}
	if counts["acc-a"] != 2 || counts["acc-b"] != 1 { // acc-a 上有 机器人A 和 重复A
		t.Errorf("账号上的机器人数量不对: %v", counts)
	}
}

// 一个机器人出错（panic）只停它自己：其它机器人照常运行，进程不会退出。
func TestPanicInOneBotDoesNotAffectOthers(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	fa := r.addAccount("acc-a", "会出错的账号", 5000, true)
	r.addAccount("acc-b", "正常账号", 5000, true)
	idBad := r.createStart(liveSpec("会崩的", "acc-a"))
	idOK := r.createStart(liveSpec("正常的", "acc-b"))
	idV := r.createStart(rotatingSpec("虚拟的"))

	fa.panicTicker = true
	if err := r.svc.Step(idBad); err != nil { // 内部 panic 被 safeStep 接住，不会传出来
		t.Fatalf("Step 本身不应出错: %v", err)
	}
	// 停止是异步的：Stop 先把机器人从运行表里摘掉（IsRunning 立刻变 false），
	// 然后才撤单、写库、标记“未启用”、写事件日志。慢磁盘上这些写库要几百毫秒，
	// 所以必须等到最终状态再断言，不能一看到“不在运行”就去读数据库。
	state := func() (stopped, disabled, logged bool) {
		stopped = !r.svc.IsRunning(idBad)
		if rec, _ := r.st.GetBot(idBad); rec != nil {
			disabled = !rec.Enabled
		}
		evs, _ := r.st.RecentBotEvents(idBad, 20)
		for _, e := range evs {
			if e.Type == "error" && strings.Contains(e.Message, "不影响其它机器人") {
				logged = true
			}
		}
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		stopped, disabled, logged := state()
		if stopped && disabled && logged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("20 秒内出错的机器人没有收尾: 已停止=%v 已标记未启用=%v 有故障隔离日志=%v", stopped, disabled, logged)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 其它机器人完全不受影响，仍能继续推进
	for _, id := range []string{idOK, idV} {
		if !r.svc.IsRunning(id) {
			t.Fatalf("%s 不应被连带停止", id)
		}
		if err := r.svc.Step(id); err != nil {
			t.Fatalf("%s 应能继续运行: %v", id, err)
		}
	}
	fa.panicTicker = false
}

// ---------- 真实账号机器人的完整闭环 ----------

// 下单 → 成交 → 止盈 → 账户视图按台账结算；不订阅行情源，只保存策略台账（没有金库状态）。
func TestLiveBotTradesAndAccountsFromLedger(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	f := r.addAccount("acc-1", "币安主账号", 5000, true)
	id := r.createStart(liveSpec("新策略实盘", "acc-1"))
	pfx := livePrefix(id)

	if n := r.feeds.get(r.feeds.started, "ETHUSDC"); n != 0 {
		t.Errorf("真实账号机器人不应启动行情源（用交易所自己的行情）, got %d", n)
	}
	if e, _ := openByPrefix(f, pfx); e != 6 {
		t.Fatalf("应在真实账号上挂出 6 张带前缀 %s 的入场单, got %d", pfx, e)
	}
	r.step(id)
	r.price(2000)   // 让刚挂出的入场单先生效（模拟交易所有下单延迟）
	r.price(1994.8) // 穿过 1995 的买单
	r.step(id)
	r.price(1994.8) // 让刚挂出的止盈单先生效，再让价格穿过它，否则会被当成吃单
	if e, tp := openByPrefix(f, pfx); tp != 1 || e != 6 {
		t.Fatalf("成交后应有 1 张止盈单并补满 6 张入场单: entries=%d tps=%d", e, tp)
	}
	r.price(2001) // 穿过 2000 的止盈单
	r.step(id)

	d, err := r.svc.Get(context.Background(), id)
	if err != nil || d == nil {
		t.Fatalf("Get: %v", err)
	}
	if d.Summary.AccountID != "acc-1" || d.Summary.Trips != 1 || !d.Summary.Running {
		t.Fatalf("摘要不符: %+v", d.Summary)
	}
	// 净利 = (2000-1995)×0.03 − maker 费率 0.0002×(1995+2000)×0.03（费率在创建时从账号读取）
	want := 1000 + 5*0.03 - 0.0002*(1995+2000)*0.03
	if math.Abs(d.Summary.Equity-want) > 1e-6 || math.Abs(d.Account.Fees-0.0002*(1995+2000)*0.03) > 1e-9 {
		t.Errorf("净值 = %.6f fees=%.6f, want %.6f", d.Summary.Equity, d.Account.Fees, want)
	}
	if len(d.OpenOrders) == 0 {
		t.Errorf("详情应显示真实账号上的挂单")
	}
	r.svc.persist(r.svc.rts[id])
	rec, _ := r.st.GetBot(id)
	if rec.VaultState != "" || rec.StrategyState == "" {
		t.Errorf("真实账号机器人应只保存策略状态: vault=%q strat空=%v", rec.VaultState, rec.StrategyState == "")
	}
	if err := r.svc.AdjustVault(id, 100); err == nil {
		t.Errorf("真实账号机器人不应支持调整金库本金")
	}
}

// 停止：只撤入场单，持仓和止盈单留在交易所；再启动后认领原来的止盈单，不重复挂。
func TestLiveStopCancelsEntriesOnlyAndRestartAdoptsTPs(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	f := r.addAccount("acc-1", "币安主账号", 5000, true)
	id := r.createStart(liveSpec("停止语义", "acc-1"))
	pfx := livePrefix(id)
	r.step(id)
	r.price(2000)
	r.price(1994.8)
	r.step(id) // 1 笔持仓 + 1 张止盈单

	if err := r.svc.Stop(id); err != nil {
		t.Fatal(err)
	}
	r.price(1994.8)
	if e, tp := openByPrefix(f, pfx); e != 0 || tp != 1 {
		t.Fatalf("停止后应只剩止盈单: entries=%d tps=%d", e, tp)
	}
	if rec, _ := r.st.GetBot(id); rec.Enabled {
		t.Errorf("手动停止后不应再被自动恢复")
	}
	if err := r.svc.Start(id); err != nil {
		t.Fatalf("重新启动: %v", err)
	}
	r.step(id)
	e, tp := openByPrefix(f, pfx)
	if tp != 1 {
		t.Errorf("重启后应认领原来的止盈单而不是重复挂: tps=%d", tp)
	}
	if e != 6 {
		t.Errorf("重启后应重新铺 6 张入场单, got %d", e)
	}
	d, _ := r.svc.Get(context.Background(), id)
	if d.Rotating == nil || len(d.Rotating.Lots) != 1 {
		t.Errorf("持仓台账应保留 1 笔: %+v", d.Rotating)
	}
}

// 删除：交易所上还有这个机器人的持仓/止盈单时默认拒绝，强制删除才放行。
func TestLiveDeleteGuard(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	r.addAccount("acc-1", "币安主账号", 5000, true)

	id0 := r.createStart(liveSpec("无持仓", "acc-1"))
	r.step(id0)
	if err := r.svc.Delete(id0); err != nil {
		t.Fatalf("没有持仓时应能直接删除: %v", err)
	}
	r.price(2000) // 让撤单生效
	if oo, _ := r.fakeOf("acc-1").GetOpenOrders(context.Background(), "ETHUSDC"); len(oo) != 0 {
		t.Fatalf("删除后不应在交易所留下挂单, 还剩 %d", len(oo))
	}

	id := r.createStart(liveSpec("删除保护", "acc-1"))
	r.step(id)
	r.price(2000)
	r.price(1994.8)
	r.step(id)
	if err := r.svc.Delete(id); err == nil || !strings.Contains(err.Error(), "强制删除") {
		t.Fatalf("有持仓时应拒绝普通删除: %v", err)
	}
	if rec, _ := r.st.GetBot(id); rec == nil {
		t.Fatalf("被拒绝后机器人应还在")
	}
	if err := r.svc.DeleteForce(id); err != nil {
		t.Fatalf("强制删除应成功: %v", err)
	}
	if rec, _ := r.st.GetBot(id); rec != nil {
		t.Fatalf("强制删除后应已删除")
	}
}

func (r *rig) fakeOf(accountID string) *fakeReal {
	a, _ := r.st.GetAccount(accountID)
	return r.fakes[a.APIKey]
}

// ---------- 小金库（虚拟资金）机器人挂在账号下 ----------

// 小金库机器人跟随所选账号的交易所：OKX 账号用 OKX 行情源和 OKX 的行情中心，
// 默认交易所（币安）的行情不会串进来；资金是虚拟的，不会在交易所下任何真实订单。
func TestVaultBotFollowsAccountExchange(t *testing.T) {
	r := newRig(t)
	okx := r.addAccountOn("acc-okx", "OKX 账号", "okx", 5000, true)
	bin := r.addAccount("acc-bin", "币安账号", 5000, true)

	idOKX := r.createStart(vaultSpec("OKX 小金库", "acc-okx"))
	idBin := r.createStart(vaultSpec("币安小金库", "acc-bin"))

	// 行情源在后台协程里启动，等它们落地再检查
	var gotOKX, gotBin int
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		r.feeds.mu.Lock()
		gotOKX, gotBin = r.feeds.byExFeed["okx|ETHUSDC"], r.feeds.byExFeed["binance_futures|ETHUSDC"]
		r.feeds.mu.Unlock()
		if gotOKX >= 1 && gotBin >= 1 {
			break
		}
	}
	if gotOKX != 1 || gotBin != 1 {
		t.Fatalf("两个交易所各启动一个行情源: okx=%d binance=%d", gotOKX, gotBin)
	}

	// 只在 OKX 的行情中心发布价格：OKX 机器人成交，币安机器人不动
	okxHub := r.svc.hubFor("okx")
	if okxHub == r.svc.Hub() {
		t.Fatalf("OKX 必须有自己独立的行情中心，否则同名交易对会串行情")
	}
	r.priceOn(okxHub, 2000)
	r.step(idOKX)
	r.priceOn(okxHub, 2000)
	r.priceOn(okxHub, 1994.8)
	r.step(idOKX)
	r.step(idBin)
	dOKX, _ := r.svc.Get(context.Background(), idOKX)
	dBin, _ := r.svc.Get(context.Background(), idBin)
	if len(dOKX.Rotating.Lots) == 0 {
		t.Fatalf("OKX 小金库机器人应在 OKX 行情下成交")
	}
	if len(dBin.Rotating.Lots) != 0 {
		t.Fatalf("币安小金库机器人不应受 OKX 行情影响")
	}
	if dOKX.Summary.RunMode != RunVault || dOKX.Summary.AccountName != "OKX 账号" || dOKX.Summary.Exchange != "OKX 合约" {
		t.Errorf("摘要里的账号/资金类型/交易所不对: %+v", dOKX.Summary)
	}
	// 小金库不下真实订单：真实账号的替身交易所上没有任何挂单
	for name, f := range map[string]*fakeReal{"okx": okx, "bin": bin} {
		if oo, _ := f.GetOpenOrders(context.Background(), "ETHUSDC"); len(oo) != 0 {
			t.Errorf("%s: 小金库机器人不应在真实账号上下单, 有 %d 张", name, len(oo))
		}
	}
	// 手续费率来自所选账号（创建时读取）
	rec, _ := r.st.GetBot(idOKX)
	var saved Spec
	_ = json.Unmarshal([]byte(rec.SpecJSON), &saved)
	if saved.Sim.MakerFee == nil || *saved.Sim.MakerFee != 0.0002 {
		t.Errorf("小金库应采用所选账号的真实费率: %+v", saved.Sim.MakerFee)
	}
	// 停止后释放对应交易所的行情源
	_ = r.svc.Stop(idOKX)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.svc.mu.Lock()
		_, still := r.svc.feeds["okx|ETHUSDC"]
		r.svc.mu.Unlock()
		if !still {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, still := r.svc.feeds["okx|ETHUSDC"]; still {
		t.Errorf("停止后应释放 OKX 行情源")
	}
}

// 账号被解绑后，挂在它下面的小金库机器人不能悄悄改用别的交易所的行情。
func TestVaultBotRefusesWhenAccountMissing(t *testing.T) {
	r := newRig(t)
	r.addAccount("acc-gone", "会被解绑的账号", 5000, true)
	id, err := r.svc.Create(vaultSpec("孤儿", "acc-gone"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.st.DeleteAccount("acc-gone") // 模拟账号后来被解绑
	if err := r.svc.Start(id); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("账号不存在时应拒绝，而不是用默认行情: %v", err)
	}
}

// 同一账号同一交易对：实盘机器人之间互斥；小金库机器人不下真实订单，可以和任何机器人并存。
func TestSameAccountSymbolConflictOnlyAmongLiveBots(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	r.addAccount("acc-1", "币安主账号", 5000, true)
	live1 := r.createStart(liveSpec("实盘1", "acc-1"))
	v1 := r.createStart(vaultSpec("小金库1", "acc-1"))
	v2 := r.createStart(vaultSpec("小金库2", "acc-1"))
	for _, id := range []string{live1, v1, v2} {
		if !r.svc.IsRunning(id) {
			t.Fatalf("%s 应在运行", id)
		}
	}
	live2, _ := r.svc.Create(liveSpec("实盘2", "acc-1"))
	if err := r.svc.Start(live2); err == nil || !strings.Contains(err.Error(), "只允许一个机器人") {
		t.Fatalf("同账号同交易对的第二个实盘机器人应被拒绝: %v", err)
	}
}

// ---------- 旧策略（EMA/ATR）在真实账号上 ----------

func legacySpec(name, accountID, mode string) Spec {
	return Spec{
		Name: name, StrategyType: StrategyLegacy, Symbol: "ETHUSDC", TickIntervalSec: 1, AccountID: accountID, RunMode: mode, ConfirmedLive: mode == RunLive,
		Params: json.RawMessage(`{"mode":"neutral","grid_count":4,"per_grid_quote_amount":50,"min_recenter_interval_sec":0}`),
		Vault:  VaultSpec{Principal: 1000, Leverage: 3},
	}
}

// OKX 会改写订单号，旧策略靠订单号精确匹配会误判订单状态：实盘必须拒绝，并说明原因和替代办法。
func TestLegacyLiveRefusedOnOKXButVaultAllowed(t *testing.T) {
	r := newRig(t)
	r.price(2000)
	r.addAccountOn("acc-okx", "OKX 账号", "okx", 5000, true)
	id, err := r.svc.Create(legacySpec("旧策略OKX实盘", "acc-okx", RunLive))
	if err != nil {
		t.Fatal(err)
	}
	err = r.svc.Start(id)
	if err == nil || !strings.Contains(err.Error(), "只支持币安") || !strings.Contains(err.Error(), "小金库") {
		t.Fatalf("OKX 上的旧策略实盘应被拒绝并给出替代办法: %v", err)
	}
	if r.svc.IsRunning(id) {
		t.Fatalf("被拒绝后不应在运行")
	}
	// 同一账号的小金库里，旧策略可以正常运行
	if _, err := r.svc.Create(legacySpec("旧策略OKX小金库", "acc-okx", RunVault)); err != nil {
		t.Fatalf("旧策略在小金库里应可创建: %v", err)
	}
}

// 币安账号上的旧策略实盘：真实下单；停止时只撤入场单，止盈单和持仓留在交易所。
func TestLegacyLiveOnBinanceStopCancelsEntriesOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("需要等待旧策略的后台循环")
	}
	r := newRig(t)
	r.price(2000)
	f := r.addAccount("acc-1", "币安主账号", 5000, true)
	id := r.createStart(legacySpec("旧策略实盘", "acc-1", RunLive))
	var entries int
	count := func() (e, other int) {
		oo, _ := f.GetOpenOrders(context.Background(), "ETHUSDC")
		for _, o := range oo {
			if strings.HasPrefix(o.ClientOrderID, "ETHUSDC-B-") || strings.HasPrefix(o.ClientOrderID, "ETHUSDC-S-") {
				e++
			} else {
				other++
			}
		}
		return
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		r.price(2000)
		if entries, _ = count(); entries > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if entries == 0 {
		t.Fatalf("旧策略应在真实账号上挂出网格单")
	}
	d, err := r.svc.Get(context.Background(), id)
	if err != nil || d.Summary.RunMode != RunLive || d.Legacy == nil || d.Summary.AccountName != "币安主账号" {
		t.Fatalf("摘要/快照不对: %+v err=%v", d.Summary, err)
	}
	if d.Account.Principal != 1000 || d.Account.Equity < 999 {
		t.Errorf("账户视图应由旧策略台账拼出: %+v", d.Account)
	}
	if err := r.svc.Stop(id); err != nil {
		t.Fatal(err)
	}
	r.price(2000) // 让撤单生效
	if e, _ := count(); e != 0 {
		t.Fatalf("停止后入场单应全部撤掉, 还剩 %d", e)
	}
	// 同账号同交易对：旧策略实盘和新策略实盘也互斥
	_ = r.svc.Start(id)
	other, _ := r.svc.Create(liveSpec("新策略实盘", "acc-1"))
	if err := r.svc.Start(other); err == nil || !strings.Contains(err.Error(), "只允许一个机器人") {
		t.Fatalf("同账号同交易对的新旧策略实盘应互斥: %v", err)
	}
	_ = r.svc.Stop(id)
}
