// Web 端契约测试（无第三方依赖，node --test 运行；CI 的 web-contract job）。
//
// 从 index.html 提取 SM_CONTRACT_LIB 纯函数块原样执行，与
// backend/internal/server/testdata/ 的金样夹具对齐——三端（Go/Android/Web）
// 契约测试共用同一契约源，任何一端改协议或格式化语义，CI 同时变红。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));
const html = readFileSync(join(here, 'index.html'), 'utf8');
const m = html.match(
  /\/\/ ===== SM_CONTRACT_LIB_BEGIN =====([\s\S]*?)\/\/ ===== SM_CONTRACT_LIB_END =====/,
);
assert.ok(m, 'index.html 缺少 SM_CONTRACT_LIB 标记块');
const lib = new Function(
  m[1] + '\nreturn { esc, dec, pct, validateEnvelope, buildPositionsView };',
)();

const fixture = JSON.parse(
  readFileSync(join(here, '..', 'testdata', 'positions_envelope.json'), 'utf8'),
);
// i18n 桩：视图构建测试用
const tStub = k => ({ side_short: 'SHORT', side_long: 'LONG', account_label: 'Paper account' }[k] || k);
const clone = () => JSON.parse(JSON.stringify(fixture));

test('金样信封通过完整 schema 校验，且十进制字符串逐字符保真', () => {
  assert.equal(lib.validateEnvelope(fixture), null);
  assert.equal(lib.dec(fixture.items[0].qty), '2');
  assert.equal(lib.dec(fixture.items[0].cost_price), '100');
  assert.equal(lib.dec(fixture.items[1].qty), '-5');
  assert.equal(lib.dec(fixture.items[1].cost_price), '—'); // null 成本 → 未知
  assert.equal(lib.pct(fixture.items[0].pl_ratio), '+5.00%');
  assert.equal(lib.pct(fixture.items[1].pl_ratio), '—');
});

test('金额展示绝不经浮点：6 位小数与超 2^53 定点值原样保真', () => {
  assert.equal(lib.dec('180.123456'), '180.123456');
  assert.equal(lib.dec('9007199254740.000001'), '9007199254740.000001');
  assert.equal(lib.dec('0.000001'), '0.000001');
});

test('百分比 half-even 舍入与 Android BigDecimal(HALF_EVEN) 一致', () => {
  // 与 android ContractTest.ratioPercentUsesDecimalShiftNotFloat 同组用例
  assert.equal(lib.pct('0.05'), '+5.00%');
  assert.equal(lib.pct('-0.1'), '-10.00%');
  assert.equal(lib.pct('0.000149'), '+0.01%');
  assert.equal(lib.pct('1.234567'), '+123.46%'); // review 实测缺陷回归（旧实现截断为 .45）
  assert.equal(lib.pct('0.00005'), '+0.00%');    // 恰半 → 向偶（0 偶保持）
  assert.equal(lib.pct('0.00015'), '+0.02%');    // 恰半 → 向偶（1 奇进位）
  assert.equal(lib.pct('0.99995'), '+100.00%');  // 进位跨整数位
  assert.equal(lib.pct(null), '—');
});

test('负数舍零符号归正：与 Android signum()==0 约定一致（review a8600d8 finding 3）', () => {
  assert.equal(lib.pct('-0.000049'), '+0.00%'); // 舍入后全零 → "+"
  assert.equal(lib.pct('-0.00005'), '+0.00%');  // 恰半向偶归零 → "+"（旧实现为 "-0.00%"）
  assert.equal(lib.pct('-0.000051'), '-0.01%'); // 舍入后非零 → 保留负号
  assert.equal(lib.pct('-0.00015'), '-0.02%');  // 恰半向偶（1 奇进位）→ 负号保留
});

