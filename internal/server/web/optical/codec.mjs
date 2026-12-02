// Aura 纯光学二维码互传核心协议与喷泉码编解码器（零 DOM 依赖，浏览器与 Node 测试共用）

const BASE45_ALPHABET = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ $%*+-./:";
const BASE45_DECODE = (() => {
  const table = new Int8Array(128).fill(-1);
  for (let i = 0; i < BASE45_ALPHABET.length; i++) {
    table[BASE45_ALPHABET.charCodeAt(i)] = i;
  }
  return table;
})();

const CRC32_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let k = 0; k < 8; k++) {
      c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
    table[i] = c >>> 0;
  }
  return table;
})();

export const OPTICAL_PRESETS = {
  stable: { id: "stable", label: "稳定档", blockSize: 240, fps: 8, ecc: "M", desc: "适合小屏、弱光或普通摄像头" },
  balanced: { id: "balanced", label: "均衡档", blockSize: 480, fps: 10, ecc: "L", desc: "推荐默认，兼顾速度与识别率" },
  fast: { id: "fast", label: "极速档", blockSize: 760, fps: 14, ecc: "L", desc: "适合高刷大屏与旗舰后置镜头" },
};

export const FLAG_GZIP = 0x01;
export const FLAG_ENCRYPTED = 0x02;

const FRAME_MAGIC_0 = 0x41; // 'A'
const FRAME_MAGIC_1 = 0x51; // 'Q'
const FRAME_HEADER_BYTES = 14;
const FRAME_CRC_BYTES = 4;

const ENVELOPE_PLAIN_0 = 0x41; // 'A'
const ENVELOPE_PLAIN_1 = 0x4f; // 'O'
const ENVELOPE_ENC_0 = 0x41; // 'A'
const ENVELOPE_ENC_1 = 0x45; // 'E'
const ENVELOPE_VERSION = 1;

const PBKDF2_ITERATIONS = 100000;
const SALT_BYTES = 16;
const IV_BYTES = 12;

// ==================== Base45 (RFC 9285，精确匹配 QR 字母数字模式字符集) ====================

export function encodeBase45(bytes) {
  const len = bytes.length;
  const out = [];
  for (let i = 0; i < len; i += 2) {
    if (i + 1 < len) {
      let v = (bytes[i] << 8) | bytes[i + 1];
      const c = v % 45;
      v = (v - c) / 45;
      const d = v % 45;
      const e = (v - d) / 45;
      out.push(BASE45_ALPHABET[c], BASE45_ALPHABET[d], BASE45_ALPHABET[e]);
    } else {
      const v = bytes[i];
      const c = v % 45;
      const d = (v - c) / 45;
      out.push(BASE45_ALPHABET[c], BASE45_ALPHABET[d]);
    }
  }
  return out.join("");
}

export function decodeBase45(text) {
  if (typeof text !== "string") return null;
  const len = text.length;
  if (len % 3 === 1) return null;
  const outLen = Math.floor(len / 3) * 2 + (len % 3 === 2 ? 1 : 0);
  const out = new Uint8Array(outLen);
  let oi = 0;
  for (let i = 0; i < len; i += 3) {
    const c0 = text.charCodeAt(i);
    const c1 = text.charCodeAt(i + 1);
    if (c0 >= 128 || c1 >= 128) return null;
    const v0 = BASE45_DECODE[c0];
    const v1 = BASE45_DECODE[c1];
    if (v0 < 0 || v1 < 0) return null;

    if (i + 2 < len) {
      const c2 = text.charCodeAt(i + 2);
      if (c2 >= 128) return null;
      const v2 = BASE45_DECODE[c2];
      if (v2 < 0) return null;
      const val = v0 + v1 * 45 + v2 * 2025;
      if (val > 0xffff) return null;
      out[oi++] = val >>> 8;
      out[oi++] = val & 0xff;
    } else {
      const val = v0 + v1 * 45;
      if (val > 0xff) return null;
      out[oi++] = val;
    }
  }
  return out;
}

// ==================== CRC32 & SHA-256 ====================

