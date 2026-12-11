package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTradingAccountsCRUD(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if a, err := st.GetAccount("nope"); err != nil || a != nil {
		t.Fatalf("不存在应返回 nil,nil: %v %v", a, err)
	}
	t0 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	// 同一个交易所可以绑定多个账号，不同交易所也可以
	for i, a := range []TradingAccount{
		{ID: "acc-1", Name: "币安主账号", ExchangeType: "binance_futures", APIKey: "k1", APISecret: "s1", HedgeMode: true},
		{ID: "acc-2", Name: "币安子账号", ExchangeType: "binance_futures", APIKey: "k2", APISecret: "s2", HedgeMode: true},
		{ID: "acc-3", Name: "OKX 账号", ExchangeType: "okx", APIKey: "k3", APISecret: "s3", Passphrase: "pp", HedgeMode: false},
	} {
		a.CreatedAt = t0.Add(time.Duration(i) * time.Minute)
		if err := st.SaveAccount(a); err != nil {
			t.Fatalf("保存 %s: %v", a.ID, err)
		}
	}
	got, err := st.GetAccount("acc-3")
	if err != nil || got == nil || got.Passphrase != "pp" || got.APISecret != "s3" || got.HedgeMode {
		t.Fatalf("读取 acc-3 不符: %+v err=%v", got, err)
	}
	list, _ := st.ListAccounts()
	if len(list) != 3 || list[0].ID != "acc-1" || list[2].ID != "acc-3" {
		t.Fatalf("应按创建时间排序列出 3 个账号: %+v", list)
	}

	// ID 重复不能覆盖别的账号的凭证
	if err := st.SaveAccount(TradingAccount{ID: "acc-1", Name: "冒名", ExchangeType: "okx", APIKey: "x", APISecret: "y"}); err == nil {
		t.Fatalf("重复 ID 应被拒绝")
	}
	if a, _ := st.GetAccount("acc-1"); a.APIKey != "k1" {
		t.Fatalf("原账号凭证被覆盖了")
	}
	if err := st.SaveAccount(TradingAccount{ID: "bad", Name: "", ExchangeType: "okx", APIKey: "x", APISecret: "y"}); err == nil {
		t.Fatalf("缺名称应被拒绝")
	}

	// 序列化给前端时，凭证绝不能出现
	b, _ := json.Marshal(list)
	for _, secret := range []string{"k1", "s1", "k3", "s3", "pp", "api_key", "api_secret", "passphrase"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("JSON 里不应出现凭证字段/值 %q: %s", secret, b)
		}
	}

	if err := st.DeleteAccount("acc-2"); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount("acc-2"); a != nil {
		t.Fatalf("删除后应读不到")
	}
	if list, _ := st.ListAccounts(); len(list) != 2 {
		t.Fatalf("删除后应剩 2 个: %d", len(list))
	}
}