test('信封不变量：非法/缺失结构必须报错，绝不伪造空仓/live', () => {
  assert.notEqual(lib.validateEnvelope(null), null);
  assert.notEqual(lib.validateEnvelope({}), null);
  assert.notEqual(lib.validateEnvelope([]), null);

  let env = clone(); delete env.items;                 // items 缺失 ≠ 空仓
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); env.items = [];                       // 显式空数组 = 合法空仓
  assert.equal(lib.validateEnvelope(env), null);

  env = clone(); env.source = 'live';                  // stale=true 矛盾
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); env.source = 'cache';
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); delete env.retrieved_at;
  assert.notEqual(lib.validateEnvelope(env), null);
});

test('身份字段必备：缺失/空 account_id 与 trd_env 必须被拒绝（finding 1/2）', () => {
  let env = clone(); delete env.account_id;
  assert.equal(lib.validateEnvelope(env), 'account_id missing');
  env = clone(); env.account_id = '';
  assert.equal(lib.validateEnvelope(env), 'account_id missing');
  env = clone(); delete env.trd_env;
  assert.equal(lib.validateEnvelope(env), 'trd_env missing');
  env = clone(); env.trd_env = '';
  assert.equal(lib.validateEnvelope(env), 'trd_env missing');
});

test('条目必备字段：缺失/错误类型必须被拒绝（finding 1）', () => {
  let env = clone(); delete env.items[0].market;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); delete env.items[0].currency;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); delete env.items[0].name;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); env.items[0].qty = 5; // number 而非字符串
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); env.items[0].side = 'BOTH';
  assert.notEqual(lib.validateEnvelope(env), null);

  // 可空必备字段：缺失 ≠ 显式 null（undefined 不得蒙混过关）
  env = clone(); delete env.items[0].pl_value;
  assert.equal(lib.validateEnvelope(env), 'pl_value must be a decimal string or null');
  env = clone(); env.items[0].pl_value = 10; // number：review 实测会在渲染期炸
  assert.equal(lib.validateEnvelope(env), 'pl_value must be a decimal string or null');
  env = clone(); env.items[1].pl_value = null; // 显式 null 合法
  assert.equal(lib.validateEnvelope(env), null);
  env = clone(); delete env.items[0].cost_price;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); delete env.items[0].pl_ratio;
  assert.notEqual(lib.validateEnvelope(env), null);
});

test('报价时间字段组合校验（finding 1）', () => {
  let env = clone(); delete env.items[0].quote_as_of;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); delete env.items[0].quote_time_source;
  assert.notEqual(lib.validateEnvelope(env), null);
  env = clone(); env.items[0].quote_time_source = 'guess';
  assert.notEqual(lib.validateEnvelope(env), null);
  // unknown 来源却带时间：矛盾
  env = clone(); env.items[1].quote_as_of = '2026-09-01T14:30:00Z';
  assert.notEqual(lib.validateEnvelope(env), null);
  // broker 来源却无时间：矛盾
  env = clone(); env.items[0].quote_as_of = null;
  assert.notEqual(lib.validateEnvelope(env), null);
});

test('buildPositionsView：先构建后提交——非法数据在时间戳推进前抛异常', () => {
  // 合法信封：产出完整视图与身份行
  const view = lib.buildPositionsView(fixture, tStub);
  assert.ok(view.rows.includes('US.AAPL'));
  assert.equal(view.stale, true);
  assert.equal(view.identity, 'Paper account 26000000 · SIMULATE');
  assert.equal(view.empty, false);

  // 空仓：合法且 empty=true，身份行仍在
  const flat = clone(); flat.items = [];
  const flatView = lib.buildPositionsView(flat, tStub);
  assert.equal(flatView.empty, true);
  assert.ok(flatView.identity.includes('26000000'));

  // 非法数据（number pl_value / 缺 account_id）：构建阶段即抛——
  // 调用方在此之后才推进 lastPositionsOkAt，时间戳不可能被污染
  const badPl = clone(); badPl.items[0].pl_value = 10;
  assert.throws(() => lib.buildPositionsView(badPl, tStub), /pl_value/);
  const noAcc = clone(); delete noAcc.account_id;
  assert.throws(() => lib.buildPositionsView(noAcc, tStub), /account_id/);
});

