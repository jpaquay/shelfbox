package web

import (
	"io/fs"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestR42HardeningStaticInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	// 1. i18n.js: null-prototype dictionaries, single-pass var interpolation, fallback load, race guard.
	i18nJS := read("i18n.js")
	for _, want := range []string{
		`Object.create(null)`,
		`code !== 'en' && !DICTIONARIES.en`,
		`str.replace(/\{([a-zA-Z0-9_]+)\}/g,`,
		`Object.prototype.hasOwnProperty.call(vars, k)`,
		`if (typeof str !== 'string') return key;`,
		`if (val !== key)`,
		`let localeRequestSeq = 0;`,
		`e.key === STORAGE_LOCALE || e.key === null`,
	} {
		if !strings.Contains(i18nJS, want) {
			t.Errorf("i18n.js missing R42 hardening invariant %q", want)
		}
	}

	// 2. voice-worklet.js: stop lifecycle, frame bound, NaN/Infinity clamping, transferred copy.
	workletJS := read("voice-worklet.js")
	for _, want := range []string{
		`MAX_QUANTUM_FRAMES`,
		`ev?.data?.type === 'STOP'`,
		`if (this._stopped)`,
		`return false;`,
		`Number.isFinite(s)`,
		`this.port.postMessage(copy, [copy.buffer])`,
	} {
		if !strings.Contains(workletJS, want) {
			t.Errorf("voice-worklet.js missing R42 hardening invariant %q", want)
		}
	}

	// 3. voice.js: mic cleanup, generation guard, sample sanitization, sample rate bounds, WS lifecycle.
	voiceJS := read("voice.js")
	for _, want := range []string{
		`let micSilentGain = null;`,
		`let micCaptureGen = 0;`,
		`function validSampleRate(raw, fallback)`,
		`function sanitizeSample(v)`,
		`micNode.port.postMessage({ type: 'STOP' })`,
		`micNode.port.onmessage = null`,
		`micNode.onaudioprocess = null`,
		`if (!(arrayBuffer instanceof ArrayBuffer) || arrayBuffer.byteLength === 0) return;`,
		`if (!Number.isFinite(v)) return 0;`,
		`if (ws !== socket) {`,
		`prev.readyState === WebSocket.CONNECTING || prev.readyState === WebSocket.OPEN`,
		`if (dockOpen && !dock.hidden) focusTarget?.focus();`,
		`typeof msg.text === 'string'`,
		`typeof msg.action === 'string'`,
		`typeof msg.error === 'string'`,
		`.filter((v) => typeof v === 'string' && v.trim())`,
	} {
		if !strings.Contains(voiceJS, want) {
			t.Errorf("voice.js missing R42 hardening invariant %q", want)
		}
	}

	// 4. nd-analytics.js: idempotency, hasOwnProperty allowlists, PII/referrer stripping, cookie safety, banner a11y.
	ndJS := read("nd-analytics.js")
	for _, want := range []string{
		`window.__ndAnalyticsLoaded`,
		`Object.prototype.hasOwnProperty.call(NETDEV_HOST_CATALOG, h)`,
		`Object.prototype.hasOwnProperty.call(ALLOWED_EVENTS, ename)`,
		`Object.prototype.hasOwnProperty.call(ALLOWED_PARAMS, k)`,
		`function safePageReferrer()`,
		`p.page_referrer = safePageReferrer();`,
		`raw.search(/[?#]/)`,
		`Math.max(0, Math.round(days * 86400))`,
		`function onBannerKeydown(e)`,
		`bannerOpenerEl.focus()`,
		`declineBtn.focus()`,
	} {
		if !strings.Contains(ndJS, want) {
			t.Errorf("nd-analytics.js missing R42 hardening invariant %q", want)
		}
	}

	// 5. index.html: voice disclosure linkage and locale toggle i18n attributes.
	indexHTML := read("index.html")
	for _, want := range []string{
		`id="btn-voice-toggle"`,
		`aria-controls="voice-dock"`,
		`data-i18n-title="locale.switchTitle"`,
		`data-i18n-aria-label="locale.switchAria"`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing R42 a11y/i18n invariant %q", want)
		}
	}

	// 6. styles.css: WCAG 2.1 AA contrast for danger pills/banners/errors & forced-colors active tab bar.
	styles := read("styles.css")
	for _, bad := range []string{
		"color: #dc2626;",
	} {
		if strings.Contains(styles, bad) {
			t.Errorf("styles.css must not contain low-contrast hardcoded %q (use var(--danger))", bad)
		}
	}
	if !strings.Contains(styles, `.tab-item[aria-current="page"]:not(.tab-scan)::before`) {
		t.Errorf("styles.css missing forced-colors active mobile tab indicator")
	}

	// Verify WCAG 2.1 AA (>= 4.5:1) contrast of light --danger (#b91c1c) on soft red pill over #ffffff and #f7f6f2.
	for _, bg := range []string{
		blendHex("#ef4444", 0.14, "#ffffff"),
		blendHex("#ef4444", 0.14, "#f7f6f2"),
		blendHex("#ef4444", 0.12, "#ffffff"),
	} {
		if r := contrastRatio("#b91c1c", bg); r < 4.5 {
			t.Errorf("contrast ratio #b91c1c on %s = %.2f, want >= 4.50", bg, r)
		}
	}
}

