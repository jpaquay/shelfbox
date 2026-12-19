import { api, esc, url, state, toast } from './app.js';
import { openByokWizard, renderQuotaPill } from './byok_wizard.js';
import { t } from './i18n.js';

const STORAGE_VOICE = 'shelfbox-voice-name';
const WS_PING_MS = 25000;

let voiceStatus = {
  enabled: false,
  model: 'gemini-live-1',
  default_voice: 'Puck',
  available_voices: ['Puck', 'Aoede', 'Sulafat', 'Kore', 'Fenrir', 'Charon', 'Zephyr', 'Leda'],
  input_sample_rate: 16000,
  sample_rate: 24000,
};

let selectedVoice = localStorage.getItem(STORAGE_VOICE) || 'Puck';
let actionHandler = null;
let dockOpen = false;
let liveState = 'idle'; // 'idle' | 'connecting' | 'listening' | 'speaking' | 'error'
let ws = null;
let connectPromise = null;
let pingTimer = 0;

// Playback WebAudio (24kHz PCM)
let playCtx = null;
let playGain = null;
let nextPlayTime = 0;
let pcmCarryByte = null;
const activeSources = new Set();

// Capture WebAudio (16kHz PCM)
let micStream = null;
let micCtx = null;
let micSource = null;
let micNode = null;
let micActive = false;

let transcriptLines = [];
let currentUserText = '';
let currentModelText = '';

function wsURL() {
  const u = new URL(url('/ws/voice'), window.location.href);
  u.protocol = u.protocol === 'https:' ? 'wss:' : 'ws:';
  return u.toString();
}

function createGain(ctx) {
  const gain = ctx.createGain();
  const now = ctx.currentTime;
  gain.gain.setValueAtTime(0.0001, now);
  gain.gain.linearRampToValueAtTime(1.0, now + 0.005);
  gain.connect(ctx.destination);
  return gain;
}

function ensurePlayCtx() {
  const AudioCtx = window.AudioContext || window.webkitAudioContext;
  if (!AudioCtx) return null;
  if (!playCtx) {
    try {
      playCtx = new AudioCtx({ sampleRate: voiceStatus.sample_rate || 24000 });
    } catch {
      playCtx = new AudioCtx();
    }
    playGain = createGain(playCtx);
  }
  if (playCtx.state === 'suspended' || playCtx.state === 'interrupted') {
    playCtx.resume().catch(() => {});
  }
  return playCtx;
}

function flushPlayback() {
  pcmCarryByte = null;
  const old = Array.from(activeSources);
  activeSources.clear();
  if (playCtx && playGain && old.length > 0) {
    const oldGain = playGain;
    const now = playCtx.currentTime;
    try {
      oldGain.gain.cancelScheduledValues(now);
      oldGain.gain.setValueAtTime(Math.max(0.0001, oldGain.gain.value), now);
      oldGain.gain.linearRampToValueAtTime(0.0001, now + 0.015);
    } catch {}
    playGain = createGain(playCtx);
    nextPlayTime = now + 0.02;
    setTimeout(() => {
      for (const s of old) {
        try { s.stop(); } catch {}
        try { s.disconnect(); } catch {}
      }
      try { oldGain.disconnect(); } catch {}
    }, 25);
    return;
  }
  for (const s of old) {
    try { s.stop(); } catch {}
    try { s.disconnect(); } catch {}
  }
  if (playCtx) nextPlayTime = playCtx.currentTime;
}

function schedulePCM24k(arrayBuffer) {
  const ctx = ensurePlayCtx();
  if (!ctx) return;
  if (!playGain) playGain = createGain(ctx);

  let bytes = new Uint8Array(arrayBuffer);
  if (pcmCarryByte !== null) {
    const merged = new Uint8Array(bytes.length + 1);
    merged[0] = pcmCarryByte;
    merged.set(bytes, 1);
    bytes = merged;
    pcmCarryByte = null;
  }
  if (bytes.length % 2 === 1) {
    pcmCarryByte = bytes[bytes.length - 1];
    bytes = bytes.subarray(0, bytes.length - 1);
  }
  if (bytes.length <= 0) return;

  const samples = bytes.length / 2;
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const rate = voiceStatus.sample_rate || 24000;
  const buf = ctx.createBuffer(1, samples, rate);
  const ch = buf.getChannelData(0);
  for (let i = 0; i < samples; i++) {
    ch[i] = view.getInt16(i * 2, true) / 32768.0;
  }

  const src = ctx.createBufferSource();
  src.buffer = buf;
  src.connect(playGain);
  const now = ctx.currentTime;
  const startAt = Math.max(nextPlayTime, now + (nextPlayTime <= now ? 0.04 : 0));
  nextPlayTime = startAt + buf.duration;
  activeSources.add(src);
  src.onended = () => {
    activeSources.delete(src);
    if (activeSources.size === 0 && liveState === 'speaking') {
      setLiveState(micActive ? 'listening' : 'idle');
    }
  };
  src.start(startAt);
}