test('HTML 转义防注入（含身份行）', () => {
  assert.equal(lib.esc('<b>&"\'x'), '&lt;b&gt;&amp;&quot;&#39;x');
  const env = clone(); env.account_id = '<img>';
  const view = lib.buildPositionsView(env, tStub);
  assert.ok(!view.identity.includes('<img>'));
});

test('U2 & U3：Web 鉴权失效（401 / 清空或更换 Token / 跨越 401 的慢响应）立即清空全部私密 DOM，并透传服务端预测筛选参数', async () => {
  const scriptBody = html
    .match(/<script>([\s\S]*?)<\/script>/)[1]
    .replace(/applyI18n\(\);\s*refresh\(\);\s*loadRealResearch\(\);\s*loadAuditPanel\(\);\s*setInterval\(refresh, 10000\);\s*$/, '');
  const nodes = new Map();
  const node = id => {
    if (!nodes.has(id)) nodes.set(id, { value: '', innerHTML: '', textContent: '', className: '', style: {} });
    return nodes.get(id);
  };
  const local = new Map([['sm_token', 'tok-valid']]);
  let mode = 'ok';
  let slowReportResolve = null;
  const seenUrls = [];

  const ctx = vm.createContext({
    document: { documentElement: { lang: 'zh' }, getElementById: node, querySelectorAll: () => [] },
    localStorage: { getItem: k => local.get(k) || '', setItem: (k, v) => local.set(k, v) },
    fetch: async url => {
      seenUrls.push(url);
      if (url === '/healthz') {
        return { ok: true, status: 200, json: async () => ({ ok: true, opend_connected: true }) };
      }
      if (url.includes('/api/v1/analysis/reports/slow-rep')) {
        await new Promise(r => { slowReportResolve = r; });
        return {
          ok: true,
          status: 200,
          json: async () => ({ task: { id: 'slow-rep', code: 'US.PORTFOLIO' }, report: { summary: 'PRIVATE REPORT', detail: 'SECRET' } }),
        };
      }
      if (mode === '401') {
        return { ok: false, status: 401, json: async () => ({ error: 'unauthorized' }) };
      }
      if (url.includes('/api/v1/research/context')) {
        return { ok: true, status: 200, json: async () => ({ trd_env: 'REAL', acc_type: 'MARGIN', funds: { total_assets: '50000', market_val: '40000', cash: '10000', currency: 'USD' }, items: [{ code: 'US.FAKE', name: 'Fake', qty: '10', cost_price: '100', current_price: '120', market_value: '1200', pl_value: '200', pl_ratio: '0.2' }] }) };
      }
      if (url.includes('/api/v1/positions')) {
        return { ok: true, status: 200, json: async () => clone() };
      }
      if (url.includes('/api/v1/rules')) {
        return { ok: true, status: 200, json: async () => [{ id: 'r1', code: 'US.FAKE', direction: 'below', price: '95', note: 'PRIVATE NOTE', triggered: false }] };
      }
      if (url.includes('/api/v1/trigger-events')) {
        return { ok: true, status: 200, json: async () => ({ pending: 1, sending: 0, blocked: 1, items: [{ id: 'ev1', code: 'US.FAKE', status: 'BLOCKED', attempt: 4 }] }) };
      }
      if (url.includes('/api/v1/analysis/tasks')) {
        return { ok: true, status: 200, json: async () => ({ executor_enabled: true, executor_state: { daily_claims_used: 1, daily_claims_limit: 10 }, items: [{ id: 't1', kind: 'daily_baseline', code: 'US.PORTFOLIO', status: 'completed', attempt: 1, max_attempts: 3 }] }) };
      }
      if (url.includes('/api/v1/research/theses')) {
        return { ok: true, status: 200, json: async () => ({ items: [{ code: 'US.FAKE', status: 'active', thesis_summary: 'SYNTHETIC PRIVATE THESIS', bear_premortem: 'bear', invalidation_condition: 'inv' }] }) };
      }
      if (url.includes('/api/v1/research/forecasts')) {
        return { ok: true, status: 200, json: async () => ({ items: [{ forecast: { code: 'US.FAKE', horizon_trading_days: 63, start_trading_date: '2026-09-01', due_trading_date: '2026-12-01', forecast_status: 'settled', prob_outperform_spy: '0.62', prob_basis: 'llm' }, evaluation: { outcome: 1, excess_return_vs_spy: '4.5', brier_score: '0.1444' } }] }) };
      }
      return { ok: true, status: 200, json: async () => ({ items: [], cohorts: [] }) };
    },
    console,
    setInterval: () => {},
  });

  vm.runInContext(scriptBody, ctx);
  await vm.runInContext('Promise.all([refresh(), loadRealResearch(), loadAuditPanel()])', ctx);
  assert.match(node('real-body').innerHTML, /US\.FAKE/);
  assert.match(node('positions-body').innerHTML, /US\.AAPL/);
  assert.match(node('rules-body').innerHTML, /PRIVATE NOTE/);
  assert.match(node('theses-body').innerHTML, /SYNTHETIC PRIVATE THESIS/);

  // 发起慢速报告请求后遭遇 401：所有私密 DOM 立即清空，且慢速报告返回后被丢弃
  const pendingReport = vm.runInContext("viewReport('slow-rep')", ctx);
  mode = '401';
  await vm.runInContext('loadAuditPanel()', ctx);
  assert.equal(node('real-body').innerHTML, '');
  assert.equal(node('positions-body').innerHTML, '');
  assert.equal(node('rules-body').innerHTML, '');
  assert.equal(node('trigger-outbox-body').innerHTML, '');
  assert.equal(node('tasks-body').innerHTML, '');
  assert.equal(node('theses-body').innerHTML, '');
  assert.equal(node('forecasts-body').innerHTML, '');

  slowReportResolve();
  await pendingReport;
  assert.doesNotMatch(node('report-view').innerHTML, /PRIVATE REPORT/);

  // 恢复 200 后测试 U3 服务端筛选参数透传，随后清空 Token 验证无残留
  mode = 'ok';
  node('fc-status-filter').value = 'settled';
  node('fc-code-filter').value = 'us.fake';
  await vm.runInContext('loadAuditPanel()', ctx);
  assert.ok(seenUrls.some(u => u.includes('/api/v1/research/forecasts?limit=200&status=settled&code=US.FAKE')));
  assert.match(node('forecasts-body').innerHTML, /63D/);

  local.set('sm_token', '');
  await vm.runInContext('loadAuditPanel()', ctx);
  assert.equal(node('theses-body').innerHTML, '');
  assert.equal(node('forecasts-body').innerHTML, '');

  // U2 v2（3bfb395）：positions 503 写入候选账户 ID 横幅后，任意其他接口返回 401 必须一并擦除横幅中的候选账户 ID
  local.set('sm_token', 'tok-valid');
  mode = 'degraded-pos';
  const origFetch = ctx.fetch;
  ctx.fetch = async url => {
    if (mode === 'degraded-pos' && url.includes('/api/v1/positions')) {
      return {
        ok: false,
        status: 503,
        json: async () => ({
          error_code: 'account_selection_required',
          candidates: [{ account_id: 'SYNTHETIC-CANDIDATE-ACC', acc_type: 'MARGIN', sim_acc_type: 'STOCK' }],
        }),
      };
    }
    if (mode === 'order-race' && url.includes('/api/v1/research/forecasts')) {
      const st = new URL(url, 'http://synthetic').searchParams.get('status');
      if (st === 'open') {
        await new Promise(r => { slowReportResolve = r; });
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          items: [{ forecast: { code: st === 'open' ? 'US.OLD' : 'US.NEW', horizon_trading_days: 21, forecast_status: st } }],
        }),
      };
    }
    return origFetch(url);
  };
  await vm.runInContext('refresh()', ctx);
  assert.match(node('positions-banner').textContent, /SYNTHETIC-CANDIDATE-ACC/);
  mode = '401';
  await vm.runInContext('loadAuditPanel()', ctx);
  assert.equal(node('positions-banner').textContent, '');
  assert.equal(node('positions-banner').style.display, 'none');

  // U3-Web v2（3bfb395）：同一 Token 下先发慢 open 查询再发快 settled/US.NEW 查询，迟到的旧响应绝不可覆盖新筛选结果
  mode = 'order-race';
  node('fc-status-filter').value = 'open';
  node('fc-code-filter').value = '';
  const staleOpenReq = vm.runInContext('loadAuditPanel()', ctx);
  node('fc-status-filter').value = 'settled';
  node('fc-code-filter').value = 'US.NEW';
  await vm.runInContext('loadAuditPanel()', ctx);
  assert.match(node('forecasts-body').innerHTML, /US\.NEW/);
  slowReportResolve();
  await staleOpenReq;
  assert.match(node('forecasts-body').innerHTML, /US\.NEW/);
  assert.doesNotMatch(node('forecasts-body').innerHTML, /US\.OLD/);
});

