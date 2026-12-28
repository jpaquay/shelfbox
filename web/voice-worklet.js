class ShelfBoxPCMProcessor extends AudioWorkletProcessor {
  process(inputs) {
    const ch = inputs[0]?.[0];
    if (ch && ch.length) {
      this.port.postMessage(ch);
    }
    return true;
  }
}

registerProcessor('shelfbox-pcm-processor', ShelfBoxPCMProcessor);