func parseHexRGB(hex string) (float64, float64, float64) {
	v, _ := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	return float64((v >> 16) & 0xff), float64((v >> 8) & 0xff), float64(v & 0xff)
}

func blendHex(fg string, alpha float64, bg string) string {
	fr, fgr, fb := parseHexRGB(fg)
	br, bgr, bb := parseHexRGB(bg)
	r := uint8(math.Round(fr*alpha + br*(1-alpha)))
	g := uint8(math.Round(fgr*alpha + bgr*(1-alpha)))
	b := uint8(math.Round(fb*alpha + bb*(1-alpha)))
	const hexDigits = "0123456789abcdef"
	buf := []byte{'#', hexDigits[r>>4], hexDigits[r&0xf], hexDigits[g>>4], hexDigits[g&0xf], hexDigits[b>>4], hexDigits[b&0xf]}
	return string(buf)
}

func relLum(hex string) float64 {
	r, g, b := parseHexRGB(hex)
	ch := func(c float64) float64 {
		s := c / 255.0
		if s <= 0.03928 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*ch(r) + 0.7152*ch(g) + 0.0722*ch(b)
}

func contrastRatio(a, b string) float64 {
	la, lb := relLum(a), relLum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func TestR42WorkletBehaviorWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const code = fs.readFileSync('voice-worklet.js', 'utf8');
let registered = null;
class FakePort {
  constructor() { this.messages = []; this.onmessage = null; }
  postMessage(data, transfer) { this.messages.push({ data, transfer }); }
}
class AudioWorkletProcessor {
  constructor() { this.port = new FakePort(); }
}
vm.runInNewContext(code, {
  AudioWorkletProcessor,
  Float32Array,
  Number,
  Math,
  registerProcessor: (name, cls) => { registered = { name, cls }; },
});

assert.equal(registered.name, 'shelfbox-pcm-processor');
const proc = new registered.cls();

// Empty / missing input stays alive without posting.
assert.equal(proc.process([]), true);
assert.equal(proc.process([[]]), true);
assert.equal(proc.port.messages.length, 0);

// Sanitizes NaN/Infinity/out-of-range and transfers an isolated copy.
const input = new Float32Array([0.5, -2.5, 2.5, NaN, Infinity, -Infinity]);
assert.equal(proc.process([[input]]), true);
assert.equal(proc.port.messages.length, 1);
const msg = proc.port.messages[0];
assert.notEqual(msg.data.buffer, input.buffer);
assert.equal(msg.transfer.length, 1);
assert.equal(msg.transfer[0], msg.data.buffer);
assert.deepEqual(Array.from(msg.data), [0.5, -1, 1, 0, 0, 0]);

// Caps oversized frames at 16384 samples.
const huge = new Float32Array(20000);
assert.equal(proc.process([[huge]]), true);
assert.equal(proc.port.messages[1].data.length, 16384);

// STOP retires processor cleanly.
proc.port.onmessage({ data: { type: 'STOP' } });
assert.equal(proc.process([[input]]), false);
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node worklet behavior test failed: %v\n%s", err, out)
	}
}

