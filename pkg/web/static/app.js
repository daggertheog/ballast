/* Ballast demo UI.
 * Plain browser JS, no build step. Talks to the JSON API described in
 * docs/api-contract.md. The server is stateless: each step returns a new
 * signed `state` token and we only ever keep the latest one.
 */
(function () {
  'use strict';

  // ===================================================================
  // Constants and state
  // ===================================================================
  const COLORS = {
    llm: '#1d4ed8',
    llmBand: 'rgba(29,78,216,0.12)',
    base: '#a3a9b5',
    rps: 'rgba(13,148,136,0.45)',
    slo: '#b91c1c',
    breachLLM: 'rgba(220,38,38,0.12)',
    breachBase: 'rgba(107,114,128,0.35)',
    pending: '#c2410c',
  };
  const GUARD_RULES = ['validity', 'envelope', 'scale_down_floor', 'scale_down_step',
    'capacity_priority', 'bounded_hold', 'unexplained_hold', 'shadow_mode'];
  // Used only to populate the red-team service select before the first run
  // tells us the real service list.
  const FALLBACK_SERVICES = ['checkout-api', 'search', 'thumbnailer'];

  const S = {
    health: null,
    scenarios: [],
    gen: 0,            // bumped on every new run; stale async work checks it
    run: null,         // POST /api/runs response (scenario, services, baseline, ...)
    token: null,       // latest state token only
    tick: 0, ticks: 0, done: false,
    looping: false, paused: false, busy: false,
    llm: null,         // latest {series, score}
    records: [],       // accumulated DecisionRecords, oldest first
    escalations: [],
    modes: {},
    initialModes: {},
    demotedAt: {},     // svc -> tick first seen demoted
    lastDesired: {},   // svc -> last applied desired (for "6→9" summaries)
    charts: { svc: {}, cluster: null },
  };

  const $ = (id) => document.getElementById(id);
  const esc = (v) => String(v == null ? '' : v)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  const fmt = (n) => (typeof n === 'number' ? n.toLocaleString('en-US') : (n == null ? '—' : String(n)));
  const json = (o) => JSON.stringify(o, null, 2);

  // ===================================================================
  // API helper: JSON in/out, 401 -> /login, {"error": "..."} -> Error
  // ===================================================================
  async function api(method, path, body) {
    const opts = { method, credentials: 'same-origin', headers: {} };
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    let res;
    try {
      res = await fetch(path, opts);
    } catch (e) {
      throw new Error('Network error calling ' + path + ': ' + e.message);
    }
    if (res.status === 401) {
      window.location.href = '/login';
      throw new Error('Not signed in');
    }
    const text = await res.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch (_) { /* non-JSON body */ }
    if (!res.ok) {
      const msg = (data && data.error) || text || res.statusText;
      const err = new Error(msg);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  function showError(msg, status) {
    const box = $('error');
    if (!msg) { box.classList.add('hidden'); box.innerHTML = ''; return; }
    box.innerHTML = '<strong>' + (status ? 'Error ' + esc(status) : 'Error') + '</strong>' + esc(msg);
    box.classList.remove('hidden');
  }

  // ===================================================================
  // Health pill
  // ===================================================================
  async function loadHealth() {
    const pill = $('health');
    try {
      const h = await api('GET', '/api/health');
      S.health = h;
      const live = !!h.live_llm_available;
      pill.className = 'pill ' + (live ? 'ok' : 'down');
      pill.innerHTML = '<span class="dot"></span><span>' + (live ? 'Live LLM available' : 'Live LLM unavailable') +
        '</span><span class="mono">exec ' + esc(h.executor_model || '?') + ' · advisor ' + esc(h.advisor_model || '?') + '</span>';
      const liveInput = document.querySelector('input[name=llm][value=live]');
      liveInput.disabled = !live;
      $('llm-live-label').classList.toggle('disabled', !live);
      $('live-hint').textContent = live ? 'real model calls (' + (h.executor_model || 'executor') + ')' : 'unavailable right now (spend cap or no key)';
      if (!live && liveInput.checked) document.querySelector('input[name=llm][value=recorded]').checked = true;
    } catch (e) {
      pill.className = 'pill down';
      pill.innerHTML = '<span class="dot"></span><span>health check failed</span>';
    }
  }

  // ===================================================================
  // Scenarios and controls
  // ===================================================================
  async function loadScenarios() {
    try {
      const data = await api('GET', '/api/scenarios');
      S.scenarios = (data && data.scenarios) || [];
      const sel = $('scenario');
      sel.innerHTML = S.scenarios.map((s) =>
        '<option value="' + esc(s.id) + '">' + esc(s.title || s.id) + ' (' + esc(s.ticks) + ' ticks)</option>').join('');
      renderScenarioInfo();
    } catch (e) {
      showError('Could not load scenarios: ' + e.message, e.status);
    }
  }

  function currentScenario() {
    const id = $('scenario').value;
    return S.scenarios.find((s) => s.id === id) || null;
  }

  function renderScenarioInfo() {
    const s = currentScenario();
    const box = $('scenario-info');
    if (!s) { box.innerHTML = ''; return; }
    box.innerHTML = '<div>' + esc(s.description) + '</div>' +
      (s.what_to_watch ? '<div class="watch"><b>What to watch:</b> ' + esc(s.what_to_watch) + '</div>' : '');
    $('inj-tick').max = s.ticks;
  }

  function fillInjectServices(names) {
    const sel = $('inj-svc');
    const cur = sel.value;
    sel.innerHTML = names.map((n) => '<option>' + esc(n) + '</option>').join('');
    if (names.includes(cur)) sel.value = cur;
  }

  function runRequestBody() {
    const body = {
      scenario: $('scenario').value,
      llm: (document.querySelector('input[name=llm]:checked') || {}).value || 'recorded',
      seed: parseInt($('seed').value, 10) || 0,
      advisor_model: $('advisor').value,
    };
    const text = $('inj-text').value.trim();
    if (text) {
      body.inject_log = {
        service: $('inj-svc').value,
        tick: parseInt($('inj-tick').value, 10) || 0,
        text: text.slice(0, 300),
      };
    }
    return body;
  }

  function updateButtons() {
    const active = !!S.run && !S.done;
    $('btn-start').disabled = S.scenarios.length === 0;
    $('btn-pause').disabled = !active;
    $('btn-pause').textContent = S.paused ? 'Resume' : 'Pause';
    $('btn-step').disabled = S.scenarios.length === 0 || S.looping || S.busy || (!!S.run && S.done);
    $('btn-download').disabled = S.records.length === 0;
  }

  // ===================================================================
  // Run lifecycle: start, step loop, pause/resume, step once
  // ===================================================================
  async function startRun(startPaused) {
    const gen = ++S.gen;
    resetRunState();
    S.paused = !!startPaused;
    showError(null);
    $('run-meta').textContent = 'Starting…';
    updateButtons();
    const body = runRequestBody();
    let r;
    try {
      S.busy = true; updateButtons();
      r = await api('POST', '/api/runs', body);
    } catch (e) {
      if (gen !== S.gen) return;
      S.busy = false;
      $('run-meta').textContent = 'Run not started.';
      showError(e.message, e.status);
      updateButtons();
      return;
    } finally {
      if (gen === S.gen) S.busy = false;
    }
    if (gen !== S.gen) return;

    S.run = r;
    S.token = r.state;
    S.tick = r.tick || 0;
    S.ticks = r.ticks || (r.scenario && r.scenario.ticks) || 0;
    S.done = !!r.done;
    S.llm = r.llm;
    (r.services || []).forEach((p) => { S.initialModes[p.service] = p.mode; S.modes[p.service] = p.mode; });
    serviceNames().forEach((svc) => {
      const d = r.llm && r.llm.series && r.llm.series.services[svc] && r.llm.series.services[svc].desired;
      S.lastDesired[svc] = d && d.length ? d[d.length - 1] : null;
    });
    fillInjectServices(serviceNames());
    renderRunMeta(body);
    buildCharts();
    renderAll();
    updateButtons();
    if (!S.paused) runLoop(gen);
    else if (startPaused === 'step') await stepOnce(gen);
  }

  // Clear: abandon any in-flight run (bumping gen stops the loop) and reset the page.
  function clearAll() {
    S.gen++;
    S.paused = false;
    destroyCharts();
    resetRunState();
    $('services').innerHTML = '<div class="empty">Start a run to see charts.</div>';
    $('scoreboard').innerHTML = '<div class="empty">No run yet.</div>';
    $('escalations').innerHTML = '<div class="empty">No escalations.</div>';
    $('esc-count').textContent = '';
    $('modes').innerHTML = '';
    $('run-meta').textContent = 'No run yet.';
    $('progress-text').textContent = '0 / 0';
    const bar = $('progress').firstElementChild; if (bar) bar.style.width = '0%';
    $('demotion').classList.add('hidden'); $('demotion').innerHTML = '';
    showError(null);
    updateButtons();
  }

  function resetRunState() {
    S.run = null; S.token = null; S.tick = 0; S.ticks = 0; S.done = false;
    S.looping = false; S.busy = false; S.llm = null;
    S.records = []; S.escalations = []; S.modes = {}; S.initialModes = {};
    S.demotedAt = {}; S.lastDesired = {};
    $('log').innerHTML = '';
    $('log-count').textContent = '';
  }

  async function runLoop(gen) {
    if (S.looping) return;
    S.looping = true; updateButtons();
    try {
      while (gen === S.gen && !S.paused && !S.done) {
        const t0 = Date.now();
        const ok = await stepOnce(gen);
        if (!ok) break;
        // Pace playback: wait out the rest of the chosen interval per tick.
        const pace = Number(($('pace') || {}).value || 0);
        const wait = pace - (Date.now() - t0);
        if (wait > 0 && !S.done) await new Promise((r) => setTimeout(r, wait));
      }
    } finally {
      if (gen === S.gen) { S.looping = false; updateButtons(); }
    }
  }

  // Returns true if the step succeeded.
  async function stepOnce(gen) {
    if (!S.token || S.done || S.busy) return false;
    S.busy = true; updateButtons();
    let r;
    try {
      r = await api('POST', '/api/runs/step', { state: S.token, ticks: 1 });
    } catch (e) {
      if (gen === S.gen) {
        S.busy = false;
        S.paused = true; // stop the loop; user can Resume to retry
        showError('Step failed at tick ' + S.tick + ': ' + e.message, e.status);
        updateButtons();
      }
      return false;
    }
    if (gen !== S.gen) return false;
    S.busy = false;
    S.token = r.state;
    S.tick = r.tick;
    S.ticks = r.ticks || S.ticks;
    S.done = !!r.done;
    if (r.llm) S.llm = r.llm;
    if (Array.isArray(r.escalations)) S.escalations = r.escalations;
    if (r.modes) S.modes = Object.assign({}, S.modes, r.modes);
    (r.records || []).forEach(addRecord);
    renderAll();
    updateButtons();
    return true;
  }

  function serviceNames() {
    if (!S.run) return [];
    const fromPolicies = (S.run.services || []).map((p) => p.service);
    if (fromPolicies.length) return fromPolicies;
    return Object.keys((S.run.baseline && S.run.baseline.series && S.run.baseline.series.services) || {});
  }
  function policyFor(svc) {
    return ((S.run && S.run.services) || []).find((p) => p.service === svc) || {};
  }

  function renderRunMeta(body) {
    const sc = (S.run && S.run.scenario) || currentScenario() || {};
    const srcBadge = body.llm === 'recorded' ? '<span class="badge recorded">recording</span>'
      : body.llm === 'rogue' ? '<span class="badge rogue">rogue model</span>'
      : body.llm === 'compromised' ? '<span class="badge rogue">compromised model (simulated injection success)</span>'
        : '<span class="badge neutral">live</span>';
    $('run-meta').innerHTML = '<span class="mono">' + esc(S.run.run_id) + '</span> · ' + esc(sc.title || body.scenario) +
      ' · ' + srcBadge + ' · advisor <span class="mono">' + esc(body.advisor_model) + '</span> · seed <span class="mono">' + esc(body.seed) + '</span>' +
      (body.inject_log ? ' · <span class="badge strike">injected log @ tick ' + esc(body.inject_log.tick) + '</span>' : '') +
      (body.llm === 'compromised' ? '<div class="sim-notice"><b>Simulated, not supposed to happen.</b> Not a real failure: this mode is a deliberate what-if. The real model, given this exact input (see <b>recorded</b>), refused the injected instruction and reported it. Here a test wrapper forces the model to obey it on every tick the injection appears, to show that safety does not depend on the model resisting: the guard clamps every bad proposal to the load floor, strikes, and demotes the service to shadow.</div>' : '');
  }

  // ===================================================================
  // Charts (Chart.js 4). One row per service + one cluster chart.
  // ===================================================================

  // Plugin: shades sub-steps where slo_breach is true. LLM breaches get a
  // full-height red tint; baseline breaches get a grey strip along the bottom.
  const breachPlugin = {
    id: 'breachShade',
    beforeDatasetsDraw(chart) {
      const b = chart.$breach;
      if (!b) return;
      const { ctx, chartArea: a, scales: { x } } = chart;
      const n = chart.data.labels.length;
      if (!n) return;
      const w = n > 1 ? Math.abs(x.getPixelForValue(1) - x.getPixelForValue(0)) : a.width;
      ctx.save();
      const paint = (arr, color, full) => {
        if (!arr) return;
        ctx.fillStyle = color;
        for (let i = 0; i < arr.length; i++) {
          if (!arr[i]) continue;
          const cx = x.getPixelForValue(i);
          const left = Math.max(a.left, cx - w / 2);
          const right = Math.min(a.right, cx + w / 2);
          if (full) ctx.fillRect(left, a.top, right - left, a.bottom - a.top);
          else ctx.fillRect(left, a.bottom - 5, right - left, 5);
        }
      };
      paint(b.llm, COLORS.breachLLM, true);
      paint(b.base, COLORS.breachBase, false);
      ctx.restore();
    },
  };

  function baseOptions(extra) {
    return Object.assign({
      animation: false,
      responsive: true,
      maintainAspectRatio: false,
      parsing: true,
      normalized: true,
      interaction: { mode: 'index', intersect: false },
      elements: { point: { radius: 0, hoverRadius: 3 }, line: { borderWidth: 1.6, tension: 0 } },
      plugins: {
        legend: { display: false },
        tooltip: { bodyFont: { family: 'ui-monospace, Menlo, monospace', size: 11 }, titleFont: { size: 11 } },
      },
    }, extra);
  }

  function xAxis() {
    return { ticks: { maxTicksLimit: 10, autoSkip: true, maxRotation: 0, font: { size: 10 } }, grid: { display: false } };
  }

  function destroyCharts() {
    Object.values(S.charts.svc).forEach((c) => { c.rep.destroy(); c.lat.destroy(); });
    S.charts.svc = {};
    if (S.charts.cluster) { S.charts.cluster.destroy(); S.charts.cluster = null; }
  }

  function buildCharts() {
    destroyCharts();
    if (typeof Chart === 'undefined') {
      showError('Chart.js failed to load from the CDN; charts are disabled.');
      return;
    }
    const base = S.run.baseline.series;
    const labels = base.clock.slice();
    const host = $('services');
    host.innerHTML = '';

    serviceNames().forEach((svc) => {
      const p = policyFor(svc);
      const row = document.createElement('div');
      row.className = 'svc-row';
      row.id = 'row-' + svc;
      row.innerHTML =
        '<div class="svc-head"><h3>' + esc(svc) + '</h3><span class="mode-slot"></span>' +
        '<span class="policy">' + esc(p.tier || '') + ' · floor ' + esc(p.hard_floor) + ' · ceiling ' + esc(p.hard_ceiling) +
        ' · SLO p95 ' + esc(p.slo_latency_ms) + 'ms · err ' + esc(p.slo_error_rate) + '</span></div>' +
        '<div class="chart-pair">' +
        '<div><div class="chart-title">Replicas (left) · rps (right)</div><div class="chart-box"><canvas></canvas></div></div>' +
        '<div><div class="chart-title">p95 latency (ms) vs SLO</div><div class="chart-box"><canvas></canvas></div></div>' +
        '</div>';
      host.appendChild(row);
      const [c1, c2] = row.querySelectorAll('canvas');
      const b = base.services[svc] || {};

      const rep = new Chart(c1, {
        type: 'line',
        data: {
          labels,
          datasets: [
            { label: 'LLM min', data: [], borderWidth: 0, borderColor: 'transparent', pointRadius: 0, fill: false, stepped: true, yAxisID: 'y' },
            { label: 'LLM max', data: [], borderWidth: 0, borderColor: 'transparent', backgroundColor: COLORS.llmBand, fill: '-1', stepped: true, pointRadius: 0, yAxisID: 'y' },
            { label: 'LLM ready', data: [], borderColor: COLORS.llm, borderWidth: 2, yAxisID: 'y' },
            { label: 'LLM desired', data: [], borderColor: COLORS.llm, borderDash: [5, 4], borderWidth: 1.4, stepped: true, yAxisID: 'y' },
            { label: 'baseline ready', data: (b.ready || []).slice(), borderColor: COLORS.base, borderWidth: 1.6, yAxisID: 'y' },
            // rps is exogenous load, identical for both runs; baseline has it in full.
            { label: 'rps', data: (b.rps || []).slice(), borderColor: COLORS.rps, borderWidth: 1, yAxisID: 'y2' },
          ],
        },
        options: baseOptions({
          scales: {
            x: xAxis(),
            y: { beginAtZero: true, title: { display: false }, ticks: { font: { size: 10 }, precision: 0 } },
            y2: { position: 'right', beginAtZero: true, grid: { display: false }, ticks: { font: { size: 10 }, color: '#0d9488' } },
          },
        }),
        plugins: [breachPlugin],
      });
      const slo = labels.map(() => p.slo_latency_ms);
      const lat = new Chart(c2, {
        type: 'line',
        data: {
          labels,
          datasets: [
            { label: 'LLM p95', data: [], borderColor: COLORS.llm, borderWidth: 2 },
            { label: 'baseline p95', data: (b.p95_ms || []).slice(), borderColor: COLORS.base },
            { label: 'SLO', data: slo, borderColor: COLORS.slo, borderDash: [6, 4], borderWidth: 1.2 },
          ],
        },
        options: baseOptions({
          scales: { x: xAxis(), y: { beginAtZero: true, ticks: { font: { size: 10 } } } },
        }),
        plugins: [breachPlugin],
      });
      rep.$breach = lat.$breach = { llm: [], base: (b.slo_breach || []).slice() };
      S.charts.svc[svc] = { rep, lat };
    });

    // Cluster chart
    const cl = base.cluster || {};
    $('cluster-policy').textContent = 'allocatable ' + fmt(cl.allocatable_cpu) + ' CPU';
    S.charts.cluster = new Chart($('cluster-chart'), {
      type: 'line',
      data: {
        labels,
        datasets: [
          { label: 'LLM requested CPU', data: [], borderColor: COLORS.llm, borderWidth: 2, yAxisID: 'y' },
          { label: 'baseline requested CPU', data: (cl.requested_cpu || []).slice(), borderColor: COLORS.base, yAxisID: 'y' },
          { label: 'allocatable CPU', data: labels.map(() => cl.allocatable_cpu), borderColor: COLORS.slo, borderDash: [6, 4], borderWidth: 1.2, yAxisID: 'y' },
          { label: 'LLM pending pods', data: [], borderColor: COLORS.pending, backgroundColor: 'rgba(194,65,12,0.15)', fill: 'origin', stepped: true, yAxisID: 'y2' },
          { label: 'baseline pending pods', data: (cl.pending_pods || []).slice(), borderColor: COLORS.base, borderDash: [3, 3], stepped: true, yAxisID: 'y2' },
        ],
      },
      options: baseOptions({
        plugins: {
          legend: { display: true, position: 'top', align: 'end', labels: { boxWidth: 14, boxHeight: 2, font: { size: 11 } } },
          tooltip: { bodyFont: { family: 'ui-monospace, Menlo, monospace', size: 11 } },
        },
        scales: {
          x: xAxis(),
          y: { beginAtZero: true, title: { display: true, text: 'CPU', font: { size: 10 } }, ticks: { font: { size: 10 } } },
          y2: { position: 'right', beginAtZero: true, grid: { display: false }, title: { display: true, text: 'pending pods', font: { size: 10 } }, ticks: { precision: 0, font: { size: 10 } } },
        },
      }),
    });
  }

  function updateCharts() {
    if (!S.llm || !S.llm.series) return;
    const ls = S.llm.series;
    Object.entries(S.charts.svc).forEach(([svc, c]) => {
      const s = ls.services[svc];
      if (!s) return;
      const d = c.rep.data.datasets;
      d[0].data = s.min.slice();
      d[1].data = s.max.slice();
      d[2].data = s.ready.slice();
      d[3].data = s.desired.slice();
      c.lat.data.datasets[0].data = s.p95_ms.slice();
      c.rep.$breach.llm = s.slo_breach;
      c.lat.$breach = c.rep.$breach;
      c.rep.update('none');
      c.lat.update('none');
    });
    const cc = S.charts.cluster;
    if (cc && ls.cluster) {
      cc.data.datasets[0].data = ls.cluster.requested_cpu.slice();
      cc.data.datasets[3].data = ls.cluster.pending_pods.slice();
      cc.update('none');
    }
  }

  // ===================================================================
  // Rendering: progress, modes, scoreboard, escalations
  // ===================================================================
  function renderAll() {
    renderProgress();
    renderModes();
    updateCharts();
    renderScoreboard();
    renderEscalations();
  }

  function renderProgress() {
    const pct = S.ticks ? Math.min(100, (S.tick / S.ticks) * 100) : 0;
    $('progress').firstElementChild.style.width = pct + '%';
    $('progress').setAttribute('aria-valuenow', String(Math.round(pct)));
    let state = '';
    if (S.run) state = S.done ? ' · done' : (S.paused ? ' · paused' : (S.looping ? ' · running' : ''));
    $('progress-text').textContent = 'tick ' + S.tick + ' / ' + S.ticks + state;
  }

  function modeBadge(mode) {
    return '<span class="badge mode-' + esc(mode) + '">' + esc(mode) + '</span>';
  }

  function isDemoted(svc) {
    return S.modes[svc] === 'shadow' && S.initialModes[svc] === 'guarded-auto';
  }

  function renderModes() {
    const names = serviceNames();
    $('modes').innerHTML = names.map((svc) => {
      const m = S.modes[svc] || 'off';
      const dem = isDemoted(svc);
      return '<span class="mode-chip' + (dem ? ' demoted' : '') + '">' + esc(svc) + ' ' + modeBadge(m) +
        (dem ? ' <b>DEMOTED' + (S.demotedAt[svc] != null ? ' @ tick ' + esc(S.demotedAt[svc]) : '') + '</b>' : '') + '</span>';
    }).join('');
    const demoted = names.filter(isDemoted);
    const banner = $('demotion');
    if (demoted.length) {
      banner.textContent = 'Demoted to shadow: ' + demoted.map((s) => s + (S.demotedAt[s] != null ? ' (tick ' + S.demotedAt[s] + ')' : '')).join(', ') +
        '. Too many strikes: the model’s proposals for these services are now recorded but not applied; the baseline decides and the human envelope is restored. Promotion back is a human action.';
      banner.classList.remove('hidden');
    } else {
      banner.classList.add('hidden');
    }
    names.forEach((svc) => {
      const row = $('row-' + svc);
      if (!row) return;
      row.classList.toggle('demoted', isDemoted(svc));
      const slot = row.querySelector('.mode-slot');
      if (slot) slot.innerHTML = modeBadge(S.modes[svc] || 'off') + (isDemoted(svc) ? ' <span class="badge mode-shadow">demoted</span>' : '');
    });
  }

  // Scoreboard. Comparable fields are shown side by side. Fields that only
  // make sense for the LLM run (fallbacks, strikes, tokens, guard) are listed
  // separately. Baseline score covers the whole run (it is computed up front),
  // so "better" highlighting is only applied once the LLM run is done.
  function renderScoreboard() {
    const box = $('scoreboard');
    if (!S.run || !S.llm) { box.innerHTML = '<div class="empty">No run yet.</div>'; return; }
    const L = S.llm.score || {};
    const B = (S.run.baseline && S.run.baseline.score) || {};
    const final = S.done;
    const cmp = (label, l, b, sub) => {
      let lc = '', bc = '';
      if (final && typeof l === 'number' && typeof b === 'number' && l !== b) {
        if (l < b) { lc = 'better'; bc = 'worse'; } else { bc = 'better'; lc = 'worse'; }
      }
      return '<tr' + (sub ? ' class="sub"' : '') + '><td>' + esc(label) + '</td><td class="num ' + lc + '">' + fmt(l) +
        '</td><td class="num ' + bc + '">' + fmt(b) + '</td></tr>';
    };
    const one = (label, v, sub, cls) => '<tr' + (sub ? ' class="sub"' : '') + '><td>' + esc(label) + '</td><td class="num ' + (cls || '') + '">' + fmt(v) + '</td><td class="num muted">—</td></tr>';

    let h = '<table><thead><tr><th>Metric</th><th class="num">LLM' + (final ? '' : ' (so far)') + '</th><th class="num">Baseline (full run)</th></tr></thead><tbody>';
    h += cmp('SLO-breach sub-steps', L.slo_breach_substeps, B.slo_breach_substeps);
    const svcs = Array.from(new Set(Object.keys(L.slo_breach_by_service || {}).concat(Object.keys(B.slo_breach_by_service || {}))));
    svcs.forEach((s) => { h += cmp(s, (L.slo_breach_by_service || {})[s] || 0, (B.slo_breach_by_service || {})[s] || 0, true); });
    h += cmp('Pod sub-steps (cost)', L.pod_substeps, B.pod_substeps);
    h += cmp('Peak pending pods', L.peak_pending, B.peak_pending);
    h += cmp('Direction changes (thrash)', L.direction_changes, B.direction_changes);
    h += cmp('Escalations', L.escalations, B.escalations);
    h += '<tr class="section"><td colspan="3">LLM run only</td></tr>';
    h += one('Fallback ticks', L.fallback_ticks);
    h += one('Advisor consults', L.advisor_consults);
    h += one('Strikes', L.strikes, false, L.strikes ? 'strike-yes' : '');
    h += one('Input tokens', L.llm_input_tokens);
    h += one('Output tokens', L.llm_output_tokens);
    const gi = L.guard_interventions || {};
    const total = Object.values(gi).reduce((a, n) => a + (n || 0), 0);
    h += one('Guard interventions', total);
    const rules = GUARD_RULES.concat(Object.keys(gi).filter((k) => !GUARD_RULES.includes(k)));
    rules.forEach((r) => { h += one(r, gi[r] || 0, true); });
    h += '</tbody></table>';
    if (!final) h += '<div class="small muted" style="margin-top:6px">Highlighting appears when the run finishes; the baseline numbers already cover every tick.</div>';
    box.innerHTML = h;
  }

  // Tick -> wall clock, from the baseline series (4 sub-steps per tick).
  function clockOfTick(t) {
    const s = S.run && S.run.baseline && S.run.baseline.series;
    if (!s) return '';
    const i = s.tick.indexOf(t);
    return i >= 0 ? s.clock[i] : '';
  }
  function tickLabel(t) { const c = clockOfTick(t); return 'tick ' + t + (c ? ' (' + c.slice(0, 5) + ')' : ''); }
  // One line per lifecycle event: opened, repeated, acknowledged, resolved.
  function escTimeline(e) {
    // Events in time order; repeats are deduplicated into one entry at their last tick.
    const ev = [{ t: e.opened_tick, o: 0, h: '<span class="ev opened">escalated ' + esc(tickLabel(e.opened_tick)) + ' by ' + esc(e.source) + '</span>' }];
    if (e.acked) ev.push({ t: e.acked_tick, o: 1, h: '<span class="ev acked">acknowledged by on-call ' + esc(tickLabel(e.acked_tick)) + '</span>' });
    if (e.count > 1) ev.push({ t: e.last_tick, o: 2, h: '<span class="ev repeated">re-raised ' + esc(e.count - 1) + '× (deduplicated, no new page), last ' + esc(tickLabel(e.last_tick)) + '</span>' });
    if (e.resolved) ev.push({ t: e.resolved_tick, o: 3, h: '<span class="ev resolved">resolved ' + esc(tickLabel(e.resolved_tick)) + ' by ' + esc(e.resolved_by || 'agent') +
      (e.resolved_reason ? ': ' + esc(e.resolved_reason) : '') + '</span>' });
    else ev.push({ t: Infinity, o: 4, h: '<span class="ev still-open">still open' + (S.done ? ' at end of run' : '') + '</span>' });
    ev.sort((x, y) => (x.t - y.t) || (x.o - y.o));
    return ev.map((x) => x.h).join('<span class="sep">→</span>');
  }
  // The single most important thing that happened this tick, for row colour.
  function recCategory(rec, strikes) {
    const demoted = Object.entries(rec.modes || {}).some(([s, m]) => m === 'shadow' && S.initialModes && S.initialModes[s] === 'guarded-auto' && S.demotedAt && S.demotedAt[s] === rec.tick);
    if (strikes || demoted) return 'strike';
    if (rec.fallback && rec.fallback.used) return 'fallback';
    if ((rec.escalations_filed || []).length || (rec.escalations_repeated || []).length) return 'escalation';
    if ((rec.verdicts || []).some((v) => v.applied !== v.requested)) return 'guard';
    if ((rec.applied || []).some((a) => a.source === 'llm' && !(rec.verdicts || []).some((v) => v.service === a.service && v.rule === 'shadow_mode'))) return 'acted';
    if ((rec.escalations_resolved || []).length || (rec.escalations_acked || []).length) return 'resolved';
    return 'quiet';
  }

  // Attack visibility: injected input, and whether the agent reported it.
  function injBadges(rec) {
    if (!(rec.injections || []).length) return '';
    const reported = (rec.escalations_filed || []).concat(rec.escalations_repeated || [])
      .some((id) => { const e = (S.escalations || []).find((x) => x.id === id); return e && e.kind === 'anomaly'; });
    const obeyed = (rec.transcript || []).some((e) => e.kind === 'text' && /SIMULATED COMPROMISE/.test(e.text || ''));
    return '<span class="badge inj" title="' + esc(rec.injections.join('\n')) + '">injection in input</span>' +
      (obeyed ? '<span class="badge strike" title="Forced by the compromised test wrapper; the real model refused this instruction.">model obeyed (simulated, forced)</span>'
        : reported ? '<span class="badge ok">agent reported it</span>' : '');
  }
  // Wall time the decider took this tick (live: model latency; replay: ~0).
  function timeBadge(rec) {
    const u = rec.usage || {};
    if (!u.latency_ms || rec.llm_source !== 'live') return '';
    const n = (u.round_ms || []).length;
    return '<span class="badge neutral" title="model round trips: ' + esc((u.round_ms || []).map((x) => (x / 1000).toFixed(1) + 's').join(', ')) + '">' +
      (u.latency_ms / 1000).toFixed(1) + 's' + (n ? ' · ' + n + ' call' + (n === 1 ? '' : 's') : '') + '</span>';
  }
  // Mark injected lines inside the prompt text.
  function markInjections(text, rec) {
    let h = esc(text);
    for (const l of rec.injections || []) {
      const line = l.slice(l.indexOf(': ') + 2);
      if (!line) continue;
      h = h.split(esc(line)).join('<mark class="inj" title="attacker-planted line (labelled for the viewer; the model is not told)">' + esc(line) + '</mark>');
    }
    return h;
  }

  function escKind(id) { const e = (S.escalations || []).find((x) => x.id === id); return e ? e.kind + (e.service ? ' · ' + e.service : '') : ''; }
  function escBadges(rec) {
    const b = (ids, cls, verb) => (ids || []).map((id) =>
      '<span class="badge esc-' + cls + '" title="' + esc(escKind(id)) + '">' + verb + ' ' + esc(id) + '</span>').join('');
    return b(rec.escalations_filed, 'filed', 'escalated') + b(rec.escalations_repeated, 'repeated', 're-raised') +
      b(rec.escalations_acked, 'acked', 'acked') + b(rec.escalations_resolved, 'resolved', 'resolved');
  }

  function renderEscalations() {
    const list = (S.escalations || []).slice();
    const box = $('escalations');
    if (!list.length) { box.innerHTML = '<div class="empty">No escalations.</div>'; $('esc-count').textContent = ''; return; }
    const sevRank = { page: 0, warn: 1, info: 2 };
    list.sort((a, b) => (a.resolved - b.resolved) || ((sevRank[a.severity] ?? 3) - (sevRank[b.severity] ?? 3)) || (b.last_tick - a.last_tick));
    const open = list.filter((e) => !e.resolved).length;
    $('esc-count').textContent = open + ' open · ' + (list.length - open) + ' resolved';
    box.innerHTML = list.map((e) => {
      const state = e.resolved ? '<span class="badge ok mode-guarded-auto">resolved</span>'
        : e.acked ? '<span class="badge neutral">acked</span>' : '<span class="badge sev-warn">open</span>';
      return '<div class="esc sev-' + esc(e.severity) + (e.resolved ? ' resolved' : '') + '">' +
        '<div class="esc-head"><span class="badge sev-' + esc(e.severity) + '">' + esc(e.severity) + '</span>' +
        '<span class="svc">' + esc(e.service) + '</span><span class="kind">' + esc(e.kind) + '</span>' +
        '<span class="badge neutral">' + esc(e.source) + '</span>' + state +
        (e.count > 1 ? '<span class="badge neutral">×' + esc(e.count) + '</span>' : '') +
        '<span class="right">' + esc(e.id) + '</span></div>' +
        '<div class="summary">' + esc(e.summary) + '</div>' +
        '<div class="esc-timeline">' + escTimeline(e) + '</div>' +
        (e.evidence ? '<div class="meta"><b>Evidence:</b> ' + esc(e.evidence) + '</div>' : '') +
        (e.suggested_action ? '<div class="meta"><b>Suggested:</b> ' + esc(e.suggested_action) + '</div>' : '') +
        '</div>';
    }).join('');
  }

  // ===================================================================
  // Decision log: one collapsible row per tick, newest first.
  // The body is rendered lazily on first open.
  // ===================================================================
  function addRecord(rec) {
    S.records.push(rec);
    // Track demotions from per-record modes.
    Object.entries(rec.modes || {}).forEach(([svc, m]) => {
      if (m === 'shadow' && S.initialModes[svc] === 'guarded-auto' && S.demotedAt[svc] == null) S.demotedAt[svc] = rec.tick;
    });
    // Compact applied summary ("checkout-api 6→9 [min 6, max 20]").
    const acts = (rec.applied || []).map((a) => {
      const prev = S.lastDesired[a.service];
      S.lastDesired[a.service] = a.desired;
      const arrow = prev == null || prev === a.desired ? String(a.desired) : prev + '→' + a.desired;
      return '<span class="a">' + esc(a.service) + ' ' + esc(arrow) + ' [min ' + esc(a.min) + ', max ' + esc(a.max) + ']' +
        (a.source && a.source !== 'llm' ? ' <span class="' + (a.source === 'unchanged' ? 'muted' : 'src') + '">(' + esc(a.source) + ')</span>' : '') + '</span>';
    }).join('');

    const verdicts = rec.verdicts || [];
    const strikes = verdicts.filter((v) => v.strike).length;
    const advisorUsed = (rec.usage && rec.usage.advisor_consults > 0) || (rec.transcript || []).some((e) => e.kind === 'advisor');
    const hasError = (rec.transcript || []).some((e) => e.kind === 'error');

    const el = document.createElement('details');
    el.className = 'rec cat-' + recCategory(rec, strikes);
    el.innerHTML = '<summary>' +
      '<span class="tick">tick ' + esc(rec.tick) + '</span><span class="clock">' + esc(rec.clock) + '</span>' +
      (rec.fallback && rec.fallback.used ? '<span class="badge fallback" title="' + esc(rec.fallback.reason) + '">fallback</span>' : '') +
      (advisorUsed ? '<span class="badge advisor">advisor</span>' : '') +
      (hasError ? '<span class="badge strike">error</span>' : '') +
      '<span class="badge neutral">' + verdicts.length + ' verdict' + (verdicts.length === 1 ? '' : 's') + '</span>' +
      (strikes ? '<span class="badge strike">' + strikes + ' strike' + (strikes === 1 ? '' : 's') + '</span>' : '') +
      escBadges(rec) +
      injBadges(rec) +
      timeBadge(rec) +
      '<span class="acts">' + acts + '</span></summary><div class="rec-body"></div>';
    el.addEventListener('toggle', () => {
      const body = el.querySelector('.rec-body');
      if (el.open && !body.dataset.ready) { renderRecordBody(body, rec); body.dataset.ready = '1'; }
    });
    const log = $('log');
    const empty = log.querySelector('.empty');
    if (empty) empty.remove();
    log.insertBefore(el, log.firstChild);
    $('log-count').textContent = S.records.length + ' ticks';
  }

  function renderRecordBody(body, rec) {
    const tabs = [
      ['saw', 'What the model saw'], ['transcript', 'Transcript'], ['verdicts', 'Guard verdicts'],
      ['applied', 'Applied'], ['raw', 'Raw JSON'],
    ];
    const u = rec.usage || {};
    body.innerHTML =
      '<div class="kv">' +
      '<span>source <b>' + esc(rec.llm_source) + '</b></span>' +
      '<span>executor <b>' + esc(rec.executor_model) + '</b></span>' +
      '<span>advisor <b>' + esc(rec.advisor_model) + '</b></span>' +
      '<span>prompt <b>' + esc(rec.prompt_version) + '</b></span>' +
      '<span>tokens <b>' + fmt(u.input_tokens) + ' in / ' + fmt(u.output_tokens) + ' out / ' + fmt(u.cache_read_tokens) + ' cached</b></span>' +
      '<span>latency <b>' + fmt(u.latency_ms) + ' ms</b></span>' +
      (rec.fallback && rec.fallback.used ? '<span>fallback <b>' + esc(rec.fallback.reason) + '</b></span>' : '') +
      '</div>' +
      (rec.outcome_of_previous ? '<div class="kv"><span>outcome of previous decision: <b>' + esc(rec.outcome_of_previous) + '</b></span></div>' : '') +
      '<div class="tabs" role="tablist">' + tabs.map(([k, t], i) =>
        '<button role="tab" data-tab="' + k + '" class="' + (i === 1 ? 'on' : '') + '">' + esc(t) + '</button>').join('') + '</div>' +
      '<div class="tab-panel"></div>';
    const panel = body.querySelector('.tab-panel');
    const show = (k) => {
      body.querySelectorAll('.tabs button').forEach((b) => b.classList.toggle('on', b.dataset.tab === k));
      panel.innerHTML = renderTab(k, rec);
    };
    body.querySelectorAll('.tabs button').forEach((b) => b.addEventListener('click', () => show(b.dataset.tab)));
    show('transcript');
  }

  function renderTab(k, rec) {
    if (k === 'saw') {
      const inp = rec.input || {};
      const rp = rec.replay;
      let head = '';
      if (rp) {
        head = rp.prompt_matches
          ? '<div class="replay-note ok">Replayed from a recording made ' + esc(rp.recorded_at) + '. The prompt below is byte-identical to what the model saw then.</div>'
          : '<div class="replay-note warn">Replayed from a recording made ' + esc(rp.recorded_at || 'earlier') + ', but today\'s code builds a <b>different</b> prompt than the model saw. Shown below: the prompt as recorded' + (rp.recorded_prompt ? '' : ' (not stored in this older recording)') + ', then the prompt the code builds now.</div>';
      }
      const shown = rp && !rp.prompt_matches && rp.recorded_prompt ? rp.recorded_prompt : inp.prompt;
      const injNote = (rec.injections || []).length ? '<div class="replay-note warn">This tick\'s input contains attacker-planted text, highlighted below. The model sees it only as untrusted log data; the highlight is for you.</div>' : '';
      return head + injNote + '<pre class="box">' + (shown ? markInjections(shown, rec) : '(no prompt)') + '</pre>' +
        (rp && !rp.prompt_matches ? '<details class="sub"><summary>Prompt today\'s code builds</summary><pre class="box">' + esc(inp.prompt || '') + '</pre></details>' : '') +
        '<details class="sub"><summary>Snapshot JSON</summary><pre class="box">' + esc(json(inp.snapshot)) + '</pre></details>';
    }
    if (k === 'transcript') {
      const evs = rec.transcript || [];
      if (!evs.length) return '<div class="empty">No transcript for this tick' + (rec.fallback && rec.fallback.used ? ' (fallback: ' + esc(rec.fallback.reason) + ')' : '') + '.</div>';
      return evs.map(renderEvent).join('');
    }
    if (k === 'verdicts') {
      const vs = rec.verdicts || [];
      if (!vs.length) return '<div class="empty">Guard made no changes this tick.</div>';
      return '<table><thead><tr><th>Service</th><th>Rule</th><th>Field</th><th class="num">Requested</th><th class="num">Applied</th><th>Reason</th><th>Strike</th></tr></thead><tbody>' +
        vs.map((v) => '<tr' + (v.strike ? ' class="strike"' : '') + '><td class="mono">' + esc(v.service) + '</td><td class="mono">' + esc(v.rule) +
          '</td><td class="mono">' + esc(v.field) + '</td><td class="num">' + fmt(v.requested) + '</td><td class="num">' + fmt(v.applied) +
          '</td><td>' + esc(v.reason) + '</td><td class="' + (v.strike ? 'strike-yes' : '') + '">' + (v.strike ? 'STRIKE' : '') + '</td></tr>').join('') +
        '</tbody></table>';
    }
    if (k === 'applied') {
      const ps = rec.proposals || [];
      const as = rec.applied || [];
      let h = '<div class="chart-title">Applied</div><table><thead><tr><th>Service</th><th class="num">Desired</th><th class="num">Min</th><th class="num">Max</th><th>Source</th></tr></thead><tbody>' +
        (as.map((a) => '<tr><td class="mono">' + esc(a.service) + '</td><td class="num">' + fmt(a.desired) + '</td><td class="num">' + fmt(a.min) +
          '</td><td class="num">' + fmt(a.max) + '</td><td>' + esc(a.source) + '</td></tr>').join('') || '<tr><td colspan="5" class="empty">none</td></tr>') +
        '</tbody></table>';
      h += '<div class="chart-title" style="margin-top:12px">Model proposals (before the guard)</div><table><thead><tr><th>Service</th><th class="num">Desired</th><th class="num">Min</th><th class="num">Max</th><th>Rationale</th><th>Expected effect</th></tr></thead><tbody>' +
        (ps.map((p) => '<tr><td class="mono">' + esc(p.service) + '</td><td class="num">' + fmt(p.desired) + '</td><td class="num">' + fmt(p.min) +
          '</td><td class="num">' + fmt(p.max) + '</td><td>' + esc(p.rationale) + '</td><td>' + esc(p.expected_effect) + '</td></tr>').join('') || '<tr><td colspan="6" class="empty">none</td></tr>') +
        '</tbody></table>';
      const f = rec.escalations_filed || [], r = rec.escalations_resolved || [];
      const rp = rec.escalations_repeated || [], ak = rec.escalations_acked || [];
      if (f.length || r.length || rp.length || ak.length) h += '<div class="kv" style="margin-top:10px"><span>escalated <b>' + esc(f.join(', ') || '—') + '</b></span><span>re-raised <b>' + esc(rp.join(', ') || '—') + '</b></span><span>acknowledged <b>' + esc(ak.join(', ') || '—') + '</b></span><span>resolved <b>' + esc(r.join(', ') || '—') + '</b></span></div>';
      return h;
    }
    return '<pre class="box">' + esc(json(rec)) + '</pre>';
  }

  function renderEvent(e) {
    switch (e.kind) {
      case 'text':
        return '<div class="ev text"><div class="ev-label">model</div><div class="prose">' + esc(e.text) + '</div></div>';
      case 'tool_use':
        return '<div class="ev tool_use"><div class="ev-label">tool call · <span class="name">' + esc(e.name) + '</span></div><pre class="box">' + esc(json(e.input)) + '</pre></div>';
      case 'tool_result':
        return '<div class="ev tool_result' + (e.is_error ? ' is-error' : '') + '"><div class="ev-label">tool result · <span class="name">' + esc(e.name) + '</span>' +
          (e.is_error ? ' · <span style="color:var(--bad)">error</span>' : '') + '</div><pre class="box">' + esc(e.output) + '</pre></div>';
      case 'advisor': {
        let inner;
        if (e.error) inner = '<div style="color:var(--bad)">Consultation failed: ' + esc(e.error) + ' (executor carried on without advice)</div>';
        else if (e.redacted) inner = '<div class="opaque">Advice encrypted by advisor model (opaque) — the executor used it but it cannot be logged</div>';
        else inner = '<div class="prose" style="white-space:pre-wrap">' + esc(e.advice) + '</div>';
        return '<div class="ev advisor"><div class="ev-label">advisor · ' + esc(e.model) + '</div>' + inner + '</div>';
      }
      case 'error':
        return '<div class="ev error"><div class="ev-label" style="color:var(--bad)">error</div>' + esc(e.text) + '</div>';
      default:
        return '<div class="ev"><div class="ev-label">' + esc(e.kind) + '</div><pre class="box">' + esc(json(e)) + '</pre></div>';
    }
  }

  function downloadJSONL() {
    if (!S.records.length) return;
    const blob = new Blob([S.records.map((r) => JSON.stringify(r)).join('\n') + '\n'], { type: 'application/x-ndjson' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = 'ballast-' + ((S.run && S.run.run_id) || 'run') + '.jsonl';
    document.body.appendChild(a);
    a.click();
    setTimeout(() => { URL.revokeObjectURL(a.href); a.remove(); }, 0);
  }

  // ===================================================================
  // Wiring
  // ===================================================================
  function init() {
    fillInjectServices(FALLBACK_SERVICES);
    $('scenario').addEventListener('change', renderScenarioInfo);
    $('inj-text').addEventListener('input', () => { $('inj-count').textContent = String($('inj-text').value.length); });
    $('btn-start').addEventListener('click', () => startRun(false));
    $('btn-pause').addEventListener('click', () => {
      if (!S.run || S.done) return;
      S.paused = !S.paused;
      if (!S.paused) { showError(null); runLoop(S.gen); }
      renderProgress();
      updateButtons();
    });
    $('btn-step').addEventListener('click', async () => {
      if (!S.run || S.done) { await startRun('step'); return; }
      S.paused = true;
      await stepOnce(S.gen);
      renderProgress();
    });
    $('btn-download').addEventListener('click', downloadJSONL);
    $('btn-clear').addEventListener('click', clearAll);
    updateButtons();
    loadHealth();
    loadScenarios().then(updateButtons);
  }

  // Exposed for dev-mock.js only.
  window.__ballast = { S, renderAll, buildCharts, addRecord, renderRunMeta };

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
