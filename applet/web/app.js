(function () {
  'use strict';

  var SVG_NS = 'http://www.w3.org/2000/svg';
  var GAUGE_CIRC = 2 * Math.PI * 88;
  var DL_CHUNK_BYTES = 4 * 1024 * 1024;
  var DL_STREAMS = 3;
  var UL_STREAMS = 2;
  var UL_PAYLOAD_BYTES = 2 * 1024 * 1024;
  var PHASE_DURATION_MS = 5000;
  var SAMPLE_TICK_MS = 200;
  var PING_COUNT = 10;

  var sdk = window.ZTEPlusSDK;
  var statusBadge = document.getElementById('test-status');
  var locInput = document.getElementById('location-input');
  var locPills = document.querySelectorAll('#location-pills .pill');
  var speedBtn = document.getElementById('speed-btn');
  var gaugeArc = document.getElementById('gauge-arc');
  var gaugeValue = document.getElementById('gauge-value');
  var gaugeUnit = document.getElementById('gauge-unit');
  var gaugePhase = document.getElementById('gauge-phase');
  var stepPing = document.getElementById('step-ping');
  var stepDown = document.getElementById('step-down');
  var stepUp = document.getElementById('step-up');
  var phaseProgress = document.getElementById('phase-progress');
  var curveTitle = document.getElementById('curve-title');
  var curvePeak = document.getElementById('curve-peak');
  var curveArea = document.getElementById('curve-area');
  var curveLine = document.getElementById('curve-line');
  var mDown = document.getElementById('m-down');
  var mUp = document.getElementById('m-up');
  var mPing = document.getElementById('m-ping');
  var mJitter = document.getElementById('m-jitter');
  var speedHint = document.getElementById('speed-hint');

  var resultsCount = document.getElementById('results-count');
  var clearResultsBtn = document.getElementById('clear-results-btn');
  var resultsBody = document.getElementById('results-body');

  var monitorMeta = document.getElementById('monitor-meta');
  var probeBtn = document.getElementById('probe-btn');
  var editTargetsBtn = document.getElementById('edit-targets-btn');
  var targetsForm = document.getElementById('targets-form');
  var targetRowsEl = document.getElementById('target-rows');
  var addTargetBtn = document.getElementById('add-target-btn');
  var targetsError = document.getElementById('targets-error');
  var cancelTargetsBtn = document.getElementById('cancel-targets-btn');
  var saveTargetsBtn = document.getElementById('save-targets-btn');
  var monitorGrid = document.getElementById('monitor-grid');

  var testing = false;
  var stopRequested = false;
  var activeAbort = null;
  var activeXHRs = [];
  var uploadPayload = null;
  var clearConfirmTimer = 0;
  var lastMonitorTargets = [];
  var monitorPollTimer = 0;

  function syncHeight() {
    if (sdk && typeof sdk.syncHeight === 'function') {
      sdk.syncHeight();
    }
  }

  function endpointURL(rel) {
    var clean = String(rel || '').replace(/^\/+/, '');
    var base = (sdk && typeof sdk.apiBase === 'function' && sdk.apiBase()) || '';
    return base ? base + '/' + clean : clean;
  }

  function apiCall(rel, opts) {
    var clean = String(rel || '').replace(/^\/+/, '');
    if (sdk && typeof sdk.api === 'function') {
      return sdk.api(clean, opts);
    }
    return fetch(endpointURL(clean), Object.assign({ credentials: 'same-origin' }, opts)).then(function (res) {
      var isJSON = (res.headers.get('content-type') || '').indexOf('json') >= 0;
      return (isJSON ? res.json() : res.text()).then(function (data) {
        if (!res.ok) {
          throw new Error((data && (data.error || data.message)) || 'HTTP ' + res.status);
        }
        return data;
      });
    });
  }

  function svgEl(tag, attrs) {
    var node = document.createElementNS(SVG_NS, tag);
    if (attrs) {
      Object.keys(attrs).forEach(function (k) {
        node.setAttribute(k, String(attrs[k]));
      });
    }
    return node;
  }

  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function fmtNum(v, digits) {
    if (typeof v !== 'number' || !isFinite(v)) return '-';
    return v.toFixed(digits === undefined ? 1 : digits);
  }

  function fmtClock(isoStr) {
    if (!isoStr) return '-';
    var d = new Date(isoStr);
    if (isNaN(d.getTime())) return '-';
    var hh = String(d.getHours()).padStart(2, '0');
    var mm = String(d.getMinutes()).padStart(2, '0');
    var ss = String(d.getSeconds()).padStart(2, '0');
    return hh + ':' + mm + ':' + ss;
  }

  function showHint(text, tone) {
    if (!text) {
      speedHint.hidden = true;
      speedHint.textContent = '';
      syncHeight();
      return;
    }
    speedHint.className = 'hint speed-hint' + (tone ? ' ' + tone : '');
    speedHint.textContent = text;
    speedHint.hidden = false;
    syncHeight();
  }

  function getUploadPayload() {
    if (uploadPayload) return uploadPayload;
    var buf = new Uint8Array(UL_PAYLOAD_BYTES);
    var x = 0x517cc1b7;
    for (var i = 0; i < buf.length; i += 4) {
      x ^= x << 13;
      x ^= x >>> 17;
      x ^= x << 5;
      buf[i] = x & 0xff;
      buf[i + 1] = (x >>> 8) & 0xff;
      buf[i + 2] = (x >>> 16) & 0xff;
      buf[i + 3] = (x >>> 24) & 0xff;
    }
    uploadPayload = buf;
    return buf;
  }

  function setStatus(text, cls) {
    statusBadge.className = 'badge ' + (cls || 'muted');
    statusBadge.textContent = text;
  }

  function setGauge(valText, unitText, phaseText, ratio, phaseClass) {
    gaugeValue.textContent = valText;
    gaugeUnit.textContent = unitText;
    gaugePhase.textContent = phaseText;
    var clamped = Math.max(0, Math.min(1, ratio || 0));
    gaugeArc.style.strokeDashoffset = String(GAUGE_CIRC * (1 - clamped));
    gaugeArc.setAttribute('class', 'gauge-arc' + (phaseClass ? ' ' + phaseClass : ''));
  }

  function setStepper(phase) {
    var states = { ping: '', down: '', up: '' };
    if (phase === 'ping') {
      states.ping = 'active';
    } else if (phase === 'down') {
      states.ping = 'done';
      states.down = 'active';
    } else if (phase === 'up') {
      states.ping = 'done';
      states.down = 'done';
      states.up = 'active';
    } else if (phase === 'done') {
      states.ping = 'done';
      states.down = 'done';
      states.up = 'done';
    }
    stepPing.className = 'step ' + states.ping;
    stepDown.className = 'step ' + states.down;
    stepUp.className = 'step ' + states.up;
  }

  function setProgress(pct, phaseClass) {
    var clamped = Math.max(0, Math.min(100, pct || 0));
    phaseProgress.style.width = clamped.toFixed(1) + '%';
    phaseProgress.className = 'progress-fill' + (phaseClass ? ' ' + phaseClass : '');
  }

  function drawSpeedCurve(points, phase) {
    var w = 360;
    var h = 100;
    var padTop = 10;
    var isUp = phase === 'up';
    curveLine.setAttribute('class', 'curve-line' + (isUp ? ' phase-up' : ''));
    curveArea.setAttribute('class', 'curve-area' + (isUp ? ' phase-up' : ''));

    if (!points || points.length === 0) {
      curveLine.setAttribute('points', '');
      curveArea.setAttribute('d', '');
      curvePeak.textContent = '峰值 - Mbps';
      return;
    }
    var peak = 1;
    for (var i = 0; i < points.length; i++) {
      if (points[i] > peak) peak = points[i];
    }
    curvePeak.textContent = '峰值 ' + fmtNum(peak, 1) + ' Mbps';
    var maxY = peak * 1.15;
    var coords = [];
    for (var j = 0; j < points.length; j++) {
      var x = points.length === 1 ? w : (j / (points.length - 1)) * w;
      var y = h - (points[j] / maxY) * (h - padTop);
      coords.push(x.toFixed(1) + ',' + y.toFixed(1));
    }
    curveLine.setAttribute('points', coords.join(' '));
    var areaPath = 'M0,' + h + ' L' + coords.join(' L') + ' L' + (points.length === 1 ? w : w) + ',' + h + ' Z';
    curveArea.setAttribute('d', areaPath);
  }

  function speedRatio(mbps) {
    // Non-linear scale so both 50 Mbps and 1500+ Mbps look expressive on the gauge.
    if (mbps <= 0) return 0;
    return Math.min(1, Math.log10(1 + mbps / 12) / Math.log10(1 + 2500 / 12));
  }

  function setControlsDisabled(disabled) {
    locInput.disabled = disabled;
    for (var i = 0; i < locPills.length; i++) {
      locPills[i].disabled = disabled;
    }
  }

  function syncActivePill() {
    var val = locInput.value.trim();
    for (var i = 0; i < locPills.length; i++) {
      var match = locPills[i].getAttribute('data-loc') === val;
      locPills[i].classList.toggle('active', match);
    }
  }

  function bindLocationControls() {
    for (var i = 0; i < locPills.length; i++) {
      locPills[i].addEventListener('click', function () {
        if (testing) return;
        locInput.value = this.getAttribute('data-loc') || '';
        syncActivePill();
      });
    }
    locInput.addEventListener('input', syncActivePill);
  }

  function abortActiveIO() {
    if (activeAbort) {
      try { activeAbort.abort(); } catch (_) {}
      activeAbort = null;
    }
    var list = activeXHRs;
    activeXHRs = [];
    for (var i = 0; i < list.length; i++) {
      try { list[i].abort(); } catch (_) {}
    }
  }

  function runPingPhase() {
    setStatus('测延迟中', 'amber');
    setStepper('ping');
    curveTitle.textContent = '正在采样往返延迟';
    drawSpeedCurve([], 'down');

    var rtts = [];
    var idx = 0;
    var ctrl = new AbortController();
    activeAbort = ctrl;

    function next() {
      if (stopRequested) return Promise.reject(new Error('ABORTED'));
      if (idx >= PING_COUNT) {
        var sorted = rtts.slice().sort(function (a, b) { return a - b; });
        var mid = Math.floor(sorted.length / 2);
        var median = sorted.length % 2 === 0 ? (sorted[mid - 1] + sorted[mid]) / 2 : sorted[mid];
        var diffSum = 0;
        for (var i = 1; i < rtts.length; i++) {
          diffSum += Math.abs(rtts[i] - rtts[i - 1]);
        }
        var jitter = rtts.length > 1 ? diffSum / (rtts.length - 1) : 0;
        mPing.textContent = fmtNum(median, 2);
        mJitter.textContent = fmtNum(jitter, 2);
        return Promise.resolve({ ping_ms: median, jitter_ms: jitter });
      }
      var t0 = performance.now();
      return fetch(endpointURL('api/ping') + '?_=' + Date.now() + '_' + idx, {
        method: 'GET',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: ctrl.signal
      }).then(function (res) {
        if (!res.ok) throw new Error('HTTP ' + res.status);
        var rtt = performance.now() - t0;
        rtts.push(rtt);
        idx++;
        mPing.textContent = fmtNum(rtt, 2);
        setGauge(fmtNum(rtt, 1), 'ms', '延迟采样 ' + idx + '/' + PING_COUNT, Math.min(1, idx / PING_COUNT), 'phase-ping');
        setProgress((idx / PING_COUNT) * 18, 'phase-ping');
        return next();
      });
    }
    return next();
  }

  function runDownloadPhase() {
    setStatus('下载测速中', 'blue');
    setStepper('down');
    curveTitle.textContent = '实时下行速率（3 路并发）';
    drawSpeedCurve([], 'down');

    var ctrl = new AbortController();
    activeAbort = ctrl;
    var phaseEnded = false;
    var totalBytes = 0;
    var curvePts = [];
    var winSamples = [];
    var startTime = performance.now();
    var lastError = null;

    function worker(workerId) {
      if (phaseEnded || stopRequested) return Promise.resolve();
      var url = endpointURL('api/download?bytes=' + DL_CHUNK_BYTES + '&w=' + workerId + '&_=' + Date.now());
      return fetch(url, {
        method: 'GET',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: ctrl.signal
      }).then(function (res) {
        if (!res.ok) throw new Error('下载接口返回 HTTP ' + res.status);
        if (res.body && typeof res.body.getReader === 'function') {
          var reader = res.body.getReader();
          function pump() {
            if (phaseEnded || stopRequested) return Promise.resolve();
            return reader.read().then(function (chunk) {
              if (chunk.done) return;
              if (chunk.value) totalBytes += chunk.value.byteLength;
              return pump();
            });
          }
          return pump();
        }
        return res.arrayBuffer().then(function (buf) {
          totalBytes += buf.byteLength;
        });
      }).then(function () {
        if (!phaseEnded && !stopRequested) {
          return worker(workerId);
        }
      }).catch(function (err) {
        if (phaseEnded || stopRequested || (err && err.name === 'AbortError')) {
          return;
        }
        lastError = err;
      });
    }

    return new Promise(function (resolve, reject) {
      var timer = setInterval(function () {
        var now = performance.now();
        var elapsed = now - startTime;
        winSamples.push({ t: now, b: totalBytes });
        while (winSamples.length > 1 && now - winSamples[0].t > 800) {
          winSamples.shift();
        }
        var instMbps = 0;
        var base = winSamples[0];
        if (base && now > base.t) {
          instMbps = ((totalBytes - base.b) * 8) / ((now - base.t) / 1000) / 1e6;
        } else if (elapsed > 0) {
          instMbps = (totalBytes * 8) / (elapsed / 1000) / 1e6;
        }
        if (instMbps > 0 || curvePts.length > 0) {
          curvePts.push(instMbps);
          drawSpeedCurve(curvePts, 'down');
        }
        mDown.textContent = fmtNum(instMbps, 1);
        setGauge(fmtNum(instMbps, 1), 'Mbps', '下行吞吐', speedRatio(instMbps), 'phase-down');
        setProgress(18 + Math.min(1, elapsed / PHASE_DURATION_MS) * 41, '');

        if (elapsed >= PHASE_DURATION_MS || stopRequested) {
          clearInterval(timer);
          phaseEnded = true;
          try { ctrl.abort(); } catch (_) {}
        }
      }, SAMPLE_TICK_MS);

      var tasks = [];
      for (var i = 0; i < DL_STREAMS; i++) {
        tasks.push(worker(i));
      }
      Promise.all(tasks).then(function () {
        clearInterval(timer);
        if (stopRequested) {
          reject(new Error('ABORTED'));
          return;
        }
        if (totalBytes === 0 && lastError) {
          reject(lastError);
          return;
        }
        var totalSec = Math.max(0.05, (performance.now() - startTime) / 1000);
        var avgMbps = (totalBytes * 8) / totalSec / 1e6;
        mDown.textContent = fmtNum(avgMbps, 1);
        resolve(avgMbps);
      });
    });
  }

  function runUploadPhase() {
    setStatus('上传测速中', 'teal');
    setStepper('up');
    curveTitle.textContent = '实时上行速率（2 路并发）';
    drawSpeedCurve([], 'up');

    var payload = getUploadPayload();
    var phaseEnded = false;
    // A browser can finish sending the body before the server rejects it.
    var progressBytes = 0;
    var confirmedBytes = 0;
    var curvePts = [];
    var winSamples = [];
    var startTime = performance.now();
    var lastError = null;
    activeXHRs = [];

    function removeXHR(xhr) {
      var idx = activeXHRs.indexOf(xhr);
      if (idx >= 0) activeXHRs.splice(idx, 1);
    }

    function sendOne() {
      if (phaseEnded || stopRequested) return Promise.resolve();
      return new Promise(function (resolve) {
        var xhr = new XMLHttpRequest();
        var prevLoaded = 0;
        activeXHRs.push(xhr);
        xhr.open('POST', endpointURL('api/upload'), true);
        xhr.withCredentials = true;
        xhr.setRequestHeader('Content-Type', 'application/octet-stream');
        xhr.upload.onprogress = function (ev) {
          if (ev.loaded > prevLoaded) {
            progressBytes += (ev.loaded - prevLoaded);
            prevLoaded = ev.loaded;
          }
        };
        xhr.onload = function () {
          removeXHR(xhr);
          if (xhr.status >= 200 && xhr.status < 300) {
            confirmedBytes += payload.byteLength;
            if (payload.byteLength > prevLoaded) {
              progressBytes += (payload.byteLength - prevLoaded);
            }
          } else if (!phaseEnded && !stopRequested) {
            lastError = new Error('上传接口返回 HTTP ' + xhr.status);
          }
          resolve();
        };
        xhr.onerror = function () {
          removeXHR(xhr);
          if (!phaseEnded && !stopRequested) {
            lastError = new Error('上传连接失败');
          }
          resolve();
        };
        xhr.onabort = function () {
          removeXHR(xhr);
          resolve();
        };
        xhr.send(payload);
      }).then(function () {
        if (!phaseEnded && !stopRequested) {
          return sendOne();
        }
      });
    }

    return new Promise(function (resolve, reject) {
      var timer = setInterval(function () {
        var now = performance.now();
        var elapsed = now - startTime;
        winSamples.push({ t: now, b: progressBytes });
        while (winSamples.length > 1 && now - winSamples[0].t > 800) {
          winSamples.shift();
        }
        var instMbps = 0;
        var base = winSamples[0];
        if (base && now > base.t) {
          instMbps = ((progressBytes - base.b) * 8) / ((now - base.t) / 1000) / 1e6;
        } else if (elapsed > 0) {
          instMbps = (progressBytes * 8) / (elapsed / 1000) / 1e6;
        }
        if (instMbps > 0 || curvePts.length > 0) {
          curvePts.push(instMbps);
          drawSpeedCurve(curvePts, 'up');
        }
        mUp.textContent = fmtNum(instMbps, 1);
        setGauge(fmtNum(instMbps, 1), 'Mbps', '上行吞吐', speedRatio(instMbps), 'phase-up');
        setProgress(59 + Math.min(1, elapsed / PHASE_DURATION_MS) * 41, 'phase-up');

        if (elapsed >= PHASE_DURATION_MS || stopRequested) {
          clearInterval(timer);
          phaseEnded = true;
          abortActiveIO();
        }
      }, SAMPLE_TICK_MS);

      var tasks = [];
      for (var i = 0; i < UL_STREAMS; i++) {
        tasks.push(sendOne());
      }
      Promise.all(tasks).then(function () {
        clearInterval(timer);
        if (stopRequested) {
          reject(new Error('ABORTED'));
          return;
        }
        if (confirmedBytes === 0) {
          mUp.textContent = '-';
          setGauge('-', 'Mbps', '上传失败', 0, '');
          drawSpeedCurve([], 'up');
          reject(lastError || new Error('未收到上传成功响应，本次未保存'));
          return;
        }
        var totalSec = Math.max(0.05, (performance.now() - startTime) / 1000);
        var avgMbps = (confirmedBytes * 8) / totalSec / 1e6;
        mUp.textContent = fmtNum(avgMbps, 1);
        resolve(avgMbps);
      });
    });
  }

  function startOrStopSpeedTest() {
    if (testing) {
      stopRequested = true;
      abortActiveIO();
      return;
    }
    testing = true;
    stopRequested = false;
    setControlsDisabled(true);
    speedBtn.textContent = '停止测速';
    speedBtn.className = 'btn danger cta-btn';
    showHint('', '');
    mDown.textContent = '-';
    mUp.textContent = '-';
    mPing.textContent = '-';
    mJitter.textContent = '-';
    setProgress(0, '');

    var locationLabel = locInput.value.trim() || '未标注位置';
    var resultPayload = {
      location: locationLabel,
      ping_ms: 0,
      jitter_ms: 0,
      down_mbps: 0,
      up_mbps: 0
    };

    runPingPhase()
      .then(function (pingData) {
        resultPayload.ping_ms = pingData.ping_ms;
        resultPayload.jitter_ms = pingData.jitter_ms;
        return runDownloadPhase();
      })
      .then(function (downMbps) {
        resultPayload.down_mbps = downMbps;
        return runUploadPhase();
      })
      .then(function (upMbps) {
        resultPayload.up_mbps = upMbps;
        setStepper('done');
        setProgress(100, 'phase-done');
        setGauge(fmtNum(resultPayload.down_mbps, 1), 'Mbps', '测速完成', speedRatio(resultPayload.down_mbps), 'phase-done');
        setStatus('已完成', 'green');
        curveTitle.textContent = '上行速率曲线（本次完成）';
        return apiCall('api/results', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(resultPayload)
        }).then(function () {
          return loadResults();
        }).catch(function (err) {
          showHint('结果已测出，但保存到内存记录失败：' + err.message, 'amber');
        });
      })
      .catch(function (err) {
        if (stopRequested || (err && err.message === 'ABORTED')) {
          setStatus('已停止', 'muted');
          setGauge('0.0', 'Mbps', '已停止', 0, '');
          setProgress(0, '');
          showHint('测速已手动停止，本次未写入对比记录。', '');
        } else {
          setStatus('出错', 'red');
          showHint('测速失败：' + (err && err.message ? err.message : String(err)), 'red');
        }
      })
      .finally(function () {
        testing = false;
        stopRequested = false;
        activeAbort = null;
        activeXHRs = [];
        setControlsDisabled(false);
        speedBtn.textContent = '开始测速';
        speedBtn.className = 'btn primary cta-btn';
        syncHeight();
      });
  }

  function renderResults(items) {
    resultsCount.textContent = items.length + ' / 20';
    clearResultsBtn.disabled = items.length === 0;
    resultsBody.innerHTML = '';

    if (!items.length) {
      resultsBody.appendChild(el('div', 'empty', '暂无测速记录。选择房间标签后点击「开始测速」，结果仅保存在内存中用于对比。'));
      syncHeight();
      return;
    }

    var bestDown = -1;
    var bestUp = -1;
    var bestPing = Infinity;
    items.forEach(function (r) {
      if (r.down_mbps > bestDown) bestDown = r.down_mbps;
      if (r.up_mbps > bestUp) bestUp = r.up_mbps;
      if (r.ping_ms > 0 && r.ping_ms < bestPing) bestPing = r.ping_ms;
    });

    var wrap = el('div', 'table-wrap');
    var table = el('table', 'table');
    var thead = el('thead');
    var hr = el('tr');
    ['时间', '位置', '下行 (Mbps)', '上行 (Mbps)', '延迟 (ms)', '抖动 (ms)', '客户端 IP'].forEach(function (col) {
      hr.appendChild(el('th', '', col));
    });
    thead.appendChild(hr);
    table.appendChild(thead);

    var tbody = el('tbody');
    items.forEach(function (r) {
      var tr = el('tr');
      tr.appendChild(el('td', 'mono muted', fmtClock(r.time)));

      var locTd = el('td');
      locTd.appendChild(el('span', 'badge blue', r.location || '未标注位置'));
      tr.appendChild(locTd);

      var downTd = el('td', 'mono');
      var downSpan = el('span', r.down_mbps === bestDown && bestDown > 0 ? 'best-val' : '', fmtNum(r.down_mbps, 1));
      downTd.appendChild(downSpan);
      if (r.down_mbps === bestDown && bestDown > 0 && items.length > 1) {
        downTd.appendChild(el('span', 'best-tag', '最快'));
      }
      tr.appendChild(downTd);

      var upTd = el('td', 'mono');
      upTd.appendChild(el('span', r.up_mbps === bestUp && bestUp > 0 ? 'best-val' : '', fmtNum(r.up_mbps, 1)));
      tr.appendChild(upTd);

      var pingTd = el('td', 'mono');
      pingTd.appendChild(el('span', r.ping_ms === bestPing && bestPing < Infinity ? 'best-val' : '', fmtNum(r.ping_ms, 2)));
      tr.appendChild(pingTd);

      tr.appendChild(el('td', 'mono', fmtNum(r.jitter_ms, 2)));
      tr.appendChild(el('td', 'mono muted', r.client_ip || '-'));
      tbody.appendChild(tr);
    });
    table.appendChild(tbody);
    wrap.appendChild(table);
    resultsBody.appendChild(wrap);
    syncHeight();
  }

  function loadResults() {
    return apiCall('api/results').then(function (data) {
      var items = (data && Array.isArray(data.items)) ? data.items : [];
      renderResults(items);
    }).catch(function () {
      resultsBody.innerHTML = '';
      resultsBody.appendChild(el('div', 'empty', '暂无法读取测速记录。'));
      syncHeight();
    });
  }

  function handleClearResults() {
    if (clearResultsBtn.getAttribute('data-confirm') !== '1') {
      clearResultsBtn.setAttribute('data-confirm', '1');
      clearResultsBtn.textContent = '确认清空?';
      clearResultsBtn.className = 'btn danger small-btn';
      clearTimeout(clearConfirmTimer);
      clearConfirmTimer = setTimeout(resetClearBtn, 3500);
      return;
    }
    resetClearBtn();
    apiCall('api/results', { method: 'DELETE' }).then(function () {
      renderResults([]);
    }).catch(function (err) {
      showHint('清空记录失败：' + err.message, 'red');
    });
  }

  function resetClearBtn() {
    clearTimeout(clearConfirmTimer);
    clearResultsBtn.setAttribute('data-confirm', '0');
    clearResultsBtn.textContent = '清空记录';
    clearResultsBtn.className = 'btn ghost small-btn';
  }

  function buildSparkSVG(series, maxMS) {
    var w = 280;
    var h = 68;
    var padTop = 8;
    var padBottom = 6;
    var svg = svgEl('svg', {
      class: 'spark-svg',
      viewBox: '0 0 ' + w + ' ' + h,
      preserveAspectRatio: 'none',
      role: 'img',
      'aria-label': '延迟历史趋势图'
    });

    svg.appendChild(svgEl('line', { class: 'spark-grid', x1: 0, y1: padTop, x2: w, y2: padTop }));
    svg.appendChild(svgEl('line', { class: 'spark-grid', x1: 0, y1: h / 2, x2: w, y2: h / 2 }));
    svg.appendChild(svgEl('line', { class: 'spark-grid', x1: 0, y1: h - padBottom, x2: w, y2: h - padBottom }));

    if (!series || series.length === 0) {
      var txt = svgEl('text', { class: 'spark-empty', x: w / 2, y: h / 2 + 4, 'text-anchor': 'middle' });
      txt.textContent = '等待首次探测…';
      svg.appendChild(txt);
      return svg;
    }

    var ceiling = Math.max(10, (maxMS || 10) * 1.2);
    var usableH = h - padTop - padBottom;
    var step = series.length === 1 ? 0 : w / (series.length - 1);

    var seg = [];
    var segments = [];
    for (var i = 0; i < series.length; i++) {
      var s = series[i];
      var x = series.length === 1 ? w / 2 : i * step;
      if (s.ok) {
        var y = padTop + usableH * (1 - Math.min(1, s.ms / ceiling));
        seg.push({ x: x, y: y });
      } else {
        if (seg.length) {
          segments.push(seg);
          seg = [];
        }
      }
    }
    if (seg.length) segments.push(seg);

    segments.forEach(function (pts) {
      if (pts.length === 1) {
        svg.appendChild(svgEl('circle', {
          cx: pts[0].x.toFixed(1),
          cy: pts[0].y.toFixed(1),
          r: 2.5,
          fill: 'var(--green)'
        }));
        return;
      }
      var lineStr = pts.map(function (p) { return p.x.toFixed(1) + ',' + p.y.toFixed(1); }).join(' ');
      var areaD = 'M' + pts[0].x.toFixed(1) + ',' + (h - padBottom) + ' L' +
        pts.map(function (p) { return p.x.toFixed(1) + ',' + p.y.toFixed(1); }).join(' L') +
        ' L' + pts[pts.length - 1].x.toFixed(1) + ',' + (h - padBottom) + ' Z';
      svg.appendChild(svgEl('path', { class: 'spark-area', d: areaD }));
      svg.appendChild(svgEl('polyline', { class: 'spark-line', points: lineStr }));
    });

    for (var j = 0; j < series.length; j++) {
      if (!series[j].ok) {
        var lx = series.length === 1 ? w / 2 : j * step;
        svg.appendChild(svgEl('circle', {
          class: 'spark-loss',
          cx: lx.toFixed(1),
          cy: String(h - padBottom - 2),
          r: 3
        }));
      }
    }
    return svg;
  }

  function renderMonitor(snap) {
    var intervalS = (snap && snap.interval_s) || 60;
    var targets = (snap && Array.isArray(snap.targets)) ? snap.targets : [];
    lastMonitorTargets = targets;

    var meta = '2 小时趋势 · 每 ' + intervalS + 's';
    if (snap && snap.updated_at) {
      meta += ' · 更新于 ' + fmtClock(snap.updated_at);
    }
    monitorMeta.textContent = meta;

    monitorGrid.innerHTML = '';
    if (!targets.length) {
      monitorGrid.appendChild(el('div', 'empty', '未配置探测目标。'));
      syncHeight();
      return;
    }

    targets.forEach(function (t) {
      var card = el('article', 'mon-card');

      var head = el('div', 'mon-head');
      var title = el('div', 'mon-title');
      var nameRow = el('div', 'mon-name');
      var dotCls = 'mon-dot';
      if (t.total_count > 0) dotCls += t.latest_ok ? ' ok' : ' down';
      nameRow.appendChild(el('span', dotCls));
      nameRow.appendChild(el('span', '', t.name || t.address));
      title.appendChild(nameRow);
      title.appendChild(el('span', 'mon-addr', t.address));
      head.appendChild(title);

      var badgeCls = 'badge muted';
      var badgeText = '待探测';
      if (t.total_count > 0) {
        if (t.latest_ok) {
          badgeCls = t.latest_ms > 80 ? 'badge amber' : 'badge green';
          badgeText = fmtNum(t.latest_ms, 1) + ' ms';
        } else {
          badgeCls = 'badge red';
          badgeText = '超时';
        }
      }
      head.appendChild(el('span', badgeCls, badgeText));
      card.appendChild(head);

      var stats = el('div', 'mon-stats');
      [
        ['均值', t.ok_count > 0 ? fmtNum(t.avg_ms, 1) + ' ms' : '-', false],
        ['P95', t.ok_count > 0 ? fmtNum(t.p95_ms, 1) + ' ms' : '-', false],
        ['波动', t.ok_count > 0 ? fmtNum(t.min_ms, 0) + '–' + fmtNum(t.max_ms, 0) : '-', false],
        ['丢包率', t.total_count > 0 ? fmtNum(t.loss_pct, 1) + '%' : '-', t.loss_pct > 0]
      ].forEach(function (pair) {
        var box = el('div', 'mon-stat');
        box.appendChild(el('span', '', pair[0]));
        box.appendChild(el('strong', pair[2] ? 'loss-warn' : '', pair[1]));
        stats.appendChild(box);
      });
      card.appendChild(stats);

      var sparkWrap = el('div', 'spark-wrap');
      sparkWrap.appendChild(buildSparkSVG(t.series || [], t.max_ms || 0));
      var axis = el('div', 'spark-axis');
      axis.appendChild(el('span', '', t.total_count > 0 ? ('样本 ' + t.total_count + '/120') : '暂无样本'));
      axis.appendChild(el('span', '', t.ok_count > 0 ? ('上限 ' + fmtNum(Math.max(10, t.max_ms * 1.2), 0) + ' ms') : 'TCP 握手'));
      sparkWrap.appendChild(axis);
      card.appendChild(sparkWrap);

      monitorGrid.appendChild(card);
    });
    syncHeight();
  }

  function loadMonitor() {
    return apiCall('api/monitor').then(renderMonitor).catch(function () {
      monitorGrid.innerHTML = '';
      monitorGrid.appendChild(el('div', 'empty', '读取链路监控失败，请确认插件正在运行。'));
      syncHeight();
    });
  }

  function triggerProbe() {
    probeBtn.disabled = true;
    probeBtn.textContent = '探测中…';
    apiCall('api/monitor/probe', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: '{}'
    }).then(function (snap) {
      renderMonitor(snap);
    }).catch(function (err) {
      showHint('立即测延迟失败：' + err.message, 'amber');
    }).finally(function () {
      probeBtn.disabled = false;
      probeBtn.textContent = '立即测延迟';
    });
  }

  function showTargetsError(msg) {
    if (!msg) {
      targetsError.hidden = true;
      targetsError.textContent = '';
    } else {
      targetsError.textContent = msg;
      targetsError.hidden = false;
    }
    syncHeight();
  }

  function addTargetEditorRow(nameVal, addrVal, idVal) {
    var count = targetRowsEl.querySelectorAll('.target-row').length;
    if (count >= 6) {
      showTargetsError('最多支持 6 个探测目标。');
      return;
    }
    var row = el('div', 'target-row');
    row.setAttribute('data-tid', idVal || '');
    var nameIn = el('input');
    nameIn.type = 'text';
    nameIn.maxLength = 32;
    nameIn.placeholder = '名称（如 阿里 DNS）';
    nameIn.className = 't-name';
    nameIn.value = nameVal || '';

    var addrIn = el('input');
    addrIn.type = 'text';
    addrIn.placeholder = '地址 host:port（如 223.5.5.5:443）';
    addrIn.className = 't-addr';
    addrIn.value = addrVal || '';

    var delBtn = el('button', 'btn ghost small-btn', '删除');
    delBtn.type = 'button';
    delBtn.addEventListener('click', function () {
      if (targetRowsEl.querySelectorAll('.target-row').length <= 1) {
        showTargetsError('至少需要保留 1 个探测目标。');
        return;
      }
      row.remove();
      showTargetsError('');
      syncHeight();
    });

    row.appendChild(nameIn);
    row.appendChild(addrIn);
    row.appendChild(delBtn);
    targetRowsEl.appendChild(row);
    showTargetsError('');
    syncHeight();
  }

  function toggleTargetsEditor(open) {
    var show = open !== undefined ? open : targetsForm.hidden;
    targetsForm.hidden = !show;
    editTargetsBtn.setAttribute('aria-expanded', show ? 'true' : 'false');
    if (show) {
      targetRowsEl.innerHTML = '';
      var seed = lastMonitorTargets.length ? lastMonitorTargets : [
        { name: '阿里 DNS (TCP 443)', address: '223.5.5.5:443' }
      ];
      seed.forEach(function (t) {
        addTargetEditorRow(t.name, t.address, t.id || '');
      });
      showTargetsError('');
    }
    syncHeight();
  }

  function saveTargets(ev) {
    ev.preventDefault();
    var rows = targetRowsEl.querySelectorAll('.target-row');
    var list = [];
    for (var i = 0; i < rows.length; i++) {
      var name = rows[i].querySelector('.t-name').value.trim();
      var address = rows[i].querySelector('.t-addr').value.trim();
      if (!address) {
        showTargetsError('第 ' + (i + 1) + ' 项地址不能为空。');
        return;
      }
      list.push({
        id: rows[i].getAttribute('data-tid') || ('t' + (i + 1)),
        name: name || address,
        address: address
      });
    }
    saveTargetsBtn.disabled = true;
    saveTargetsBtn.textContent = '保存中…';
    showTargetsError('');
    apiCall('api/monitor/targets', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ targets: list })
    }).then(function (snap) {
      toggleTargetsEditor(false);
      renderMonitor(snap);
      setTimeout(loadMonitor, 1200);
    }).catch(function (err) {
      showTargetsError(err && err.message ? err.message : '保存目标失败');
    }).finally(function () {
      saveTargetsBtn.disabled = false;
      saveTargetsBtn.textContent = '保存目标';
    });
  }

  bindLocationControls();
  speedBtn.addEventListener('click', startOrStopSpeedTest);
  clearResultsBtn.addEventListener('click', handleClearResults);
  probeBtn.addEventListener('click', triggerProbe);
  editTargetsBtn.addEventListener('click', function () { toggleTargetsEditor(); });
  addTargetBtn.addEventListener('click', function () { addTargetEditorRow('', ''); });
  cancelTargetsBtn.addEventListener('click', function () { toggleTargetsEditor(false); });
  targetsForm.addEventListener('submit', saveTargets);

  setGauge('0.0', 'Mbps', '准备就绪', 0, '');
  loadResults();
  loadMonitor();
  monitorPollTimer = setInterval(loadMonitor, 60000);
  window.addEventListener('beforeunload', function () {
    clearInterval(monitorPollTimer);
    abortActiveIO();
  });
})();
