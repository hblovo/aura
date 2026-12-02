// Aura 光学互传解码 Worker：基于本地自托管 zxing-wasm，无任何外网 CDN 依赖
importScripts("/optical/vendor/zxing-reader.iife.js");

let readyPromise = null;

function ensureZXing() {
  if (!readyPromise) {
    readyPromise = ZXingWASM.prepareZXingModule({
      overrides: {
        locateFile(path, prefix) {
          if (path.endsWith(".wasm")) return "/optical/vendor/zxing_reader.wasm";
          return prefix + path;
        },
      },
      fireImmediately: true,
    });
  }
  return readyPromise;
}

self.onmessage = async (event) => {
  const msg = event.data;
  if (!msg) return;

  if (msg.type === "warmup") {
    try {
      await ensureZXing();
      self.postMessage({ type: "ready" });
    } catch (err) {
      self.postMessage({ type: "error", message: String(err && err.message ? err.message : err) });
    }
    return;
  }

  if (msg.type === "decode") {
    const start = performance.now();
    try {
      await ensureZXing();
      const imageData = new ImageData(new Uint8ClampedArray(msg.buffer), msg.width, msg.height);
      const results = await ZXingWASM.readBarcodes(imageData, {
        formats: ["QRCode"],
        tryHarder: Boolean(msg.tryHarder),
        tryRotate: true,
        tryInvert: true,
        tryDownscale: true,
        maxNumberOfSymbols: 1,
      });
      const text = results && results.length > 0 ? results[0].text : null;
      self.postMessage({
        type: "result",
        id: msg.id,
        text,
        ms: Math.round(performance.now() - start),
      });
    } catch (err) {
      self.postMessage({
        type: "result",
        id: msg.id,
        text: null,
        error: String(err && err.message ? err.message : err),
        ms: Math.round(performance.now() - start),
      });
    }
  }
};