test('M5 Signals/Rationale + W1 reportQueryGen 500 错误栅栏 + I18N 双语键严格对齐', async () => {
  const scriptBody = html
    .match(/<script>([\s\S]*?)<\/script>/)[1]
    .replace(/applyI18n\(\);\s*refresh\(\);\s*loadRealResearch\(\);\s*loadAuditPanel\(\);\s*setInterval\(refresh, 10000\);\s*$/, '');
  const nodes = new Map();
  const node = id => {
    if (!nodes.has(id)) nodes.set(id, { value: '', innerHTML: '', textContent: '', className: '', style: {} });
    return nodes.get(id);
  };
  const local = new Map([['sm_token', 'tok-valid']]);
  let releaseOld500 = null;
  let force401 = false;

  const ctx = vm.createContext({
    document: { documentElement: { lang: 'zh' }, getElementById: node, querySelectorAll: () => [] },
    localStorage: { getItem: k => local.get(k) || '', setItem: (k, v) => local.set(k, v) },
    fetch: async url => {
      if (force401) {
        return { ok: false, status: 401, json: async () => ({ error: 'unauthorized' }) };
      }
      if (url.includes('/api/v1/analysis/reports/old-500')) {
        await new Promise(r => { releaseOld500 = r; });
        return { ok: false, status: 500, json: async () => ({ error: 'STALE 500 ERROR' }) };
      }
      if (url.includes('/api/v1/analysis/reports/new-v3')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            task: { id: 'new-v3', code: 'US.PORTFOLIO' },
            report: { summary: 'FRESH V3 REPORT', detail: 'V3 DETAIL', stance: 'bullish', sources: [{ name: 'sec' }], invalidation: 'SPY<580' },
            report_v3: {
              watchlist_signals: [{
                code: 'US.AAPL', rating: 'STRONG_BUY',
                fundamental_rationale: 'Verified Economic FCF',
                invalidation_condition: 'Close < 210',
              }],
            },
          }),
        };
      }
      if (url.includes('/api/v1/watchlist')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            prob_basis: 'llm_subjective_uncalibrated',
            items: [
              {
                code: 'US.AAPL', market: 'US', name: 'Apple', market_support_status: 'supported',
                is_held: true, nav_weight_pct: '25.4', cur_price: '225.50', rating: 'STRONG_BUY',
                prob_outperform_21d: '0.70', prob_outperform_5d: '0.60', prob_basis: 'llm_subjective_uncalibrated',
                safety_status: 'verified_clear', safety_flags: [],
                flow_state: 'ACCUMULATION', flow_source_kind: 'opend_rth_size_tiers',
                trading_date: '2026-12-08', panic_rebound_status: 'CONFIRMED_REBOUND_SETUP',
                fundamental_rationale: 'FCF strong', flow_volume_evidence: 'RTH inflow',
                safety_and_crowding_note: 'Clear', counter_case: 'Tariff', invalidation_condition: 'Close < 210.50',
              },
              {
                code: 'SG.D05', market: 'SG', name: 'DBS', market_support_status: 'unsupported_by_opend',
                rating: 'ABSTAIN', prob_outperform_21d: null, safety_status: 'coverage_unknown',
                flow_state: 'UNAVAILABLE', flow_source_kind: 'none', panic_rebound_status: 'UNVERIFIED_COVERAGE',
                fundamental_rationale: 'SG unsupported', flow_volume_evidence: 'None',
                safety_and_crowding_note: 'Unknown', counter_case: 'FX', invalidation_condition: 'Manual SGX',
              },
            ],
          }),
        };
      }
      return { ok: true, status: 200, json: async () => ({ items: [] }) };
    },
    console,
    setInterval: () => {},
  });

  vm.runInContext(scriptBody, ctx);

  // 1. 双语键严格对称性检查（zh 与 en 键集合 100% 一致）
  const zhKeys = vm.runInContext('Object.keys(I18N.zh).sort().join(",")', ctx);
  const enKeys = vm.runInContext('Object.keys(I18N.en).sort().join(",")', ctx);
  assert.equal(zhKeys, enKeys, 'I18N.zh 与 I18N.en 键集合必须完全对称');

  // 2. M5 预测表与理由表渲染 + 一键预填规则表单
  await vm.runInContext('loadWatchlistPanel()', ctx);
  assert.match(node('signals-body').innerHTML, /US\.AAPL/);
  assert.match(node('signals-body').innerHTML, /70\.00%/);
  assert.match(node('signals-body').innerHTML, /SG\.D05/);
  assert.match(node('why-body').innerHTML, /RTH_COMPLETED/);
  vm.runInContext("prefillRuleFromSignal('US.AAPL','225.50','Price%20%3C%20210.50')", ctx);
  assert.equal(node('r-code').value, 'US.AAPL');
  assert.equal(node('r-price').value, '210.50');
  assert.match(node('r-note').value, /210\.50/);

  // 3. W1 闭环：先发慢速 old-500，再发快速 new-v3；迟到的 old-500 错误绝不得覆盖已渲染的 new-v3 报告！
  const stale500 = vm.runInContext("viewReport('old-500')", ctx);
  await vm.runInContext("viewReport('new-v3')", ctx);
  assert.match(node('report-view').innerHTML, /FRESH V3 REPORT/);
  assert.match(node('report-view').innerHTML, /Verified Economic FCF/);
  releaseOld500();
  await stale500;
  assert.match(node('report-view').innerHTML, /FRESH V3 REPORT/);
  assert.doesNotMatch(node('report-view').textContent, /STALE 500 ERROR/);

  // 4. 401 擦除 M5 信号表与理由表 DOM 及规则表单预填草稿（回应 S2 / UI2）
  force401 = true;
  await vm.runInContext('loadWatchlistPanel()', ctx);
  assert.equal(node('signals-body').innerHTML, '');
  assert.equal(node('why-body').innerHTML, '');
  assert.equal(node('r-code').value, '');
  assert.equal(node('r-price').value, '');
  assert.equal(node('r-note').value, '');
});

