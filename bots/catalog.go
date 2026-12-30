package bots

// Param 是策略参数的声明：控制台据此自动生成表单，新增或修改策略参数时不用改前端。
type Param struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // number | int | select | bool | text
	Default any      `json:"default"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
	Step    *float64 `json:"step,omitempty"`
	Options []string `json:"options,omitempty"`
	Help    string   `json:"help,omitempty"`
	Group   string   `json:"group,omitempty"`
}

// StrategyInfo 描述一个可选策略。
type StrategyInfo struct {
	Type        string  `json:"type"`
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Params      []Param `json:"params"`
}

func f(v float64) *float64 { return &v }

// Catalog 返回全部可选策略及其参数声明。
func Catalog() []StrategyInfo {
	return []StrategyInfo{
		{
			Type:  StrategyRotating,
			Label: "轮换固定步长网格",
			Description: "固定步长格线，每轮只开一个方向并始终保持 B 张基础入场单；成交后立刻挂止盈；" +
				"本轮未止盈单数达到上限就换方向；纯利润达到目标落袋并把锚点重置到当前价；" +
				"没有止损和驱逐，只有停机线（多空总保证金占金库净值的比例）。",
			Params: []Param{
				{Name: "start_direction", Label: "起始方向", Type: "select", Default: "auto", Options: []string{"auto", "long", "short"}, Help: "auto：资金费为正先做空、为负先做多、拿不到先做多", Group: "基础"},
				{Name: "step_abs", Label: "步长（固定数额）", Type: "number", Default: 0, Min: f(0), Help: "计价货币。填了就优先使用；为 0 时用下面的比例。启动时锁定", Group: "基础"},
				{Name: "step_pct", Label: "步长（占启动价 %）", Type: "number", Default: 0.2, Min: f(0), Step: f(0.01), Help: "例如 0.2 表示 0.2%。启动时按启动价换算成固定数额并锁定。步长应明显大于往返手续费", Group: "基础"},
				{Name: "amount_quote", Label: "每格金额（名义价值）", Type: "number", Default: 60, Min: f(0), Help: "不是保证金。启动时换算成固定数量并锁定（按最小下单量取整）", Group: "基础"},
				{Name: "base_orders", Label: "基础单数 B", Type: "int", Default: 6, Min: f(1), Max: f(30), Help: "始终保持挂着的入场单数量", Group: "回合"},
				{Name: "round_limit", Label: "每轮残留上限 K", Type: "int", Default: 20, Min: f(1), Max: f(200), Help: "本轮新开且仍未止盈的单数达到 K 就换方向", Group: "回合"},
				{Name: "profit_target", Label: "纯利润目标 T", Type: "number", Default: 10, Min: f(0), Help: "已实现止盈利润 − 手续费 − 资金费 达到该值就落袋并重置锚点；0 表示关闭", Group: "回合"},
				{Name: "idle_reanchor_grids", Label: "偏离重锚格数 D", Type: "int", Default: 6, Min: f(-1), Max: f(100), Help: "价格朝没有基础单可成交的方向偏离锚点达到 D 格就重置锚点；-1 关闭，0 紧跟价格", Group: "回合"},
				{Name: "stop_line_ratio", Label: "停机线 m", Type: "number", Default: 0.2, Min: f(0), Max: f(1), Step: f(0.01), Help: "多空总保证金 ÷ 金库净值 ≥ m 时停止开新单（止盈单保留）；0 表示不设。停机不是止损", Group: "风控"},
				{Name: "stop_line_resume", Label: "停机后自动恢复", Type: "bool", Default: false, Help: "开启后，保证金占比降到停机线的 80% 以下且还能再开一笔时自动继续；默认关闭即永久停机", Group: "风控"},
			},
		},
		{
			Type:        StrategyLegacy,
			Label:       "EMA/ATR 动态网格",
			Description: "网格中心跟随 EMA 移动，间距按 ATR 动态调整，价格偏离过远时重新居中；带保证金止损。原样保留，行为不变。",
			Params: []Param{
				{Name: "mode", Label: "模式", Type: "select", Default: "neutral", Options: []string{"long_only", "neutral"}, Group: "基础"},
				{Name: "grid_count", Label: "单侧网格层数", Type: "int", Default: 8, Min: f(2), Max: f(30), Group: "基础"},
				{Name: "per_grid_quote_amount", Label: "每格金额", Type: "number", Default: 50, Min: f(5), Group: "基础"},
				{Name: "ema_period", Label: "EMA 周期", Type: "int", Default: 20, Min: f(2), Group: "指标"},
				{Name: "atr_period", Label: "ATR 周期", Type: "int", Default: 14, Min: f(2), Group: "指标"},
				{Name: "atr_spacing_multiplier", Label: "间距 = ATR ×", Type: "number", Default: 0.6, Min: f(0.1), Step: f(0.1), Group: "指标"},
				{Name: "min_spacing_percent", Label: "最小间距 %", Type: "number", Default: 0.5, Min: f(0.05), Step: f(0.05), Group: "指标"},
				{Name: "max_spacing_percent", Label: "最大间距 %", Type: "number", Default: 3.05, Min: f(0.15), Step: f(0.05), Group: "指标"},
				{Name: "recenter_threshold_grids", Label: "重新居中阈值（格）", Type: "number", Default: 6, Min: f(1), Group: "重新居中"},
				{Name: "min_recenter_interval_sec", Label: "最小重新居中间隔（秒）", Type: "int", Default: 900, Min: f(0), Group: "重新居中"},
				{Name: "max_total_position_quote", Label: "最大总持仓名义价值", Type: "number", Default: 2000, Min: f(0), Group: "风控"},
				{Name: "stop_loss_pct", Label: "止损线（占保证金 %）", Type: "number", Default: 15, Min: f(1), Max: f(100), Help: "价格反向幅度约等于该值 ÷ 杠杆", Group: "风控"},
			},
		},
		{
			Type:        StrategyShortOnly,
			Label:       "固定步长只做空",
			Description: "在当前价上方按步长维护卖出限价单，价格下移时阶梯跟随下移；每笔成交后挂对应止盈买单，可选按入场价止损。可选设置未止盈持仓上限，到上限暂停开新单，止盈后自动恢复。",
			Params: []Param{
				{Name: "step_abs", Label: "步长（固定价格差）", Type: "number", Default: 0, Min: f(0), Help: "计价货币。填了就优先使用；为 0 时用百分比步长", Group: "基础"},
				{Name: "step_pct", Label: "步长（启动价 %）", Type: "number", Default: 0.5, Min: f(0), Step: f(0.01), Help: "例如 0.5 表示启动价的 0.5%；启动时锁定为固定价格差", Group: "基础"},
				{Name: "amount_quote", Label: "每张入场单名义金额", Type: "number", Default: 50, Min: f(0), Help: "计价货币金额；每张空单各用这个名义金额", Group: "基础"},
				{Name: "base_orders", Label: "基础空单数量", Type: "int", Default: 4, Min: f(1), Max: f(30), Help: "保持的未成交入场单目标数量；受未止盈持仓上限剩余名额影响", Group: "基础"},
				{Name: "max_unclosed_lots", Label: "未止盈持仓上限", Type: "int", Default: 0, Min: f(0), Max: f(200), Help: "达到数量后撤销未成交入场单并暂停开新仓，已有持仓及止盈单保留；止盈后自动恢复。0 表示不限制", Group: "退出"},
				{Name: "take_profit_pct", Label: "每笔止盈（入场价 %）", Type: "number", Default: 1, Min: f(0.01), Max: f(99), Step: f(0.1), Help: "空单成交后，在入场价下方该百分比挂只减仓买单", Group: "退出"},
				{Name: "stop_loss_pct", Label: "每笔止损（入场价 %）", Type: "number", Default: 0, Min: f(0), Max: f(99), Step: f(0.1), Help: "0 表示关闭；不是交易所托管止损单，由机器人每个策略周期轮询，触发后撤止盈并市价平空；高杠杆下可能先触发强平；机器人手动停止后不再监控", Group: "退出"},
			},
		},
	}
}
