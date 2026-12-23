'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const { test } = require('node:test');
const vm = require('node:vm');
const { setImmediate: flush } = require('node:timers/promises');

const app = fs.readFileSync(__dirname + '/cmd/lan-speed/web/app.js', 'utf8');

// Drive the actual button handler and both phase timers without a browser or network.
async function measure(statuses) {
  const elements = {};
  const uploads = [];
  const saved = [];
  let tick;
  let now = 0;
  function element() {
    return {
      value: '', style: {}, setAttribute() {}, appendChild() {},
      addEventListener(event, handler) { this[event] = handler; }
    };
  }
  class MockXHR {
    constructor() { this.upload = {}; }
    open() {}
    setRequestHeader() {}
    send(body) {
      this.upload.onprogress({ loaded: body.byteLength });
      uploads.push(this);
    }
    abort() { this.onabort(); }
  }

  vm.runInNewContext(app, {
    document: {
      getElementById(id) { return elements[id] ||= element(); },
      querySelectorAll: () => [], createElement: element
    },
    window: {
      addEventListener() {},
      ZTEPlusSDK: {
        async api(path, options) {
          if (path === 'api/results' && options?.method === 'POST') saved.push(JSON.parse(options.body));
          return {};
        }
      }
    },
    performance: { now: () => now },
    setInterval(fn, ms) { if (ms === 200) tick = fn; },
    clearInterval() {},
    AbortController, XMLHttpRequest: MockXHR,
    async fetch(path) {
      if (path.startsWith('api/ping')) return { ok: true };
      // Stop each download worker after one chunk at the phase boundary.
      return { ok: true, arrayBuffer() {
        if (!now) { now = 5000; tick(); }
        return Promise.resolve({ byteLength: 1024 });
      } };
    }
  });
  elements['speed-btn'].click();
  await flush();
  assert.equal(uploads.length, 2);
  statuses.forEach((status, i) => {
    uploads[i].status = status;
    uploads[i].onload();
  });
  await flush();
  now += 5000;
  tick(); // Abort every remaining request, even if its progress reached 100%.
  await flush();
  return { elements, saved };
}

test('HTTP 429 on every upload clears the rate and skips history', async () => {
  const { elements, saved } = await measure([429, 429]);
  assert.match(elements['speed-hint'].textContent, /HTTP 429/);
  assert.equal(elements['m-up'].textContent, '-');
  assert.equal(elements['gauge-value'].textContent, '-');
  assert.equal(saved.length, 0);
});

test('only 2xx payloads contribute to the saved average', async () => {
  const { saved } = await measure([204, 429]);
  assert.equal(saved.length, 1);
  assert.equal(saved[0].up_mbps, (2 * 1024 * 1024 * 8) / 5 / 1e6);
});

test('no responses before timeout yields an error and no history', async () => {
  const { elements, saved } = await measure([]);
  assert.match(elements['speed-hint'].textContent, /未收到上传成功响应/);
  assert.equal(saved.length, 0);
});
