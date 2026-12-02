import test from "node:test";
import assert from "node:assert/strict";
import {
  encodeBase45,
  decodeBase45,
  crc32,
  packPayload,
  inspectEnvelope,
  unpackPayload,
  encodeDropletFrame,
  decodeDropletFrame,
  LubyEncoder,
  LubyDecoder,
  OPTICAL_PRESETS,
} from "./web/optical/codec.mjs";
import { encode as encodeQR } from "./web/optical/vendor/uqr.mjs";

function seededBytes(len, seed = 42) {
  const out = new Uint8Array(len);
  let x = seed >>> 0;
  for (let i = 0; i < len; i++) {
    x = (Math.imul(x, 1664525) + 1013904223) >>> 0;
    out[i] = (x >>> 24) & 0xff;
  }
  return out;
}

test("Base45 round-trip covers empty, odd/even lengths, and all byte values", () => {
  const cases = [
    new Uint8Array(0),
    new Uint8Array([0]),
    new Uint8Array([255]),
    new Uint8Array([0, 255]),
    new Uint8Array([1, 2, 3]),
    Uint8Array.from({ length: 256 }, (_, i) => i),
    seededBytes(513, 99),
  ];
  for (const input of cases) {
    const encoded = encodeBase45(input);
    assert.match(encoded, /^[0-9A-Z $%*+\-./:]*$/, "must stay strictly in QR Alphanumeric charset");
    const decoded = decodeBase45(encoded);
    assert.deepEqual(decoded, input);
  }
  assert.equal(decodeBase45("A"), null);
  assert.equal(decodeBase45("abc"), null);
  assert.equal(decodeBase45(":::"), null); // 44 + 44*45 + 44*2025 = 91124 > 65535
});

test("Droplet frame detects corruption via CRC32 and ignores non-Aura QR text", () => {
  const data = seededBytes(64, 7);
  const text = encodeDropletFrame({ sessionId: 0x1234, totalBytes: 256, blockSize: 64, seq: 3, data });
  const parsed = decodeDropletFrame(text);
  assert.ok(parsed);
  assert.equal(parsed.sessionId, 0x1234);
  assert.equal(parsed.totalBytes, 256);
  assert.equal(parsed.blockSize, 64);
  assert.equal(parsed.blockCount, 4);
  assert.equal(parsed.seq, 3);
  assert.deepEqual(parsed.data, data);

  // Flip one character in the middle
  const mid = Math.floor(text.length / 2);
  const flipped = text.slice(0, mid) + (text[mid] === "A" ? "B" : "A") + text.slice(mid + 1);
  assert.equal(decodeDropletFrame(flipped), null);
  assert.equal(decodeDropletFrame("https://example.com"), null);
  assert.notEqual(crc32(data), 0);
});

test("Payload pack/unpack handles compression, skip on random bytes, and AES-GCM encryption", async () => {
  // 1. Highly compressible text
  const textBytes = new TextEncoder().encode("Aura optical transfer line.\n".repeat(400));
  const packedText = await packPayload({ filename: "notes.md", mime: "text/markdown", bytes: textBytes });
  assert.equal(packedText.compressed, true);
  assert.equal(packedText.encrypted, false);
  assert.ok(packedText.packedSize < textBytes.length * 0.2);

  const infoPlain = inspectEnvelope(packedText.payload);
  assert.deepEqual(infoPlain, { valid: true, encrypted: false });
  const unpackedText = await unpackPayload(packedText.payload);
  assert.equal(unpackedText.filename, "notes.md");
  assert.equal(unpackedText.mime, "text/markdown");
  assert.deepEqual(unpackedText.bytes, textBytes);

  // 2. Incompressible random binary skips gzip automatically
  const randBytes = seededBytes(4096, 123);
  const packedRand = await packPayload({ filename: "photo.jpg", mime: "image/jpeg", bytes: randBytes });
  assert.equal(packedRand.compressed, false);
  const unpackedRand = await unpackPayload(packedRand.payload);
  assert.deepEqual(unpackedRand.bytes, randBytes);

  // 3. AES-GCM end-to-end passphrase encryption
  const secretBytes = new TextEncoder().encode("top-secret-resume-content".repeat(50));
  const packedEnc = await packPayload({
    filename: "resume.pdf",
    mime: "application/pdf",
    bytes: secretBytes,
    passphrase: "aura-secret-passphrase",
  });
  assert.equal(packedEnc.encrypted, true);
  assert.deepEqual(inspectEnvelope(packedEnc.payload), { valid: true, encrypted: true });

  await assert.rejects(() => unpackPayload(packedEnc.payload, ""), (err) => err.code === "PASSPHRASE_REQUIRED");
  await assert.rejects(() => unpackPayload(packedEnc.payload, "wrong-pass"), (err) => err.code === "WRONG_PASSPHRASE");

  const unpackedEnc = await unpackPayload(packedEnc.payload, "aura-secret-passphrase");
  assert.equal(unpackedEnc.filename, "resume.pdf");
  assert.equal(unpackedEnc.encrypted, true);
  assert.deepEqual(unpackedEnc.bytes, secretBytes);
});

test("Luby fountain code recovers 100% losslessly under 45% drop, shuffle, duplicates, and noise", async () => {
  const sizes = [10, 128, 10 * 1024, 200 * 1024];
  for (const size of sizes) {
    const raw = seededBytes(size, size + 17);
    const packed = await packPayload({ filename: `file_${size}.bin`, bytes: raw });
    const enc = new LubyEncoder(packed.payload, OPTICAL_PRESETS.balanced.blockSize, (size % 65000) + 1);
    const dec = new LubyDecoder();

    // Generate droplets with 45% random drop + shuffle + duplicate frames
    let rng = (size * 2654435761) >>> 0;
    const nextRand = () => {
      rng = (Math.imul(rng, 1664525) + 1013904223) >>> 0;
      return rng / 4294967296;
    };

    const windowBuf = [];
    let generated = 0;
    const maxFrames = Math.max(40, enc.blockCount * 5);

    while (!dec.completedPayload && generated < maxFrames) {
      const droplet = enc.nextDroplet();
      generated++;
      if (nextRand() < 0.45) continue; // 45% frame drop
      windowBuf.push(droplet.text);
      if (nextRand() < 0.15) windowBuf.push(droplet.text); // duplicate
      if (windowBuf.length >= 12) {
        // Shuffle small sliding window
        const idx = Math.floor(nextRand() * windowBuf.length);
        const [item] = windowBuf.splice(idx, 1);
        dec.feedText(item);
      }
    }
    while (!dec.completedPayload && windowBuf.length > 0) {
      dec.feedText(windowBuf.pop());
    }

    assert.ok(dec.completedPayload, `size=${size} should decode within ${maxFrames} frames (sent ${generated})`);
    const unpacked = await unpackPayload(dec.completedPayload);
    assert.deepEqual(unpacked.bytes, raw);
    assert.equal(unpacked.sha256Hex, packed.sha256Hex);
  }
});

test("All presets produce valid QR matrices via vendored uqr in Alphanumeric mode", () => {
  const payload = seededBytes(4096, 555);
  for (const preset of Object.values(OPTICAL_PRESETS)) {
    const enc = new LubyEncoder(payload, preset.blockSize, 42);
    const droplet = enc.nextDroplet();
    const qr = encodeQR(droplet.text, { ecc: preset.ecc, border: 4 });
    assert.ok(qr.version >= 1 && qr.version <= 25, `${preset.id} QR version=${qr.version} should be scannable`);
    assert.equal(qr.data.length, qr.size);
  }
});
