package store

import (
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestBotCRUDAndState(t *testing.T) {
	st := openTemp(t)
	if r, err := st.GetBot("nope"); err != nil || r != nil {
		t.Fatalf("不存在应返回 nil,nil: %v %v", r, err)
	}
	if err := st.SaveBot(BotRecord{ID: "b1", Name: "ETH 新策略", StrategyType: "rotating_grid", Symbol: "ETHUSDC", SpecJSON: `{"a":1}`}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveBot(BotRecord{ID: "b2", Name: "ETH 旧策略", StrategyType: "ema_atr_grid", Symbol: "ETHUSDC", SpecJSON: `{}`, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveBotState("b1", `{"s":1}`, `{"v":2}`); err != nil {
		t.Fatal(err)
	}
	r, _ := st.GetBot("b1")
	if r.StrategyState != `{"s":1}` || r.VaultState != `{"v":2}` || r.Enabled {
		t.Fatalf("状态不符: %+v", r)
	}
	// 更新静态配置不应清掉状态
	if err := st.SaveBot(BotRecord{ID: "b1", Name: "改名", StrategyType: "rotating_grid", Symbol: "ETHUSDC", SpecJSON: `{"a":2}`, CreatedAt: r.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	r, _ = st.GetBot("b1")
	if r.Name != "改名" || r.SpecJSON != `{"a":2}` || r.StrategyState != `{"s":1}` {
		t.Fatalf("更新配置不应清掉状态: %+v", r)
	}
	if err := st.SetBotEnabled("b1", true); err != nil {
		t.Fatal(err)
	}
	list, _ := st.ListBots()
	if len(list) != 2 || !list[0].Enabled || !list[1].Enabled {
		t.Fatalf("列表不符: %+v", list)
	}
}

func TestBotEventsEquityAndDelete(t *testing.T) {
	st := openTemp(t)
	_ = st.SaveBot(BotRecord{ID: "b1", Name: "x", StrategyType: "rotating_grid", Symbol: "ETHUSDC", SpecJSON: `{}`})
	_ = st.SaveBot(BotRecord{ID: "b2", Name: "y", StrategyType: "rotating_grid", Symbol: "SOLUSDT", SpecJSON: `{}`})
	t0 := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		_ = st.LogBotEvent("b1", "take_profit", "e", t0.Add(time.Duration(i)*time.Second))
		_ = st.RecordBotEquity("b1", EquityPoint{Time: t0.Add(time.Duration(i) * time.Minute), Equity: 1000 + float64(i), Trips: i})
	}
	_ = st.LogBotEvent("b2", "init", "other", t0)
	_ = st.RecordBotEquity("b2", EquityPoint{Time: t0, Equity: 300})

	evs, _ := st.RecentBotEvents("b1", 3)
	if len(evs) != 3 || !evs[0].CreatedAt.After(evs[2].CreatedAt) {
		t.Fatalf("应返回最近 3 条且新的在前: %+v", evs)
	}
	eq, _ := st.BotEquity("b1", 3)
	if len(eq) != 3 || eq[0].Equity != 1002 || eq[2].Equity != 1004 {
		t.Fatalf("应返回最近 3 个采样点且按时间升序: %+v", eq)
	}
	if err := st.DeleteBot("b1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.GetBot("b1"); r != nil {
		t.Fatalf("应已删除")
	}
	if e, _ := st.RecentBotEvents("b1", 10); len(e) != 0 {
		t.Fatalf("事件应一并删除")
	}
	if e, _ := st.BotEquity("b1", 10); len(e) != 0 {
		t.Fatalf("净值记录应一并删除")
	}
	if e, _ := st.RecentBotEvents("b2", 10); len(e) != 1 {
		t.Fatalf("不应影响其他机器人")
	}
}
