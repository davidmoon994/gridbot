package marketdata

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHubDeliversInOrderAndFiltersBySymbol(t *testing.T) {
	h := NewHub()
	var a, b, all []string
	h.Subscribe("ETHUSDC", func(ev Event) { a = append(a, ev.Symbol+string(ev.Kind)) })
	h.Subscribe("SOLUSDT", func(ev Event) { b = append(b, ev.Symbol+string(ev.Kind)) })
	h.Subscribe("", func(ev Event) { all = append(all, ev.Symbol+string(ev.Kind)) })
	now := time.Unix(1, 0)
	h.Publish(Event{Kind: KindTrade, Symbol: "ETHUSDC", Time: now, Price: 1})
	h.Publish(Event{Kind: KindTrade, Symbol: "SOLUSDT", Time: now, Price: 2})
	h.Publish(Event{Kind: KindStatus, Time: now, Connected: false})
	if len(a) != 2 || a[0] != "ETHUSDCtrade" || a[1] != "status" {
		t.Errorf("ETH 订阅者收到 %v（应收到自己的成交和状态事件）", a)
	}
	if len(b) != 2 || len(all) != 3 {
		t.Errorf("SOL=%v all=%v", b, all)
	}
}

func TestUnsubscribe(t *testing.T) {
	h := NewHub()
	n := 0
	un := h.Subscribe("", func(Event) { n++ })
	h.Publish(Event{Kind: KindTrade})
	un()
	h.Publish(Event{Kind: KindTrade})
	if n != 1 {
		t.Fatalf("取消订阅后不应再收到事件: %d", n)
	}
}

func TestRecorderAndReadFileRoundTrip(t *testing.T) {
	for _, name := range []string{"rec.jsonl", "rec.jsonl.gz"} {
		h := NewHub()
		path := filepath.Join(t.TempDir(), name)
		rec, err := NewRecorder(h, path)
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
		in := []Event{
			{Kind: KindTrade, Symbol: "ETHUSDC", Time: t0, Price: 2000.5, Qty: 0.2, BuyerMaker: true},
			{Kind: KindBook, Symbol: "ETHUSDC", Time: t0.Add(time.Second), Bid: 2000.4, Ask: 2000.5, BidQty: 3, AskQty: 4},
			{Kind: KindMark, Symbol: "ETHUSDC", Time: t0.Add(2 * time.Second), MarkPrice: 2000.45, FundingRate: 0.0001, NextFunding: t0.Add(8 * time.Hour)},
			{Kind: KindStatus, Time: t0.Add(3 * time.Second), Connected: false, Note: "断线"},
		}
		Replay(h, in)
		if rec.Count() != int64(len(in)) {
			t.Fatalf("%s: 录制数 %d", name, rec.Count())
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		out, err := ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != len(in) {
			t.Fatalf("%s: 读回 %d 个事件, want %d", name, len(out), len(in))
		}
		for i := range in {
			if !out[i].Time.Equal(in[i].Time) || out[i].Kind != in[i].Kind || out[i].Price != in[i].Price ||
				out[i].Bid != in[i].Bid || out[i].MarkPrice != in[i].MarkPrice || out[i].FundingRate != in[i].FundingRate ||
				out[i].Note != in[i].Note || out[i].BuyerMaker != in[i].BuyerMaker {
				t.Fatalf("%s: 第 %d 个事件不一致: %+v vs %+v", name, i, out[i], in[i])
			}
		}
	}
}
