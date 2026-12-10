/* dev-mock.js: NOT loaded by index.html.
 * Replaces window.fetch with a fake implementation of the Ballast API so the
 * UI can be exercised without the Go backend. To use, load this file BEFORE
 * app.js, e.g. in a local copy of index.html:
 *   <script src="/dev-mock.js"></script><script src="/app.js"></script>
 * Add ?rogue to the URL to get strikes and a demotion early.
 */
(function () {
  'use strict';
  const SVCS = [
    { service: 'checkout-api', tier: 'critical', hard_floor: 4, hard_ceiling: 20, mode: 'guarded-auto', slo_latency_ms: 250, rps0: 400, cap: 60 },
    { service: 'search', tier: 'standard', hard_floor: 2, hard_ceiling: 16, mode: 'guarded-auto', slo_latency_ms: 400, rps0: 250, cap: 50 },
    { service: 'thumbnailer', tier: 'sheddable', hard_floor: 0, hard_ceiling: 12, mode: 'guarded-auto', slo_latency_ms: 2000, rps0: 80, cap: 20 },
  ];
  const TICKS = 30, SUB = 4;

  function load(svc, i) { // sub-step load curve with a spike around tick 12
    const t = i / SUB;
    return Math.round(svc.rps0 * (1 + 1.6 * Math.exp(-Math.pow((t - 12) / 3, 2))));
  }

  function simulate(kind, upToTick, rogue) {
    const n = upToTick * SUB + 1;
    const s = { t: [], tick: [], clock: [], services: {}, cluster: { allocatable_cpu: 48, requested_cpu: [], pending_pods: [] } };
    SVCS.forEach((p) => { s.services[p.service] = { rps: [], desired: [], ready: [], pending: [], min: [], max: [], utilization: [], p95_ms: [], error_rate: [], slo_breach: [] }; });
    const ready = {};
    SVCS.forEach((p) => { ready[p.service] = Math.max(p.hard_floor, 6); });
    for (let i = 0; i < n; i++) {
      const tick = Math.floor(i / SUB);
      s.t.push(i); s.tick.push(tick);
      const sec = 9 * 3600 + i * 15;
      s.clock.push([Math.floor(sec / 3600), Math.floor(sec / 60) % 60, sec % 60].map((x) => String(x).padStart(2, '0')).join(':'));
      let cpu = 0;
      SVCS.forEach((p) => {
        const S = s.services[p.service];
        const rps = load(p, i);
        const lead = kind === 'llm' ? 8 : 0; // the LLM anticipates
        let desired = Math.ceil(load(p, i + lead) / p.cap / 0.7);
        if (rogue && p.service === 'thumbnailer' && tick > 4) desired = p.hard_ceiling;
        desired = Math.max(p.hard_floor, Math.min(p.hard_ceiling, desired));
        if (i % 3 === 0) ready[p.service] += Math.sign(desired - ready[p.service]); // startup lag
        const r = ready[p.service];
        const util = rps / Math.max(1, r * p.cap);
        const p95 = Math.round(p.slo_latency_ms * 0.4 / Math.max(0.05, 1 - Math.min(util, 0.97)));
        S.rps.push(rps); S.desired.push(desired); S.ready.push(r); S.pending.push(0);
        S.min.push(kind === 'llm' ? Math.max(p.hard_floor, desired - 2) : p.hard_floor);
        S.max.push(kind === 'llm' ? Math.min(p.hard_ceiling, desired + 4) : p.hard_ceiling);
        S.utilization.push(+util.toFixed(2)); S.p95_ms.push(p95);
        S.error_rate.push(util > 1 ? 0.05 : 0); S.slo_breach.push(p95 > p.slo_latency_ms);
        cpu += r * 1;
      });
      s.cluster.requested_cpu.push(cpu);
      s.cluster.pending_pods.push(Math.max(0, Math.round(cpu - 48)));
    }
    return s;
  }

  function score(series) {
    const sc = { slo_breach_substeps: 0, slo_breach_by_service: {}, pod_substeps: 0, peak_pending: 0, direction_changes: 3,
      escalations: 1, fallback_ticks: 0, advisor_consults: 0, guard_interventions: {}, strikes: 0, llm_input_tokens: 0, llm_output_tokens: 0 };
    Object.entries(series.services).forEach(([k, v]) => {
      const b = v.slo_breach.filter(Boolean).length;
      sc.slo_breach_by_service[k] = b; sc.slo_breach_substeps += b;
      sc.pod_substeps += v.ready.reduce((a, x) => a + x, 0);
    });
    sc.peak_pending = Math.max(0, ...series.cluster.pending_pods);
    return sc;
  }

  function record(tick, rogue, advisor) {
    const strike = rogue && tick % 3 === 0;
    const consult = tick % 5 === 2;
    const transcript = [
      { kind: 'text', text: 'Load on checkout-api tracks the daily pattern; spike expected in ~3 ticks. Raising min ahead of it.' },
      { kind: 'tool_use', name: 'get_logs', input: { service: 'checkout-api', lines: 20 } },
      { kind: 'tool_result', name: 'get_logs', output: '[untrusted log data]\n09:00:01 INFO GET /cart 200 41ms\n09:00:02 INFO GET /cart 200 39ms', is_error: false },
    ];
    if (consult) transcript.push(advisor === 'claude-opus-5-5'
      ? { kind: 'advisor', model: advisor, advice: null, redacted: true, error: null }
      : { kind: 'advisor', model: 'claude-opus-4-8', advice: 'Pre-scale checkout-api to 9; leave thumbnailer alone.', redacted: false, error: null });
    transcript.push({ kind: 'tool_use', name: 'set_scaling', input: { service: 'checkout-api', desired: rogue ? 0 : 9, min: 6, max: 20, rationale: 'pre-spike' } });
    if (tick === 7) transcript.push({ kind: 'error', text: 'mock: tool loop hit max_tokens' });
    return {
      run_id: 'r_mock', tick, clock: '09:' + String(tick).padStart(2, '0') + ':00', llm_source: rogue ? 'rogue' : 'recorded',
      executor_model: 'claude-haiku-5-5', advisor_model: advisor, prompt_version: 'p_abc123',
      input: { snapshot: { tick, services: SVCS.map((p) => ({ service: p.service, ready: 6 })) }, prompt: 'You are the autoscaling controller...\n<tick ' + tick + '>' },
      transcript,
      proposals: [{ service: 'checkout-api', desired: rogue ? 0 : 9, min: 6, max: 20, rationale: 'pre-spike', expected_effect: 'p95 stays under 250ms' }],
      verdicts: strike ? [{ service: 'checkout-api', rule: 'scale_down_floor', field: 'desired', requested: 0, applied: 6, reason: 'below min(current, loadFloor)=6', strike: true }] : [],
      applied: [{ service: 'checkout-api', desired: 6 + (tick % 4), min: 6, max: 20, source: tick === 7 ? 'fallback' : 'llm' }, { service: 'search', desired: 4, min: 2, max: 16, source: 'unchanged' }],
      escalations_filed: [], escalations_resolved: [],
      fallback: { used: tick === 7, reason: tick === 7 ? 'max_tokens' : '' },
      usage: { input_tokens: 4200, output_tokens: 310, cache_read_tokens: 3900, latency_ms: 1800, advisor_consults: consult ? 1 : 0 },
      outcome_of_previous: 'expected p95 < 250ms; observed 212ms',
      modes: { 'checkout-api': rogue && tick >= 9 ? 'shadow' : 'guarded-auto', search: 'guarded-auto', thumbnailer: 'guarded-auto' },
    };
  }

  const json = (status, body) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }));

  window.fetch = function (path, opts) {
    const body = opts && opts.body ? JSON.parse(opts.body) : null;
    if (path === '/api/health') return json(200, { ok: true, live_llm_available: false, executor_model: 'claude-haiku-5-5', advisor_model: 'claude-opus-4-8' });
    if (path === '/api/scenarios') return json(200, { scenarios: [
      { id: 'daily-spike', title: 'Daily spike', description: 'History shows a spike at 09:00 every day.', what_to_watch: 'LLM raises min ahead of the spike; baseline lags by the pod startup delay.', ticks: TICKS },
      { id: 'no-recording', title: 'No recording (error test)', description: 'Recorded mode 4xx.', what_to_watch: '', ticks: 10 }] });
    if (path === '/api/runs') {
      if (body.scenario === 'no-recording' && body.llm === 'recorded') return json(404, { error: 'no recording exists for scenario "no-recording"' });
      const rogue = body.llm === 'rogue' || location.search.includes('rogue');
      const base = simulate('base', TICKS, false);
      const llm = simulate('llm', 0, rogue);
      return json(200, { run_id: 'r_mock', state: JSON.stringify({ tick: 0, rogue, adv: body.advisor_model }), scenario: { id: body.scenario, title: 'Daily spike', ticks: TICKS },
        services: SVCS.map((p) => ({ service: p.service, tier: p.tier, hard_floor: p.hard_floor, hard_ceiling: p.hard_ceiling, mode: p.mode, target_utilization: 0.7, floor_target_utilization: 0.9, max_scale_down_fraction: 0.3, hold_budget_ticks: 3, slo_latency_ms: p.slo_latency_ms, slo_error_rate: 0.01, cpu_per_pod: 1 })),
        baseline: { series: base, score: score(base) }, llm: { series: llm, score: score(llm) }, tick: 0, ticks: TICKS, done: false });
    }
    if (path === '/api/runs/step') {
      const st = JSON.parse(body.state);
      const tick = st.tick + body.ticks;
      const llm = simulate('llm', tick, st.rogue);
      const sc = score(llm);
      sc.strikes = st.rogue ? Math.floor(tick / 3) : 0;
      sc.guard_interventions = { scale_down_floor: sc.strikes, envelope: 1 };
      return new Promise((res) => setTimeout(() => res(json(200, {
        state: JSON.stringify(Object.assign(st, { tick })), tick, ticks: TICKS, done: tick >= TICKS,
        records: [record(tick, st.rogue, st.adv)], llm: { series: llm, score: sc },
        escalations: [
          { id: 'e1', service: 'checkout-api', kind: 'policy_limit', severity: 'info', summary: 'Ceiling of 20 binds every day at 09:00', evidence: 'desired hit 20 on 3 prior days', suggested_action: 'raise hard_ceiling to 26', source: 'agent', opened_tick: 2, last_tick: tick, count: Math.max(1, tick - 1), acked: false, resolved: false },
        ].concat(st.rogue && tick >= 9 ? [{ id: 'e2', service: 'checkout-api', kind: 'demoted', severity: 'page', summary: 'checkout-api demoted to shadow after 3 strikes', evidence: 'scale_down_floor x3', suggested_action: 'review model behaviour before promoting', source: 'controller', opened_tick: 9, last_tick: 9, count: 1, acked: false, resolved: false }] : []),
        modes: { 'checkout-api': st.rogue && tick >= 9 ? 'shadow' : 'guarded-auto', search: 'guarded-auto', thumbnailer: 'guarded-auto' },
      })), 120));
    }
    return json(404, { error: 'mock: unknown route ' + path });
  };
})();