test('S1/UI1 + S2/UI2 + UI4 + F6/UI3：Web 非受信理由防注入、401 突变栅栏与严格股价提取回归', async () => {
  const scriptBody = html
    .match(/<script>([\s\S]*?)<\/script>/)[1]
    .replace(/applyI18n\(\);\s*refresh\(\);\s*loadRealResearch\(\);\s*loadAuditPanel\(\);\s*setInterval\(refresh, 10000\);\s*$/, '');
  const listeners = new Map();
  const nodes = new Map();
  const node = id => {
    if (!nodes.has(id)) {
      nodes.set(id, {
        value: '',
        innerHTML: '',
        textContent: '',
        className: '',
        style: {},
        focus() {},
        addEventListener(type, fn) {
          listeners.set(id + ':' + type, fn);
        },
      });
    }
    return nodes.get(id);
  };
  const local = new Map([['sm_token', 'tok-valid']]);
  let scriptExecuted = 0;
  let releaseMutation = null;

  const ctx = vm.createContext({
    document: { documentElement: { lang: 'zh' }, getElementById: node, querySelectorAll: () => [] },
    localStorage: { getItem: k => local.get(k) || '', setItem: (k, v) => local.set(k, v) },
    fetch: async url => {
      if (url === '/api/v1/analysis/request') {
        await new Promise(r => { releaseMutation = r; });
        return { ok: true, status: 201, json: async () => ({ id: 'SYNTHETIC_PRIVATE_TASK' }) };
      }
      return { ok: true, status: 200, json: async () => ({ items: [] }) };
    },
    console,
    setInterval: () => {},
    alert: () => { scriptExecuted += 1; },
  });

  vm.runInContext(scriptBody, ctx);

  // 1. S1 / UI1：恶意单引号、双引号、HTML 标签与事件载荷绝不生成任何 onclick/on*= 属性，点击委托按钮零脚本执行
  const adversarialPayloads = [
    "'-alert(1)-'",
    "\" onmouseover=\"alert(1)\" data-x=\"",
    "<script>alert(1)</script> O'Reilly thesis invalid if price < $88.5",
  ];
  vm.runInContext(
    'cachedWatchlistItems = ' + JSON.stringify(adversarialPayloads.map((inv, i) => ({
      code: 'US.SYN' + i,
      market: 'US',
      market_support_status: 'supported',
      rating: 'BUY',
      cur_price: '120.00',
      invalidation_condition: inv,
    }))) + '; renderWatchlistViews();',
    ctx,
  );
  assert.doesNotMatch(node('why-body').innerHTML, /<[^>]*\bon\w+\s*=/i, 'why-body 严禁在任何 HTML 标签上包含内联事件属性');
  assert.doesNotMatch(node('signals-body').innerHTML, /<[^>]*\bon\w+\s*=/i, 'signals-body 严禁在任何 HTML 标签上包含内联事件属性');
  assert.doesNotMatch(node('why-body').innerHTML, /<script>/i, 'script 标签必须被完整转义');

  const clickWhy = listeners.get('why-body:click');
  assert.equal(typeof clickWhy, 'function', 'why-body 必须通过 addEventListener 绑定委托点击');
  clickWhy({
    target: {
      getAttribute: k => (k === 'data-wl-action' ? 'prefill' : (k === 'data-wl-idx' ? '0' : null)),
    },
  });
  assert.equal(scriptExecuted, 0, '非受信理由文本绝不可作为 JS 执行');
  assert.equal(node('r-code').value, 'US.SYN0');
  assert.equal(node('r-price').value, ''); // "'-alert(1)-'" 无合法股价条件，触发价必须留空
  assert.match(node('r-note').value, /'-alert\(1\)-'/);

  // 第 3 条含单引号 O'Reilly + <script> 标签：非白名单句子必须留空触发价且绝不执行脚本
  clickWhy({
    target: {
      getAttribute: k => (k === 'data-wl-action' ? 'prefill' : (k === 'data-wl-idx' ? '2' : null)),
    },
  });
  assert.equal(scriptExecuted, 0);
  assert.equal(node('r-code').value, 'US.SYN2');
  assert.equal(node('r-price').value, '');

  // 2. F6 / UI3：21D 期限与 8-K 表单号、百分比、多阈值歧义一律禁止误提为美元触发价
  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('21D thesis invalid if price falls below $100'))",
    ctx,
  );
  assert.equal(node('r-price').value, '100', '21D 绝不得变为 $21，应提取显式 $100');
  assert.equal(node('r-dir').value, 'below');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('8-K confirms revenue guidance cut'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '8-K 基本面条件无明确股价时必须留空，且不得回退至现价 120');
  assert.match(node('r-note').value, /8-K confirms revenue guidance cut/);

  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('Gross margin falls below 40%'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '百分比利润率绝不得当成股价');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('Price < $90 or price > $135'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '双向多阈值歧义必须留空由用户手填');

  // Codex 12-10 F6 回归：非股价中文主语、千分位逗号规范化与省略主语双比较子句
  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('营收跌破100美元即失效'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '营收等财务指标绝不得误提为股价');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','1200',encodeURIComponent('Price falls below $1,000'))",
    ctx,
  );
  assert.equal(node('r-price').value, '1000', '$1,000 须规范化为 1000，绝不得截断为 1');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYNTH','120',encodeURIComponent('Price < $90 or > $135'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', 'Price < $90 or > $135 省略主语双比较必须拒绝');

  // Codex 12-10 Final F6 回归：收盘条件（Daily close）、复合基本面条件（and earnings...）、其他标的条件（If QQQ...）一律禁止自动填价
  vm.runInContext(
    "prefillRuleFromSignal('US.SYN','120',encodeURIComponent('Daily close falls below $90'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '收盘条件不得转换为盘中现价提醒');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYN','120',encodeURIComponent('Stock price falls below $90 and earnings turn negative'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '复合条件不得删半边自动填单条件价格');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYN','120',encodeURIComponent('If QQQ stock price falls below $390'))",
    ctx,
  );
  assert.equal(node('r-price').value, '', '其他标的/指数阈值不得自动填入当前标的');

  vm.runInContext(
    "prefillRuleFromSignal('US.SYN','120',encodeURIComponent('Stock price falls below $90'))",
    ctx,
  );
  assert.equal(node('r-price').value, '90', '明确单条件盘中现价触发允许提取价格');

  // Codex f9a5d48 & 367dd29 复核回归：收盘从句限定、中英文公司名异标的限定及英文普通词同形代码（COST/LOW/OPEN）一律留空价格
  for (const [code, cond, wantPrice] of [
    ['US.SYN', 'When the market closes, the stock price falls below $90', ''],
    ['US.SYN', 'If Apple stock price falls below $90', ''],
    ['US.SYN', '若苹果股价跌破 $90 即失效', ''],
    ['US.COST', 'If cost price falls below $90', ''],
    ['US.LOW', 'If low price falls below $90', ''],
    ['US.OPEN', 'If open price falls below $90', ''],
    ['US.COST', 'If US.COST price falls below $90', '90'],
    ['US.COST', 'If US.QQQ price falls below $90', ''],
    ['US.COST', '若 US.COST 股价跌破 $90 即失效', '90'],
    ['US.COST', 'Stock price falls below $90', '90'],
  ]) {
    vm.runInContext(
      `prefillRuleFromSignal(${JSON.stringify(code)},'120',${JSON.stringify(encodeURIComponent(cond))})`,
      ctx,
    );
    assert.equal(node('r-price').value, wantPrice, `${code} :: ${cond}`);
  }

  // 双语持仓覆盖提示：翻译常见状态与原因，不向用户文案直接拼接底层机器码
  assert.match(
    vm.runInContext("formatHoldingsCoverageNote({status:'unavailable',reason:'account_selection_required'})", ctx),
    /多个实盘账户/,
  );
  assert.doesNotMatch(
    vm.runInContext("formatHoldingsCoverageNote({status:'unavailable',reason:'account_selection_required'})", ctx),
    /account_selection_required/,
  );

  // 3. S2 / UI2：invalidateWebAuth() 立即清空已预填的规则表单草稿（code / price / note）
  assert.notEqual(node('r-note').value, '');
  vm.runInContext('invalidateWebAuth()', ctx);
  assert.equal(node('r-code').value, '');
  assert.equal(node('r-price').value, '');
  assert.equal(node('r-note').value, '');

  // 4. UI4：在途突变请求（如 createBaselineV3）跨越 401/Token 切换后返回，绝不可重新向 task-msg / wl-msg 写入私密任务 ID
  const pendingMut = vm.runInContext('createBaselineV3()', ctx);
  vm.runInContext('invalidateWebAuth()', ctx);
  releaseMutation();
  await pendingMut;
  assert.equal(node('task-msg').textContent, '');
  assert.equal(node('wl-msg').textContent, '');
});