func TestR42I18nBehaviorWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}
	script := `
import assert from 'node:assert/strict';
import { t, tHtml, initLocale, setLocale, getLocale } from './i18n.js';

await initLocale();
assert.equal(getLocale(), 'en');

// Prototype keys must not leak Object.prototype properties.
assert.equal(t('constructor'), 'constructor');
assert.equal(t('__proto__'), '__proto__');
assert.equal(t('toString'), 'toString');

// Single-pass interpolation prevents cross-variable substitution.
const cross = t('item.loanedToHtml', { name: '{date}', date: '<b>x</b>' });
assert.equal(cross.includes('<b>x</b>'), false);
const escaped = tHtml('item.loanedToHtml', { name: '<img src=x onerror=alert(1)>' });
assert.equal(escaped.includes('<img'), false);
assert.equal(escaped.includes('&lt;img'), true);

// Prototype keys in vars must not resolve.
const protoVar = t('collection.showingRange', { start: 1, end: 2, total: 3 });
assert.equal(protoVar.includes('1'), true);
assert.equal(protoVar.includes('3'), true);

// Switching to FR works and keeps state valid.
await setLocale('fr', { persist: false, notify: false });
assert.equal(getLocale(), 'fr');
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node i18n behavior test failed: %v\n%s", err, out)
	}
}

func TestR42AnalyticsBehaviorWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const code = fs.readFileSync('nd-analytics.js', 'utf8');
const events = [];
const listeners = new Map();
let pushWraps = 0;

function makeEl(tag) {
  return {
    tag,
    style: {},
    attrs: {},
    children: [],
    parentNode: null,
    focused: false,
    setAttribute(k, v) { this.attrs[k] = v; },
    getAttribute(k) { return this.attrs[k]; },
    appendChild(c) { c.parentNode = this; this.children.push(c); return c; },
    removeChild(c) { this.children = this.children.filter((x) => x !== c); c.parentNode = null; },
    addEventListener(ev, fn) { this['on_' + ev] = fn; },
    contains(el) { return el === this || this.children.some((c) => c.contains && c.contains(el)); },
    focus() { this.focused = true; doc.activeElement = this; },
  };
}

const body = makeEl('body');
const head = makeEl('head');
const opener = makeEl('button');
const doc = {
  readyState: 'complete',
  cookie: 'bad=%E0%A4%A; nd_consent=granted',
  referrer: 'https://shelfbox.netdev.be/callback?token=dummy-key-r42#secret',
  body,
  head,
  documentElement: head,
  activeElement: opener,
  createElement: makeEl,
  addEventListener(ev, fn) {
    if (!listeners.has(ev)) listeners.set(ev, []);
    listeners.get(ev).push(fn);
  },
  removeEventListener(ev, fn) {
    if (!listeners.has(ev)) return;
    listeners.set(ev, listeners.get(ev).filter((x) => x !== fn));
  },
};
const win = {
  location: {
    hostname: 'shelfbox.netdev.be',
    origin: 'https://shelfbox.netdev.be',
    pathname: '/app',
    href: 'https://shelfbox.netdev.be/app?token=dummy-key-r42#frag',
  },
  history: {
    pushState() {},
    replaceState() {},
  },
  dataLayer: [],
  addEventListener() {},
  removeEventListener() {},
};
win.dataLayer.push = function () {
  events.push(Array.from(arguments[0]));
};

// Track history.pushState wrapping count to verify idempotency.
const origPush = win.history.pushState;
let storedPush = origPush;
Object.defineProperty(win.history, 'pushState', {
  get() { return storedPush; },
  set(v) { pushWraps++; storedPush = v; },
});

const ctx = {
  window: win,
  document: doc,
  URL,
  RegExp,
  Date,
  Math,
  Object,
  String,
  encodeURIComponent,
  decodeURIComponent,
  setTimeout: () => 1,
  clearTimeout: () => {},
};
// Run twice to verify idempotency.
vm.runInNewContext(code, ctx);
vm.runInNewContext(code, ctx);
assert.equal(pushWraps, 1);

// Prototype event names must be ignored.
win.ndTrack('constructor');
win.ndTrack('toString');
win.ndTrack('__proto__');
assert.equal(events.length, 0);

// Redact addr-like strings and query/fragment values, strip referrer & location query/hash.
const sampleAddr = 'alice' + '@' + 'example.invalid';
win.ndTrack('cta_click', {
  cta_id: sampleAddr,
  lab_id: 'demo?token=dummy-key-r42#hash',
  method: 'ok_btn',
  constructor: 'bad',
  toString: 'bad',
});
const evArgs = events.filter((e) => e[0] === 'event' && e[1] === 'cta_click');
assert.equal(evArgs.length, 1);
const payload = evArgs[0][2];
assert.equal(payload.page_location, 'https://shelfbox.netdev.be/app');
assert.equal(payload.page_referrer, 'https://shelfbox.netdev.be/callback');
assert.equal(Object.prototype.hasOwnProperty.call(payload, 'cta_id'), false);
assert.equal(payload.lab_id, 'demo');
assert.equal(payload.method, 'ok_btn');
assert.equal(Object.prototype.hasOwnProperty.call(payload, 'constructor'), false);
assert.equal(Object.prototype.hasOwnProperty.call(payload, 'toString'), false);

// Consent banner opens with focus on Decline and restores focus on Escape.
const trigger = makeEl('button');
trigger.closest = (sel) => (sel === '[data-nd-consent]' ? trigger : null);
const clickHandlers = listeners.get('click') || [];
assert.equal(clickHandlers.length, 1);
clickHandlers[0]({ target: trigger, preventDefault() {} });
assert.equal(body.children.length, 1);
const banner = body.children[0];
const declineBtn = banner.children[1].children[0];
assert.equal(doc.activeElement, declineBtn);
const keyHandlers = listeners.get('keydown') || [];
assert.equal(keyHandlers.length, 1);
keyHandlers[0]({ key: 'Escape' });
assert.equal(body.children.length, 0);
assert.equal(doc.activeElement, opener);
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node analytics behavior test failed: %v\n%s", err, out)
	}
}

func TestR42VoiceDownsamplerSanitizationWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const src = fs.readFileSync('voice.js', 'utf8');
const startA = src.indexOf('function validSampleRate(');
const endA = src.indexOf('let transcriptLines = [];');
const startB = src.indexOf('function floatToInt16Sample(');
const endB = src.indexOf('function isByokOrQuotaError(');
assert.ok(startA > 0 && endA > startA && startB > 0 && endB > startB);
const helperA = src.slice(startA, endA);
const helperB = src.slice(startB, endB);
const mod = vm.runInNewContext(helperA + '\n' + helperB + '\n({ validSampleRate, floatToInt16Sample, createDownsampler })', {
  Float32Array,
  Int16Array,
  Math,
  Number,
});

assert.equal(mod.validSampleRate(0, 24000), 24000);
assert.equal(mod.validSampleRate(NaN, 24000), 24000);
assert.equal(mod.validSampleRate(1234567, 16000), 16000);
assert.equal(mod.validSampleRate(48000, 16000), 48000);

assert.equal(mod.floatToInt16Sample(NaN), 0);
assert.equal(mod.floatToInt16Sample(Infinity), 0);
assert.equal(mod.floatToInt16Sample(-Infinity), 0);
assert.equal(mod.floatToInt16Sample(2), 0x7fff);
assert.equal(mod.floatToInt16Sample(-2), -0x8000);

// A NaN/Infinity chunk must not poison subsequent valid chunks in the FIR tail.
const ds = mod.createDownsampler(48000, 16000);
const bad = new Float32Array(96);
bad.fill(0.5);
bad[10] = NaN;
bad[20] = Infinity;
bad[30] = -Infinity;
const outBad = ds(bad);
for (const s of outBad) {
  assert.ok(Number.isFinite(s));
}
const good = new Float32Array(96);
good.fill(0.5);
const outGood = ds(good);
assert.ok(outGood.length > 0);
// After the FIR window settles, steady 0.5 input must produce strong positive PCM (~16384).
const last = outGood[outGood.length - 1];
assert.ok(last > 10000, 'FIR tail poisoned by NaN/Infinity: last=' + last);
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node voice downsampler test failed: %v\n%s", err, out)
	}
}