function setLiveState(nextState, detail = '') {
  liveState = nextState;
  const dock = document.getElementById('voice-dock');
  const trigger = document.getElementById('btn-voice-toggle');
  const statusEl = document.getElementById('voice-status-text');
  const micBtn = document.getElementById('voice-mic-btn');
  const stopBtn = document.getElementById('voice-stop-btn');

  if (dock) dock.dataset.state = nextState;
  if (trigger) {
    trigger.classList.toggle('is-connecting', nextState === 'connecting');
    trigger.classList.toggle('is-listening', nextState === 'listening');
    trigger.classList.toggle('is-speaking', nextState === 'speaking');
  }
  if (statusEl) {
    const labelMap = {
      idle: t('voice.statusReady', { model: voiceStatus.model }),
      connecting: t('voice.statusConnecting'),
      listening: t('voice.statusListening'),
      speaking: t('voice.statusSpeaking'),
      error: detail || t('voice.statusError'),
    };
    statusEl.textContent = detail && nextState !== 'error' ? `${labelMap[nextState] || nextState} (${detail})` : (labelMap[nextState] || nextState);
  }
  if (micBtn) micBtn.hidden = micActive;
  if (stopBtn) stopBtn.hidden = !micActive && nextState === 'idle';
}

function renderTranscripts() {
  const box = document.getElementById('voice-transcripts');
  if (!box) return;
  const lines = [...transcriptLines];
  if (currentUserText) lines.push({ role: 'user', text: currentUserText });
  if (currentModelText) lines.push({ role: 'model', text: currentModelText });

  if (lines.length === 0) {
    box.innerHTML = `<div class="voice-hint muted">${t('voice.hintHtml')}</div>`;
    return;
  }
  box.innerHTML = lines.slice(-6).map((l) => `
    <div class="voice-line ${l.role}">
      <strong>${esc(l.role === 'user' ? t('voice.roleUser') : t('voice.roleModel'))}</strong>
      <span>${esc(l.text)}</span>
    </div>
  `).join('');
  box.scrollTop = box.scrollHeight;
}

function commitTurnTranscripts() {
  if (currentUserText.trim()) {
    transcriptLines.push({ role: 'user', text: currentUserText.trim() });
    currentUserText = '';
  }
  if (currentModelText.trim()) {
    transcriptLines.push({ role: 'model', text: currentModelText.trim() });
    currentModelText = '';
  }
  if (transcriptLines.length > 12) {
    transcriptLines = transcriptLines.slice(-12);
  }
  renderTranscripts();
}

function showUIActionPill(action, payload) {
  const row = document.getElementById('voice-action-row');
  if (!row) return;
  let label = action;
  if (action === 'navigate' && payload?.hash) label = t('voice.actionNavigate', { hash: payload.hash });
  else if (action === 'filter_collection') label = t('voice.actionFilter');
  else if (action === 'open_item') label = t('voice.actionOpenItem');
  else if (action === 'set_theme') label = t('voice.actionTheme', { theme: payload?.theme || t('voice.actionThemeToggled') });
  else if (action === 'open_quick_add') label = t('voice.actionQuickAdd');
  else if (action === 'refresh') label = t('voice.actionRefresh');

  row.hidden = false;
  row.innerHTML = `<span class="voice-action-pill"><svg width="13" height="13" aria-hidden="true"><use href="#ic-sparkles"/></svg> ${esc(label)}</span>`;
}

function stopMicCapture(sendEnd = true) {
  micActive = false;
  if (micNode) {
    try { micNode.disconnect(); } catch {}
    micNode = null;
  }
  if (micSource) {
    try { micSource.disconnect(); } catch {}
    micSource = null;
  }
  if (micStream) {
    for (const t of micStream.getTracks()) t.stop();
    micStream = null;
  }
  if (micCtx) {
    try { micCtx.close(); } catch {}
    micCtx = null;
  }
  if (sendEnd && ws && ws.readyState === WebSocket.OPEN) {
    try { ws.send(JSON.stringify({ type: 'AUDIO_END' })); } catch {}
  }
  if (liveState === 'listening') {
    setLiveState(activeSources.size > 0 ? 'speaking' : 'idle');
  } else {
    setLiveState(liveState);
  }
}