export function crc32(bytes, start = 0, end = bytes.length) {
  let c = 0xffffffff;
  for (let i = start; i < end; i++) {
    c = CRC32_TABLE[(c ^ bytes[i]) & 0xff] ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

export async function sha256(bytes) {
  const digest = await crypto.subtle.digest("SHA-256", bytes);
  return new Uint8Array(digest);
}

export function toHex(bytes) {
  let s = "";
  for (let i = 0; i < bytes.length; i++) {
    s += bytes[i].toString(16).padStart(2, "0");
  }
  return s;
}

function bytesEqual(a, b) {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}

// ==================== 可选 Gzip 压缩（浏览器原生 CompressionStream） ====================

async function gzipCompress(bytes) {
  if (typeof CompressionStream === "undefined") return null;
  try {
    const cs = new CompressionStream("gzip");
    const writer = cs.writable.getWriter();
    const writePromise = writer.write(bytes).then(() => writer.close());
    const buf = await new Response(cs.readable).arrayBuffer();
    await writePromise;
    return new Uint8Array(buf);
  } catch {
    return null;
  }
}

async function gzipDecompress(bytes) {
  if (typeof DecompressionStream === "undefined") {
    throw new Error("当前浏览器不支持 gzip 解压（DecompressionStream）");
  }
  const ds = new DecompressionStream("gzip");
  const writer = ds.writable.getWriter();
  const writePromise = writer.write(bytes).then(() => writer.close());
  const buf = await new Response(ds.readable).arrayBuffer();
  await writePromise;
  return new Uint8Array(buf);
}

// ==================== 可选 AES-GCM 端到端口令加密 ====================

async function deriveAesKey(passphrase, salt, usages) {
  const enc = new TextEncoder();
  const keyMaterial = await crypto.subtle.importKey(
    "raw",
    enc.encode(passphrase),
    "PBKDF2",
    false,
    ["deriveKey"],
  );
  return crypto.subtle.deriveKey(
    { name: "PBKDF2", salt, iterations: PBKDF2_ITERATIONS, hash: "SHA-256" },
    keyMaterial,
    { name: "AES-GCM", length: 256 },
    false,
    usages,
  );
}

async function encryptEnvelope(plainBytes, passphrase) {
  const salt = crypto.getRandomValues(new Uint8Array(SALT_BYTES));
  const iv = crypto.getRandomValues(new Uint8Array(IV_BYTES));
  const key = await deriveAesKey(passphrase, salt, ["encrypt"]);
  const cipherBuf = await crypto.subtle.encrypt({ name: "AES-GCM", iv }, key, plainBytes);
  const cipher = new Uint8Array(cipherBuf);

  const out = new Uint8Array(4 + SALT_BYTES + IV_BYTES + cipher.length);
  out[0] = ENVELOPE_ENC_0;
  out[1] = ENVELOPE_ENC_1;
  out[2] = ENVELOPE_VERSION;
  out[3] = FLAG_ENCRYPTED;
  out.set(salt, 4);
  out.set(iv, 4 + SALT_BYTES);
  out.set(cipher, 4 + SALT_BYTES + IV_BYTES);
  return out;
}

async function decryptEnvelope(encBytes, passphrase) {
  if (encBytes.length < 4 + SALT_BYTES + IV_BYTES + 16) {
    throw new Error("加密载荷长度异常");
  }
  const salt = encBytes.subarray(4, 4 + SALT_BYTES);
  const iv = encBytes.subarray(4 + SALT_BYTES, 4 + SALT_BYTES + IV_BYTES);
  const cipher = encBytes.subarray(4 + SALT_BYTES + IV_BYTES);
  const key = await deriveAesKey(passphrase, salt, ["decrypt"]);
  try {
    const plainBuf = await crypto.subtle.decrypt({ name: "AES-GCM", iv }, key, cipher);
    return new Uint8Array(plainBuf);
  } catch {
    const err = new Error("解密失败：口令错误或数据已损坏");
    err.code = "WRONG_PASSPHRASE";
    throw err;
  }
}

// ==================== 文件载荷封包 / 解包 ====================

export async function packPayload({ filename, mime = "application/octet-stream", bytes, passphrase = "" }) {
  const raw = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  const hash = await sha256(raw);

  // 仅当压缩至少节省 4% 体积时启用 gzip，自动跳过已压缩格式（如 JPEG/PNG/ZIP）
  let body = raw;
  let flags = 0;
  if (raw.length >= 64) {
    const compressed = await gzipCompress(raw);
    if (compressed && compressed.length < raw.length * 0.96) {
      body = compressed;
      flags |= FLAG_GZIP;
    }
  }

  const encoder = new TextEncoder();
  const nameBytes = encoder.encode((filename || "file.bin").slice(0, 512));
  const mimeBytes = encoder.encode((mime || "application/octet-stream").slice(0, 128));

  const headerLen = 2 + 1 + 1 + 4 + 32 + 2 + nameBytes.length + 1 + mimeBytes.length;
  const plain = new Uint8Array(headerLen + body.length);
  const view = new DataView(plain.buffer);
  let off = 0;

  plain[off++] = ENVELOPE_PLAIN_0;
  plain[off++] = ENVELOPE_PLAIN_1;
  plain[off++] = ENVELOPE_VERSION;
  plain[off++] = flags;
  view.setUint32(off, raw.length >>> 0, false);
  off += 4;
  plain.set(hash, off);
  off += 32;
  view.setUint16(off, nameBytes.length, false);
  off += 2;
  plain.set(nameBytes, off);
  off += nameBytes.length;
  plain[off++] = mimeBytes.length;
  plain.set(mimeBytes, off);
  off += mimeBytes.length;
  plain.set(body, off);

  const trimmedPass = (passphrase || "").trim();
  const finalPayload = trimmedPass ? await encryptEnvelope(plain, trimmedPass) : plain;

  return {
    payload: finalPayload,
    originalSize: raw.length,
    packedSize: finalPayload.length,
    compressed: (flags & FLAG_GZIP) !== 0,
    encrypted: Boolean(trimmedPass),
    sha256Hex: toHex(hash),
  };
}

export function inspectEnvelope(payload) {
  if (!(payload instanceof Uint8Array) || payload.length < 4) {
    return { valid: false, encrypted: false };
  }
  if (payload[0] === ENVELOPE_ENC_0 && payload[1] === ENVELOPE_ENC_1 && payload[2] === ENVELOPE_VERSION) {
    return { valid: true, encrypted: true };
  }
  if (payload[0] === ENVELOPE_PLAIN_0 && payload[1] === ENVELOPE_PLAIN_1 && payload[2] === ENVELOPE_VERSION) {
    return { valid: true, encrypted: false };
  }
  return { valid: false, encrypted: false };
}

export async function unpackPayload(payload, passphrase = "") {
  const info = inspectEnvelope(payload);
  if (!info.valid) {
    throw new Error("无效的 Aura 光学文件载荷头");
  }

  let plain = payload;
  let encrypted = false;
  if (info.encrypted) {
    encrypted = true;
    const trimmedPass = (passphrase || "").trim();
    if (!trimmedPass) {
      const err = new Error("该文件已启用端到端口令加密，请输入口令解锁");
      err.code = "PASSPHRASE_REQUIRED";
      throw err;
    }
    plain = await decryptEnvelope(payload, trimmedPass);
    if (plain.length < 43 || plain[0] !== ENVELOPE_PLAIN_0 || plain[1] !== ENVELOPE_PLAIN_1) {
      const err = new Error("解密后载荷校验失败");
      err.code = "WRONG_PASSPHRASE";
      throw err;
    }
  }

  const view = new DataView(plain.buffer, plain.byteOffset, plain.byteLength);
  let off = 3;
  const flags = plain[off++];
  const originalSize = view.getUint32(off, false);
  off += 4;
  const expectedHash = plain.subarray(off, off + 32);
  off += 32;
  const nameLen = view.getUint16(off, false);
  off += 2;
  if (off + nameLen + 1 > plain.length) throw new Error("文件名长度越界");
  const decoder = new TextDecoder();
  const filename = decoder.decode(plain.subarray(off, off + nameLen));
  off += nameLen;
  const mimeLen = plain[off++];
  if (off + mimeLen > plain.length) throw new Error("MIME 长度越界");
  const mime = decoder.decode(plain.subarray(off, off + mimeLen));
  off += mimeLen;
  const body = plain.subarray(off);

  const compressed = (flags & FLAG_GZIP) !== 0;
  const raw = compressed ? await gzipDecompress(body) : new Uint8Array(body);

  if (raw.length !== originalSize) {
    throw new Error(`还原文件大小不匹配（期望 ${originalSize} B，实际 ${raw.length} B）`);
  }
  const actualHash = await sha256(raw);
  if (!bytesEqual(actualHash, expectedHash)) {
    throw new Error("SHA-256 完整性校验失败");
  }

  return {
    filename,
    mime,
    size: raw.length,
    bytes: raw,
    compressed,
    encrypted,
    sha256Hex: toHex(actualHash),
  };
}

// ==================== 系统化 Luby Transform (LT) 喷泉码 ====================

function mulberry32(seed) {
  let a = seed >>> 0;
  return function next() {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const solitonCdfCache = new Map();

// Robust Soliton 分布（带轻量 degree-1 保底，防止小 K 值时 peeling 停滞）
function getSolitonCDF(K) {
  if (solitonCdfCache.has(K)) return solitonCdfCache.get(K);
  if (K <= 1) {
    const cdf = new Float64Array([1]);
    solitonCdfCache.set(K, cdf);
    return cdf;
  }

  const c = 0.08;
  const delta = 0.05;
  const R = Math.max(1, c * Math.log(K / delta) * Math.sqrt(K));
  const spike = Math.max(1, Math.min(K, Math.floor(K / R)));

  const weights = new Float64Array(K);
  // Ideal Soliton
  weights[0] = 1 / K;
  for (let d = 2; d <= K; d++) {
    weights[d - 1] = 1 / (d * (d - 1));
  }
  // Robust augmentation
  for (let d = 1; d < spike; d++) {
    weights[d - 1] += R / (d * K);
  }
  if (spike <= K) {
    weights[spike - 1] += (R * Math.log(R / delta)) / K;
  }
  // 保底 degree-1 权重，确保任意窗口丢帧后仍能持续触发涟漪解码
  weights[0] += 0.06;

  let sum = 0;
  for (let i = 0; i < K; i++) sum += weights[i];
  const cdf = new Float64Array(K);
  let acc = 0;
  for (let i = 0; i < K; i++) {
    acc += weights[i] / sum;
    cdf[i] = acc;
  }
  cdf[K - 1] = 1;

  if (solitonCdfCache.size > 64) solitonCdfCache.clear();
  solitonCdfCache.set(K, cdf);
  return cdf;
}

function sampleDegree(K, rng) {
  if (K <= 1) return 1;
  const cdf = getSolitonCDF(K);
  const u = rng();
  let lo = 0;
  let hi = K - 1;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (cdf[mid] < u) lo = mid + 1;
    else hi = mid;
  }
  return lo + 1;
}

export function pickBlockIndices(blockCount, sessionId, seq) {
  // 前 K 帧采用系统码直发，零丢帧时可 0% 冗余瞬间完成
  if (seq < blockCount) {
    return [seq];
  }
  const seed = (Math.imul(sessionId ^ 0x5bf03635, 0x27d4eb2d) ^ Math.imul((seq + 1) >>> 0, 0x9e3779b1)) >>> 0;
  const rng = mulberry32(seed);
  const degree = sampleDegree(blockCount, rng);
  if (degree >= blockCount) {
    const all = new Array(blockCount);
    for (let i = 0; i < blockCount; i++) all[i] = i;
    return all;
  }
  const picked = new Set();
  while (picked.size < degree) {
    picked.add(Math.floor(rng() * blockCount));
  }
  return Array.from(picked);
}

function xorInto(target, source) {
  for (let i = 0; i < target.length; i++) {
    target[i] ^= source[i];
  }
}

// ==================== 二进制水滴帧封包 / 解包（外层 Base45） ====================

const FRAME_BASE45_PREFIX = encodeBase45(new Uint8Array([FRAME_MAGIC_0, FRAME_MAGIC_1]));

export function encodeDropletFrame({ sessionId, totalBytes, blockSize, seq, data }) {
  const frame = new Uint8Array(FRAME_HEADER_BYTES + blockSize + FRAME_CRC_BYTES);
  const view = new DataView(frame.buffer);
  frame[0] = FRAME_MAGIC_0;
  frame[1] = FRAME_MAGIC_1;
  view.setUint16(2, sessionId & 0xffff, false);
  view.setUint32(4, totalBytes >>> 0, false);
  view.setUint16(8, blockSize & 0xffff, false);
  view.setUint32(10, seq >>> 0, false);
  frame.set(data, FRAME_HEADER_BYTES);
  const checksum = crc32(frame, 0, FRAME_HEADER_BYTES + blockSize);
  view.setUint32(FRAME_HEADER_BYTES + blockSize, checksum, false);
  return encodeBase45(frame);
}

export function decodeDropletFrame(text) {
  if (typeof text !== "string" || !text.startsWith(FRAME_BASE45_PREFIX)) return null;
  const frame = decodeBase45(text);
  if (!frame || frame.length <= FRAME_HEADER_BYTES + FRAME_CRC_BYTES) return null;
  if (frame[0] !== FRAME_MAGIC_0 || frame[1] !== FRAME_MAGIC_1) return null;

  const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength);
  const sessionId = view.getUint16(2, false);
  const totalBytes = view.getUint32(4, false);
  const blockSize = view.getUint16(8, false);
  const seq = view.getUint32(10, false);

  if (totalBytes === 0 || blockSize === 0) return null;
  if (frame.length !== FRAME_HEADER_BYTES + blockSize + FRAME_CRC_BYTES) return null;

  const expectedCrc = view.getUint32(FRAME_HEADER_BYTES + blockSize, false);
  const actualCrc = crc32(frame, 0, FRAME_HEADER_BYTES + blockSize);
  if (actualCrc !== expectedCrc) return null;

  const blockCount = Math.ceil(totalBytes / blockSize);
  if (blockCount <= 0 || blockCount > 65535) return null;

  const data = new Uint8Array(frame.subarray(FRAME_HEADER_BYTES, FRAME_HEADER_BYTES + blockSize));
  return { sessionId, totalBytes, blockSize, blockCount, seq, data };
}

// ==================== 喷泉编码器 / 解码器 ====================

export class LubyEncoder {
  constructor(payload, blockSize = 480, sessionId = null) {
    this.payload = payload instanceof Uint8Array ? payload : new Uint8Array(payload);
    this.totalBytes = this.payload.length;
    // 小文件自动收窄 blockSize，生成更稀疏、一扫即得的低版本二维码
    this.blockSize = Math.max(16, Math.min(blockSize, this.totalBytes || 16));
    this.blockCount = Math.max(1, Math.ceil(this.totalBytes / this.blockSize));
    if (sessionId === null || sessionId === undefined) {
      const rand = new Uint16Array(1);
      crypto.getRandomValues(rand);
      this.sessionId = rand[0] || 1;
    } else {
      this.sessionId = sessionId & 0xffff;
    }
    this.seq = 0;

    // 预切分固定大小的源块（末块 0 填充），加速实时 XOR
    this.blocks = new Array(this.blockCount);
    for (let i = 0; i < this.blockCount; i++) {
      const slice = new Uint8Array(this.blockSize);
      const start = i * this.blockSize;
      const end = Math.min(start + this.blockSize, this.totalBytes);
      slice.set(this.payload.subarray(start, end), 0);
      this.blocks[i] = slice;
    }
  }

  nextDroplet() {
    const seq = this.seq++;
    const indices = pickBlockIndices(this.blockCount, this.sessionId, seq);
    const data = new Uint8Array(this.blockSize);
    if (indices.length === 1) {
      data.set(this.blocks[indices[0]]);
    } else {
      for (let i = 0; i < indices.length; i++) {
        xorInto(data, this.blocks[indices[i]]);
      }
    }
    const text = encodeDropletFrame({
      sessionId: this.sessionId,
      totalBytes: this.totalBytes,
      blockSize: this.blockSize,
      seq,
      data,
    });
    return { seq, degree: indices.length, text };
  }
}

export class LubyDecoder {
  constructor() {
    this.reset();
  }

  reset() {
    this.sessionId = null;
    this.totalBytes = 0;
    this.blockSize = 0;
    this.blockCount = 0;
    this.solved = [];
    this.solvedCount = 0;
    this.blockToPending = [];
    this.pendingCount = 0;
    this.seenSeqs = new Set();
    this.receivedFrames = 0;
    this.duplicateFrames = 0;
    this.completedPayload = null;
  }

  initSession(frame) {
    this.reset();
    this.sessionId = frame.sessionId;
    this.totalBytes = frame.totalBytes;
    this.blockSize = frame.blockSize;
    this.blockCount = frame.blockCount;
    this.solved = new Array(frame.blockCount).fill(null);
    this.blockToPending = Array.from({ length: frame.blockCount }, () => new Set());
  }

  feedText(text) {
    const frame = decodeDropletFrame(text);
    if (!frame) return { accepted: false, reason: "invalid_frame" };
    return this.feedFrame(frame);
  }

  feedFrame(frame) {
    if (this.completedPayload) {
      return { accepted: false, reason: "already_done", done: true };
    }
    if (this.sessionId === null) {
      this.initSession(frame);
    } else if (
      frame.sessionId !== this.sessionId ||
      frame.totalBytes !== this.totalBytes ||
      frame.blockSize !== this.blockSize
    ) {
      // 检测到新一轮传输会话，自动切换会话
      this.initSession(frame);
    }

    if (this.seenSeqs.has(frame.seq)) {
      this.duplicateFrames++;
      return { accepted: false, reason: "duplicate", done: false };
    }
    this.seenSeqs.add(frame.seq);
    this.receivedFrames++;

    const indices = new Set(pickBlockIndices(this.blockCount, this.sessionId, frame.seq));
    const data = new Uint8Array(frame.data);

    // 消去已知块
    for (const idx of Array.from(indices)) {
      if (this.solved[idx] !== null) {
        xorInto(data, this.solved[idx]);
        indices.delete(idx);
      }
    }

    const ripple = [];
    if (indices.size === 1) {
      const onlyIdx = indices.values().next().value;
      ripple.push({ idx: onlyIdx, data });
    } else if (indices.size > 1) {
      const eq = { indices, data };
      for (const idx of indices) {
        this.blockToPending[idx].add(eq);
      }
      this.pendingCount++;
    }

    // 置信传播涟漪消元
    while (ripple.length > 0 && this.solvedCount < this.blockCount) {
      const { idx, data: blockData } = ripple.pop();
      if (this.solved[idx] !== null) continue;
      this.solved[idx] = blockData;
      this.solvedCount++;

      const dependents = this.blockToPending[idx];
      this.blockToPending[idx] = new Set();
      for (const eq of dependents) {
        if (!eq.indices.has(idx)) continue;
        xorInto(eq.data, blockData);
        eq.indices.delete(idx);
        if (eq.indices.size === 1) {
          const nextIdx = eq.indices.values().next().value;
          this.blockToPending[nextIdx].delete(eq);
          this.pendingCount--;
          ripple.push({ idx: nextIdx, data: eq.data });
        } else if (eq.indices.size === 0) {
          this.pendingCount--;
        }
      }
    }

    const done = this.solvedCount === this.blockCount;
    if (done) {
      const assembled = new Uint8Array(this.totalBytes);
      let off = 0;
      for (let i = 0; i < this.blockCount; i++) {
        const take = Math.min(this.blockSize, this.totalBytes - off);
        assembled.set(this.solved[i].subarray(0, take), off);
        off += take;
      }
      this.completedPayload = assembled;
    }

    return {
      accepted: true,
      done,
      sessionId: this.sessionId,
      solvedCount: this.solvedCount,
      blockCount: this.blockCount,
      pendingCount: this.pendingCount,
      receivedFrames: this.receivedFrames,
      progress: this.blockCount > 0 ? this.solvedCount / this.blockCount : 0,
    };
  }

  // 返回每个分块的当前状态：0=未收集，1=在待消元喷泉方程中，2=已完全解出
  getBlockStates() {
    const states = new Uint8Array(this.blockCount);
    for (let i = 0; i < this.blockCount; i++) {
      if (this.solved[i] !== null) states[i] = 2;
      else if (this.blockToPending[i].size > 0) states[i] = 1;
    }
    return states;
  }
}
