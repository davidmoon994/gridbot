// 前端冒烟测试：用真实接口的返回当夹具，在 Node 里用桩 DOM 运行 bots.html 的脚本。
// 用法：
//   mkdir -p /tmp/uifix
//   GRIDBOT_UI_FIXTURES=/tmp/uifix go test -run TestExportUIFixtures ./bots/
//   GRIDBOT_UI_FIXTURES=/tmp/uifix node tools/ui_smoke.js
const fs = require('fs'), vm = require('vm');
const fx = JSON.parse(fs.readFileSync('' + (process.env.GRIDBOT_UI_FIXTURES || '/tmp/uifix') + '/fixtures.json', 'utf8'));
const meta = fx.meta;
const html = fs.readFileSync(require('path').join(__dirname, '..', 'server', 'webroot', 'bots.html'), 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const els = {};
const mk = id => ({ id, innerHTML: '', textContent: '', value: '', checked: false, style: {}, dataset: {},
  classList: { toggle() {}, contains() { return false; } }, addEventListener() {}, set onclick(f) { this._click = f; }, get onclick() { return this._click; } });
const calls = [];
const ctx = {
  console, setInterval() {}, confirm: () => true, location: {}, Date, Promise, JSON, Math, Number, String, Object, Array, Set, Map, Error, isNaN, parseFloat,
  document: { getElementById: id => (els[id] ||= mk(id)), querySelectorAll: () => [], hidden: false },
  fetch: async (url, opts) => {
    calls.push(url);
    const key = Object.keys(fx).find(k => k === url);
    if (!key) return { status: 404, ok: false, statusText: 'nf', json: async () => ({ error: 'no fixture for ' + url }) };
    return { status: 200, ok: true, statusText: 'OK', json: async () => fx[key] };
  },
};
vm.createContext(ctx);
els.f_strategy = mk('f_strategy'); els.f_strategy.value = 'rotating_grid'; // 浏览器里 select 会自动选中第一项
function fail(msg) { console.error('FAIL:', msg); process.exit(1); }
process.on('unhandledRejection', e => { console.error('UNHANDLED', e && e.stack || e); process.exit(2); });
(async () => {
  vm.runInContext(script, ctx);            // 执行页面脚本（含启动时的 IIFE）
  await new Promise(r => setTimeout(r, 200));
  if (!els.listBox.innerHTML.includes('ETH 旧策略')) fail('列表应包含旧策略机器人');
  if (els.listBox.innerHTML.includes('<A>')) fail('名称里的尖括号必须被转义');
  if (!els.listBox.innerHTML.includes('&lt;A&gt;')) fail('转义后的名称应出现在列表里');
  if (!els.paramFields.innerHTML.includes('p_step_pct') || !els.paramFields.innerHTML.includes('p_stop_line_ratio') || !els.paramFields.innerHTML.includes('p_stop_line_resume')) fail('参数表单应由目录生成');
  // 详情：新策略
  vm.runInContext(`selected = ${JSON.stringify(meta.a)}`, ctx);
  await vm.runInContext('renderDetail()', ctx);
  const d = els.detailBox.innerHTML;
  for (const s of ['金库本金', '轮换固定步长网格', '未止盈仓位', '基础入场单', '收益率曲线', '<svg', '事件']) if (!d.includes(s)) fail('新策略详情缺少: ' + s);
  if (d.includes('NaN') || d.includes('undefined')) fail('新策略详情出现 NaN/undefined: ' + (d.match(/.{40}(NaN|undefined).{40}/) || [''])[0]);
  // 详情：新策略处于账户保底冻结状态时，应显示原因和「解除停机」按钮
  const detKey = '/api/bots/' + meta.a, det = fx[detKey];
  const saved = JSON.stringify(det.rotating);
  Object.assign(det.rotating, { stopped: true, stop_kind: 'floor', stop_reason: '账户保底：权益回撤 20.0% 达到设定的 15%' });
  vm.runInContext(`selected = ${JSON.stringify(meta.a)}`, ctx);
  await vm.runInContext('renderDetail()', ctx);
  const f = els.detailBox.innerHTML;
  for (const x of ['账户保底冻结', '解除停机', '达到设定的 15%']) if (!f.includes(x)) fail('冻结状态缺少: ' + x);
  if (!els.btnResume || typeof els.btnResume.onclick !== 'function') fail('应绑定「解除停机」按钮');
  det.rotating = JSON.parse(saved);
  // 详情：旧策略
  vm.runInContext('selected = "legacy1"', ctx);
  await vm.runInContext('renderDetail()', ctx);
  const l = els.detailBox.innerHTML;
  for (const s of ['EMA/ATR', '中心价', '2,000.00']) if (!l.includes(s)) fail('旧策略详情缺少: ' + s);
  if (l.includes('NaN') || l.includes('undefined')) fail('旧策略详情出现 NaN/undefined');
  // 对比
  vm.runInContext(`checked.add(${JSON.stringify(meta.a)}); checked.add(${JSON.stringify(meta.b)}); lastList = ${JSON.stringify(JSON.parse(JSON.stringify(fx['/api/bots'])))};`, ctx);
  await vm.runInContext('renderCompare()', ctx);
  const c = els.viewCmp.innerHTML;
  for (const s of ['收益率曲线', '最大回撤', '触价未成交', '<polyline']) if (!c.includes(s)) fail('对比页缺少: ' + s);
  if (c.includes('NaN') || c.includes('undefined')) fail('对比页出现 NaN/undefined');
  // 表单收集
  vm.runInContext('catalog = ' + JSON.stringify(fx['/api/bots/strategies']), ctx);
  const E = id => ctx.document.getElementById(id);
  E('f_strategy').value = 'rotating_grid'; E('f_name').value = ' x '; E('f_symbol').value = 'ethusdc'; E('f_principal').value = '500'; E('f_leverage').value = '10';
  E('f_floor').value = '25'; E('s_fill').value = 'touch'; E('s_maker').value = ''; E('s_taker').value = '0.0004';
  for (const id of ['s_olat', 's_clat', 's_mmr', 's_slip']) E(id).value = '';
  const spec = vm.runInContext('collectSpec()', ctx);
  if (spec.params.stop_line_resume !== false || spec.vault.equity_floor_pct !== 25) fail('bool 参数/保底字段不符: ' + JSON.stringify(spec));
  if (spec.name !== 'x' || spec.symbol !== 'ETHUSDC' || spec.vault.principal !== 500 || spec.sim.taker_fee !== 0.0004 || 'maker_fee' in spec.sim) fail('collectSpec 结果不符: ' + JSON.stringify(spec));
  console.log('UI smoke OK;', calls.length, 'API calls;', 'detail html', d.length, 'bytes');
})().catch(e => fail(e.stack || e));