async function startMicCapture() {
  if (!navigator.mediaDevices?.getUserMedia) {
    throw new Error(t('voice.micUnsupported'));
  }
  const stream = await navigator.mediaDevices.getUserMedia({
    audio: {
      channelCount: 1,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    },
  });
  micStream = stream;

  const AudioCtx = window.AudioContext || window.webkitAudioContext;
  let ctx;
  try {
    ctx = new AudioCtx({ sampleRate: 16000 });
  } catch {
    ctx = new AudioCtx();
  }
  micCtx = ctx;
  if (ctx.state === 'suspended') await ctx.resume();

  micSource = ctx.createMediaStreamSource(stream);
  const inputRate = ctx.sampleRate || 16000;

  const sendFloatChunk = (float32) => {
    if (!micActive || !ws || ws.readyState !== WebSocket.OPEN) return;
    const pcm16 = downsampleToInt16(float32, inputRate, 16000);
    if (pcm16.byteLength > 0) {
      try { ws.send(pcm16.buffer); } catch {}
    }
  };

  if (ctx.audioWorklet) {
    const workletCode = `
      class ShelfBoxPCMProcessor extends AudioWorkletProcessor {
        process(inputs) {
          const ch = inputs[0]?.[0];
          if (ch && ch.length) this.port.postMessage(ch);
          return true;
        }
      }
      registerProcessor('shelfbox-pcm-processor', ShelfBoxPCMProcessor);
    `;
    const blob = new Blob([workletCode], { type: 'application/javascript' });
    const modUrl = URL.createObjectURL(blob);
    try {
      await ctx.audioWorklet.addModule(modUrl);
      const node = new AudioWorkletNode(ctx, 'shelfbox-pcm-processor');
      node.port.onmessage = (ev) => sendFloatChunk(ev.data);
      micSource.connect(node);
      // Connect through a silent gain to destination so Chrome keeps the graph ticking
      const silent = ctx.createGain();
      silent.gain.value = 0;
      node.connect(silent);
      silent.connect(ctx.destination);
      micNode = node;
    } finally {
      URL.revokeObjectURL(modUrl);
    }
  } else {
    const proc = ctx.createScriptProcessor(2048, 1, 1);
    proc.onaudioprocess = (ev) => sendFloatChunk(ev.inputBuffer.getChannelData(0));
    micSource.connect(proc);
    const silent = ctx.createGain();
    silent.gain.value = 0;
    proc.connect(silent);
    silent.connect(ctx.destination);
    micNode = proc;
  }

  micActive = true;
  setLiveState('listening');
}

function downsampleToInt16(float32, inRate, outRate) {
  if (inRate === outRate) {
    const out = new Int16Array(float32.length);
    for (let i = 0; i < float32.length; i++) {
      const s = Math.max(-1, Math.min(1, float32[i]));
      out[i] = s < 0 ? s * 0x8000 : s * 0x7fff;
    }
    return out;
  }
  const ratio = inRate / outRate;
  const newLen = Math.max(1, Math.floor(float32.length / ratio));
  const out = new Int16Array(newLen);
  for (let i = 0; i < newLen; i++) {
    const idx = Math.min(float32.length - 1, Math.floor(i * ratio));
    const s = Math.max(-1, Math.min(1, float32[idx]));
    out[i] = s < 0 ? s * 0x8000 : s * 0x7fff;
  }
  return out;
}

function clearPing() {
  if (pingTimer) {
    clearInterval(pingTimer);
    pingTimer = 0;
  }
}

