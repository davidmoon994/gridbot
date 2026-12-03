package rotating

import (
	"fmt"
	"math"
	"strconv"
)

// 格线数学。格线 k 的价格 = Origin + k×Step（Origin、Step 都是 tick 的整数倍，
// 所以格线价格天然落在 tick 上，不需要再取整）。

const idxEps = 1e-6

func (e *Engine) line(slot int) float64 {
	return round8(e.st.Origin + float64(slot)*e.st.Step)
}

// idxFloor：价格所在格子的下沿格线序号（价格 ∈ [L_j, L_{j+1})）。
func (e *Engine) idxFloor(p float64) int {
	x := (p - e.st.Origin) / e.st.Step
	return int(math.Floor(x + idxEps))
}

// idxStrictBelow：严格低于价格的最近格线序号（价格恰好在格线上时取下一条）。
func (e *Engine) idxStrictBelow(p float64) int {
	x := (p - e.st.Origin) / e.st.Step
	return int(math.Ceil(x-idxEps)) - 1
}

// idxStrictAbove：严格高于价格的最近格线序号。
func (e *Engine) idxStrictAbove(p float64) int {
	x := (p - e.st.Origin) / e.st.Step
	return int(math.Floor(x+idxEps)) + 1
}

// anchorFor 返回在当前价格下重置 P0 后的锚点序号 A：
//   - 多头轮：A-1 = 严格低于价格的最近格线，即入场单最高可以挂到价格下方最近一格；
//   - 空头轮：A+1 = 严格高于价格的最近格线。
//
// 所以新 P0 与当前价最多差一个步长，并且始终在同一套格线上。
func (e *Engine) anchorFor(dir Direction, p float64) int {
	if dir == DirLong {
		return e.idxStrictBelow(p) + 1
	}
	return e.idxStrictAbove(p) - 1
}

// clientID 生成确定性的客户端订单号：rg{E|T}{L|S}{格位}_{序号}，负格位用 n 前缀。
// 长度远小于交易所 36 字符上限。
func clientID(kind byte, dir Direction, slot int, seq int) string {
	d := "L"
	if dir == DirShort {
		d = "S"
	}
	s := strconv.Itoa(slot)
	if slot < 0 {
		s = "n" + strconv.Itoa(-slot)
	}
	return fmt.Sprintf("rg%c%s%s_%d", kind, d, s, seq)
}
