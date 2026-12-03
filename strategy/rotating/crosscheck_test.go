package rotating

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"testing"
)

// TestCrossCheckCSV 用外部价格路径（CSV，一行一个价格）驱动引擎，输出统计，
// 用于和 Python 参考模拟器对照。默认跳过；设置 GRIDBOT_CROSSCHECK_CSV 才运行。
func TestCrossCheckCSV(t *testing.T) {
	path := os.Getenv("GRIDBOT_CROSSCHECK_CSV")
	if path == "" {
		t.Skip("未设置 GRIDBOT_CROSSCHECK_CSV")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var px []float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		v, err := strconv.ParseFloat(sc.Text(), 64)
		if err != nil {
			t.Fatal(err)
		}
		px = append(px, v)
	}
	cfg := baseCfg()
	cfg.RoundLimit = 20
	cfg.ProfitTarget = 10
	cfg.IdleReanchorGrids = 6
	ex := newFakeEx(cfg.Symbol, px[0])
	h := &harness{t: t, e: New(cfg, Env{}), ex: ex}
	h.ctx = t.Context()
	evs, err := h.e.Initialize(h.ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	h.collect(evs)
	for _, p := range px[1:] {
		h.tick(p)
	}
	st := h.e.st
	fmt.Printf("GO trips=%d flips=%d locks=%d reanchors=%d open=%d realized=%.3f errs=%d\n",
		st.Trips, st.Flips, st.Locks, st.Reanchors, len(st.Lots), st.RealizedNet, len(h.errs))
}