async function ensureSessionReady() {
  await refreshVoiceStatus();
  if (!voiceStatus.enabled) {
    throw new Error(t('voice.keyMissing'));
  }
  if (ws && ws.readyState === WebSocket.OPEN) {
    return ws;
  }
  if (connectPromise) return connectPromise;

  setLiveState('connecting');
  connectPromise = new Promise((resolve, reject) => {
    let readyResolved = false;
    const socket = new WebSocket(wsURL());
    socket.binaryType = 'arraybuffer';
    ws = socket;

    const timeout = setTimeout(() => {
      if (!readyResolved) {
        readyResolved = true;
        connectPromise = null;
        try { socket.close(); } catch {}
        reject(new Error(t('voice.connectTimeout')));
      }
    }, 14000);

    socket.addEventListener('open', () => {
      pingTimer = setInterval(() => {
        if (ws === socket && socket.readyState === WebSocket.OPEN) {
          try { socket.send(JSON.stringify({ type: 'PING' })); } catch {}
        }
      }, WS_PING_MS);
      socket.send(JSON.stringify({
        type: 'START',
        voice: selectedVoice,
        route: state.activeRoute || 'collection',
      }));
    });

    socket.addEventListener('message', (ev) => {
      if (ws !== socket) return;
      if (ev.data instanceof ArrayBuffer) {
        setLiveState('speaking');
        schedulePCM24k(ev.data);
        return;
      }
      let msg;
      try {
        msg = JSON.parse(ev.data);
      } catch {
        return;
      }
      switch (msg.type) {
        case 'STATUS':
          if (msg.state === 'ready') {
            if (!readyResolved) {
              readyResolved = true;
              clearTimeout(timeout);
              connectPromise = null;
              setLiveState(micActive ? 'listening' : 'idle');
              resolve(socket);
            }
          } else if (msg.state === 'connecting') {
            setLiveState('connecting');
          } else if (msg.state === 'idle' && !micActive && activeSources.size === 0) {
            setLiveState('idle');
          }
          break;
        case 'INPUT_TRANSCRIPT':
          if (msg.text) {
            currentUserText = (currentUserText + ' ' + msg.text).replace(/\s+/g, ' ').trim();
            renderTranscripts();
          }
          break;
        case 'OUTPUT_TRANSCRIPT':
          if (msg.text) {
            currentModelText = (currentModelText + ' ' + msg.text).replace(/\s+/g, ' ').trim();
            renderTranscripts();
          }
          break;
        case 'UI_ACTION':
          showUIActionPill(msg.action, msg.payload);
          if (actionHandler) actionHandler(msg.action, msg.payload || {});
          break;
        case 'INTERRUPTED':
          flushPlayback();
          commitTurnTranscripts();
          setLiveState(micActive ? 'listening' : 'idle');
          break;
        case 'TURN_COMPLETE':
          commitTurnTranscripts();
          if (activeSources.size === 0) {
            setLiveState(micActive ? 'listening' : 'idle');
          }
          break;
        case 'ERROR':
          setLiveState('error', msg.error || t('voice.errorGeneric'));
          toast(msg.error || t('voice.errorGeneric'), true);
          diagnoseVoiceBYOK();
          if (!readyResolved) {
            readyResolved = true;
            clearTimeout(timeout);
            connectPromise = null;
            reject(new Error(msg.error || t('voice.errorGeneric')));
          }
          break;
      }
    });

    socket.addEventListener('close', () => {
      clearTimeout(timeout);
      clearPing();
      if (ws === socket) {
        ws = null;
        connectPromise = null;
        stopMicCapture(false);
        if (!readyResolved) {
          readyResolved = true;
          diagnoseVoiceBYOK();
          reject(new Error(t('voice.wsClosed')));
        } else if (liveState !== 'error') {
          setLiveState('idle');
        }
      }
    });
  });

  return connectPromise;
}

function renderVoiceQuotaBar(quota) {
  const dock = document.getElementById('voice-dock');
  if (!dock || !quota) return;
  let bar = document.getElementById('voice-quota-bar');
  if (!bar) {
    bar = document.createElement('div');
    bar.id = 'voice-quota-bar';
    bar.className = 'voice-quota-bar';
    const head = dock.querySelector('.voice-dock-head');
    head?.insertAdjacentElement('afterend', bar);
  }
  const needsBtn = (!quota.has_user_key && !(quota.unlimited && quota.server_key_available)) || quota.user_key_status === 'invalid';
  bar.innerHTML = `
    ${renderQuotaPill(quota)}
    ${needsBtn ? `<button type="button" class="btn btn-sm btn-secondary" id="voice-byok-btn" style="padding:0.18rem 0.5rem;font-size:0.72rem;">${esc(quota.user_key_status === 'invalid' ? t('voice.fixKey') : t('voice.connectKey'))}</button>` : ''}
  `;
  bar.querySelector('#voice-byok-btn')?.addEventListener('click', () => {
    const r = quota.user_key_status === 'invalid'
      ? 'USER_KEY_INVALID'
      : (!quota.has_user_key && !quota.unlimited && quota.starter_voice_limit > 0 && quota.starter_voice_used >= quota.starter_voice_limit ? 'STARTER_QUOTA_EXCEEDED' : '');
    openByokWizard({ reason: r, onConnected: () => refreshVoiceStatus() });
  });
}

