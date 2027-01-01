const MAX_QUANTUM_FRAMES = 16384;

class ShelfBoxPCMProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this._stopped = false;
    this.port.onmessage = (ev) => {
      if (ev?.data?.type === 'STOP') {
        this._stopped = true;
      }
    };
  }

  process(inputs) {
    if (this._stopped) {
      return false;
    }
    const ch = inputs?.[0]?.[0];
    if (!ch || ch.length === 0) {
      return true;
    }
    const len = Math.min(ch.length, MAX_QUANTUM_FRAMES);
    const copy = new Float32Array(len);
    for (let i = 0; i < len; i++) {
      const s = ch[i];
      copy[i] = Number.isFinite(s) ? (s < -1 ? -1 : (s > 1 ? 1 : s)) : 0;
    }
    this.port.postMessage(copy, [copy.buffer]);
    return true;
  }
}

registerProcessor('shelfbox-pcm-processor', ShelfBoxPCMProcessor);