async function diagnoseVoiceBYOK() {
  try {
    const settings = await api('/api/settings');
    const q = settings.quota || {};
    state.quota = q;
    renderVoiceQuotaBar(q);
    if (q.user_key_status === 'invalid') {
      openByokWizard({ reason: 'USER_KEY_INVALID', onConnected: () => refreshVoiceStatus() });
    } else if (!q.has_user_key && !q.unlimited && q.server_key_available && q.starter_voice_limit > 0 && q.starter_voice_used >= q.starter_voice_limit) {
      openByokWizard({ reason: 'STARTER_QUOTA_EXCEEDED', onConnected: () => refreshVoiceStatus() });
    } else if (!settings.has_api_key) {
      openByokWizard({ reason: 'GEMINI_KEY_REQUIRED', onConnected: () => refreshVoiceStatus() });
    }
  } catch {
    // ignore
  }
}

export async function refreshVoiceStatus() {
  try {
    const [data, settings] = await Promise.all([
      api('/api/voice/status'),
      api('/api/settings').catch(() => null),
    ]);
    voiceStatus = { ...voiceStatus, ...data };
    if (settings?.quota) {
      state.quota = settings.quota;
      renderVoiceQuotaBar(settings.quota);
    }
    const sel = document.getElementById('voice-select');
    if (sel) {
      const voices = voiceStatus.available_voices || [];
      if (!voices.includes(selectedVoice)) {
        selectedVoice = voiceStatus.default_voice || 'Puck';
      }
      sel.innerHTML = voices.map((v) => `<option value="${esc(v)}" ${v === selectedVoice ? 'selected' : ''}>${esc(v)}</option>`).join('');
    }
  } catch {
    // ignore when logged out
  }
  return voiceStatus;
}

export function refreshVoiceLocale() {
  setLiveState(liveState);
  renderTranscripts();
  if (state.quota) renderVoiceQuotaBar(state.quota);
}

export function toggleVoiceDock(forceOpen) {
  const dock = document.getElementById('voice-dock');
  const trigger = document.getElementById('btn-voice-toggle');
  if (!dock) return;
  dockOpen = typeof forceOpen === 'boolean' ? forceOpen : dock.hidden;
  dock.hidden = !dockOpen;
  trigger?.setAttribute('aria-expanded', dockOpen ? 'true' : 'false');
  if (dockOpen) {
    refreshVoiceStatus();
  }
}

export async function sendVoiceText(text) {
  const trimmed = String(text || '').trim();
  if (!trimmed) return;
  ensurePlayCtx();
  try {
    const socket = await ensureSessionReady();
    transcriptLines.push({ role: 'user', text: trimmed });
    renderTranscripts();
    socket.send(JSON.stringify({ type: 'TEXT', text: trimmed }));
  } catch (err) {
    toast(err.message || t('voice.sendError'), true);
    setLiveState('error', err.message);
  }
}

export function stopVoiceSession() {
  stopMicCapture(true);
  flushPlayback();
  if (ws && ws.readyState === WebSocket.OPEN) {
    try { ws.send(JSON.stringify({ type: 'STOP' })); } catch {}
    try { ws.close(); } catch {}
  }
  ws = null;
  connectPromise = null;
  clearPing();
  setLiveState('idle');
}

export function initVoice(onUIAction) {
  actionHandler = onUIAction;
  const trigger = document.getElementById('btn-voice-toggle');
  const closeBtn = document.getElementById('voice-dock-close');
  const micBtn = document.getElementById('voice-mic-btn');
  const stopBtn = document.getElementById('voice-stop-btn');
  const voiceSel = document.getElementById('voice-select');
  const form = document.getElementById('voice-text-form');
  const input = document.getElementById('voice-text-input');

  trigger?.addEventListener('click', () => toggleVoiceDock());
  closeBtn?.addEventListener('click', () => toggleVoiceDock(false));

  micBtn?.addEventListener('click', async () => {
    ensurePlayCtx();
    try {
      await ensureSessionReady();
      await startMicCapture();
    } catch (err) {
      toast(err.message || t('voice.micFailed'), true);
      setLiveState('error', err.message);
    }
  });

  stopBtn?.addEventListener('click', () => {
    stopVoiceSession();
  });

  voiceSel?.addEventListener('change', (e) => {
    selectedVoice = e.target.value;
    localStorage.setItem(STORAGE_VOICE, selectedVoice);
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify({
        type: 'START',
        voice: selectedVoice,
        route: state.activeRoute || 'collection',
      }));
    }
  });

  form?.addEventListener('submit', async (e) => {
    e.preventDefault();
    const val = input.value.trim();
    if (!val) return;
    input.value = '';
    await sendVoiceText(val);
  });

  document.querySelectorAll('.voice-chip').forEach((chip) => {
    chip.addEventListener('click', () => {
      const prompt = chip.dataset.voicePrompt;
      if (prompt) sendVoiceText(prompt);
    });
  });

  refreshVoiceStatus();
}
