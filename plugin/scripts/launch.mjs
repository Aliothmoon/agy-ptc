#!/usr/bin/env node
import { execFile, execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import {
  accessSync,
  chmodSync,
  closeSync,
  constants as fsConstants,
  existsSync,
  mkdirSync,
  openSync,
  readdirSync,
  readFileSync,
  realpathSync,
  renameSync,
  statSync,
  unlinkSync,
  writeFileSync,
  writeSync,
} from "node:fs";
import { homedir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { gunzipSync, inflateRawSync } from "node:zlib";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const pluginRoot = path.resolve(__dirname, "..");
const binName = process.platform === "win32" ? "agy-ptc.exe" : "agy-ptc";

function readManifestMeta() {
  try {
    const raw = readFileSync(path.join(pluginRoot, "plugin.json"), "utf8");
    const m = JSON.parse(raw);
    return {
      version: typeof m.version === "string" ? m.version.trim() : "",
      repository:
        typeof m.repository === "string" && m.repository.trim()
          ? m.repository.trim().replace(/\.git$/i, "").replace(/\/+$/, "")
          : "https://github.com/Aliothmoon/agy-ptc",
    };
  } catch {
    return { version: "", repository: "https://github.com/Aliothmoon/agy-ptc" };
  }
}

export function resolveDataDir(cliArgs = []) {
  for (let i = 0; i < cliArgs.length; i++) {
    if (cliArgs[i] === "--data-dir" && cliArgs[i + 1]) {
      return cliArgs[i + 1];
    }
    if (cliArgs[i].startsWith("--data-dir=")) {
      return cliArgs[i].slice("--data-dir=".length);
    }
  }
  const envData = (process.env.PLUGIN_DATA || "").trim();
  if (envData) return envData;

  const home = homedir();
  const candidates = [
    path.join(home, ".gemini", "antigravity-cli", "plugin_data", "agy-ptc"),
    path.join(home, ".gemini", "antigravity", "plugin_data", "agy-ptc"),
    path.join(home, ".gemini", "config", "plugin_data", "agy-ptc"),
  ];
  for (const dir of candidates) {
    if (isExecutableFile(path.join(dir, "bin", binName))) return dir;
  }
  for (const dir of candidates) {
    try {
      if (statSync(dir).isDirectory()) return dir;
    } catch {}
  }
  return candidates[0];
}

function isExecutableFile(p) {
  try {
    if (!statSync(p).isFile()) return false;
    if (process.platform !== "win32") {
      accessSync(p, fsConstants.X_OK);
    }
    return true;
  } catch {
    return false;
  }
}

function findOnPath(exeName) {
  if (process.env.AGY_PTC_SKIP_PATH === "1") return "";
  return searchPath(exeName);
}

function searchPath(exeName) {
  const pathEnv = process.env.PATH || process.env.Path || "";
  for (const rawDir of pathEnv.split(path.delimiter)) {
    const dir = rawDir.trim().replace(/^"|"$/g, "");
    if (!path.isAbsolute(dir)) continue; // never run a binary from the current directory
    const cand = path.join(dir, exeName);
    if (isExecutableFile(cand)) return cand;
  }
  return "";
}

// True when version a (x.y.z) is older than b, or a is not a version.
export function isOlderVersion(a, b) {
  const parse = (v) => /^v?(\d+)\.(\d+)\.(\d+)(-[\w.]+)?/.exec(String(v).trim());
  const x = parse(a);
  const y = parse(b);
  if (!y) return false;
  if (!x) return true;
  for (let i = 1; i <= 3; i++) {
    if (Number(x[i]) !== Number(y[i])) return Number(x[i]) < Number(y[i]);
  }
  return Boolean(x[4]) && !y[4];
}

const pathVersionCache = new Map(); // "path|mtime:size" -> version

function binaryVersion(binPath) {
  const key = `${binPath}|${statSignature(binPath)}`;
  if (!pathVersionCache.has(key)) {
    let version = "";
    try {
      const out = execFileSync(binPath, ["version"], {
        encoding: "utf8",
        timeout: 5000,
        windowsHide: true,
        stdio: ["ignore", "pipe", "ignore"],
      });
      version = /\bv?(\d+\.\d+\.\d+\S*)/.exec(out)?.[1] ?? "";
    } catch {}
    pathVersionCache.set(key, version);
  }
  return pathVersionCache.get(key);
}

// Returns { path, stale }. path is immediately usable ("" when Marketplace first-run bootstrap is needed);
// stale marks a binary older than plugin.json (PLUGIN_DATA by its .version stamp, PATH by `agy-ptc version`):
// serve it now, refresh PLUGIN_DATA in the background. probePath: false skips running the PATH binary.
function resolveBinary(dataDir, { probePath = true } = {}) {
  if (process.env.AGY_PTC_BIN && isExecutableFile(process.env.AGY_PTC_BIN)) {
    return { path: process.env.AGY_PTC_BIN, stale: false };
  }
  if (process.env.AGY_PTC_SKIP_LOCAL !== "1") {
    const localCandidates = [
      path.join(__dirname, binName),
      path.resolve(__dirname, "..", "..", binName),
    ];
    for (const candidate of localCandidates) {
      if (isExecutableFile(candidate)) {
        return { path: candidate, stale: false };
      }
    }
  }

  const { version: manifestVer } = readManifestMeta();
  const dataBin = path.join(dataDir, "bin", binName);
  if (isExecutableFile(dataBin)) {
    let stampedVer = "";
    try {
      stampedVer = readFileSync(path.join(dataDir, "bin", ".version"), "utf8").trim();
    } catch {}
    return { path: dataBin, stale: Boolean(manifestVer) && stampedVer !== manifestVer };
  }

  const pathBin = findOnPath(binName);
  const stale = Boolean(pathBin && manifestVer && probePath) && isOlderVersion(binaryVersion(pathBin), manifestVer);
  return { path: pathBin, stale };
}

function resolveExistingBinary(dataDir) {
  return resolveBinary(dataDir, { probePath: false }).path;
}

function mapPlatformTarget() {
  const osMap = { win32: "windows", darwin: "darwin", linux: "linux" };
  const archMap = { x64: "amd64", arm64: "arm64" };
  const osName = osMap[process.platform];
  const archName = archMap[process.arch];
  if (!osName || !archName) {
    throw new Error(`unsupported platform ${process.platform}/${process.arch}`);
  }
  const ext = osName === "windows" ? ".zip" : ".tar.gz";
  return { osName, archName, ext };
}

function parseChecksumForAsset(checksumsText, assetName) {
  for (const rawLine of checksumsText.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    const m = /^([0-9a-fA-F]{64})\s+\*?(.+)$/.exec(line);
    if (!m) continue;
    const file = path.posix.basename(m[2].trim().replace(/\\/g, "/"));
    if (file === assetName) {
      return m[1].toLowerCase();
    }
  }
  return "";
}

function extractBinaryFromZip(buf, targetBaseName) {
  const minEOCD = 22;
  const maxComment = 65535;
  let eocd = -1;
  for (let i = buf.length - minEOCD; i >= Math.max(0, buf.length - minEOCD - maxComment); i--) {
    if (buf.readUInt32LE(i) === 0x06054b50 && buf.readUInt16LE(i + 20) === buf.length - i - minEOCD) {
      eocd = i;
      break;
    }
  }
  if (eocd < 0) {
    throw new Error("invalid zip archive (missing EOCD)");
  }
  const totalEntries = buf.readUInt16LE(eocd + 10);
  let ptr = buf.readUInt32LE(eocd + 16);
  for (let idx = 0; idx < totalEntries && ptr + 46 <= buf.length; idx++) {
    if (buf.readUInt32LE(ptr) !== 0x02014b50) {
      throw new Error("invalid zip central directory header");
    }
    const method = buf.readUInt16LE(ptr + 10);
    const compSize = buf.readUInt32LE(ptr + 20);
    const uncompSize = buf.readUInt32LE(ptr + 24);
    const nameLen = buf.readUInt16LE(ptr + 28);
    const extraLen = buf.readUInt16LE(ptr + 30);
    const commentLen = buf.readUInt16LE(ptr + 32);
    const localOffset = buf.readUInt32LE(ptr + 42);
    const entryName = buf.subarray(ptr + 46, ptr + 46 + nameLen).toString("utf8").replace(/\\/g, "/");
    ptr += 46 + nameLen + extraLen + commentLen;

    const normalized = entryName.replace(/^\.\//, "");
    if (normalized === targetBaseName || (!normalized.includes("/") && path.posix.basename(normalized) === targetBaseName)) {
      if (localOffset + 30 > buf.length || buf.readUInt32LE(localOffset) !== 0x04034b50) {
        throw new Error("invalid zip local file header");
      }
      const lNameLen = buf.readUInt16LE(localOffset + 26);
      const lExtraLen = buf.readUInt16LE(localOffset + 28);
      const dataStart = localOffset + 30 + lNameLen + lExtraLen;
      const compSlice = buf.subarray(dataStart, dataStart + compSize);
      let out;
      if (method === 0) {
        out = Buffer.from(compSlice);
      } else if (method === 8) {
        out = inflateRawSync(compSlice);
      } else {
        throw new Error(`unsupported zip compression method ${method}`);
      }
      if (out.length !== uncompSize) {
        throw new Error(`zip size mismatch (${out.length} != ${uncompSize})`);
      }
      return out;
    }
  }
  throw new Error(`${targetBaseName} not found in zip archive`);
}

function extractBinaryFromTarGz(buf, targetBaseName) {
  const tar = gunzipSync(buf);
  let off = 0;
  while (off + 512 <= tar.length) {
    const hdr = tar.subarray(off, off + 512);
    if (hdr.every((b) => b === 0)) break;

    const rawName = hdr.subarray(0, 100).toString("utf8").replace(/\0.*$/, "");
    const prefix = hdr.subarray(345, 500).toString("utf8").replace(/\0.*$/, "");
    const sizeStr = hdr.subarray(124, 136).toString("ascii").replace(/\0.*$/, "").trim();
    const size = sizeStr ? parseInt(sizeStr, 8) : 0;
    const typeFlag = hdr[156];
    const dataStart = off + 512;
    const fullName = (prefix ? `${prefix}/${rawName}` : rawName).replace(/^\.\//, "");

    if ((typeFlag === 0 || typeFlag === 0x30) && fullName === targetBaseName) {
      return Buffer.from(tar.subarray(dataStart, dataStart + size));
    }
    off = dataStart + Math.ceil(size / 512) * 512;
  }
  throw new Error(`${targetBaseName} not found in tar.gz archive`);
}

// Node's fetch ignores proxy variables unless NODE_USE_ENV_PROXY is supported and set; curl always honors them and NO_PROXY.
export function proxyConfigured(url, env = process.env) {
  const names = url.startsWith("https:") ? ["https_proxy", "HTTPS_PROXY"] : ["http_proxy"];
  return [...names, "all_proxy", "ALL_PROXY"].some((k) => (env[k] || "").trim() !== "");
}

function curlBuffer(curlBin, url, timeoutMs) {
  // -q: a user's .curlrc must not relax TLS checks for a binary download.
  const args = ["-q", "-fsSL", "--connect-timeout", "10", "--max-time", String(Math.ceil(timeoutMs / 1000))];
  if (url.startsWith("https:")) args.push("--proto-redir", "=https");
  args.push("-A", "agy-ptc-plugin-bootstrap", "--", url);
  return new Promise((resolve, reject) => {
    execFile(
      curlBin,
      args,
      { encoding: "buffer", maxBuffer: 256 * 1024 * 1024, windowsHide: true },
      (err, stdout) => (err ? reject(new Error(`curl exit ${err.code ?? err.signal}`)) : resolve(stdout)),
    );
  });
}

export async function fetchBufferWithTimeout(url, timeoutMs = 60000) {
  const curlBin = proxyConfigured(url) ? searchPath(process.platform === "win32" ? "curl.exe" : "curl") : "";
  if (!curlBin) return fetchDirect(url, timeoutMs);
  const deadline = Date.now() + timeoutMs; // shared by both attempts so the bootstrap lock never goes stale mid-download
  try {
    return await curlBuffer(curlBin, url, timeoutMs);
  } catch (curlErr) {
    const left = deadline - Date.now();
    if (left < 1000) throw curlErr;
    try {
      return await fetchDirect(url, left);
    } catch (err) {
      throw new Error(`${err.message}; via proxy: ${curlErr.message}`);
    }
  }
}

async function fetchDirect(url, timeoutMs) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetch(url, {
      redirect: "follow",
      signal: ctrl.signal,
      headers: { "User-Agent": "agy-ptc-plugin-bootstrap" },
    });
    if (!res.ok) {
      throw new Error(`HTTP ${res.status} fetching ${url}`);
    }
    return Buffer.from(await res.arrayBuffer());
  } finally {
    clearTimeout(timer);
  }
}

const TRANSIENT_FS_ERRORS = new Set(["EPERM", "EBUSY", "EACCES"]);
const BOOTSTRAP_LOCK_STALE_MS = 120_000;
const BOOTSTRAP_LOCK_WAIT_MS = 150_000;

function sleepMs(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function isProcessAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err?.code === "EPERM";
  }
}

async function retryFsOp(fn, attempts = 5, baseDelayMs = 40) {
  let lastErr;
  for (let i = 0; i < attempts; i++) {
    try {
      return fn();
    } catch (err) {
      lastErr = err;
      if (!TRANSIENT_FS_ERRORS.has(err?.code) || i === attempts - 1) {
        throw err;
      }
      await sleepMs(baseDelayMs * (i + 1));
    }
  }
  throw lastErr;
}

async function writeFileAtomic(filePath, content, encoding = "utf8") {
  const dir = path.dirname(filePath);
  const tmpPath = path.join(
    dir,
    `.${path.basename(filePath)}.tmp-${process.pid}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
  );
  try {
    writeFileSync(tmpPath, content, encoding);
    await retryFsOp(() => renameSync(tmpPath, filePath));
  } catch (err) {
    try {
      unlinkSync(tmpPath);
    } catch {}
    throw err;
  }
}

function isLockFileStale(lockPath, staleMs) {
  try {
    const st = statSync(lockPath);
    const ageMs = Date.now() - st.mtimeMs;
    let parsed = null;
    try {
      parsed = JSON.parse(readFileSync(lockPath, "utf8"));
    } catch {}
    if (ageMs > staleMs) {
      return true;
    }
    if (parsed && typeof parsed === "object") {
      const pid = Number(parsed.pid);
      const ts = Number(parsed.ts);
      if (
        (Number.isFinite(ts) && Date.now() - ts > staleMs) ||
        (Number.isInteger(pid) && pid > 0 && !isProcessAlive(pid))
      ) {
        return true;
      }
      return false;
    }
    return ageMs > 5000;
  } catch {
    return false;
  }
}

function tryCreateLockFile(lockPath, token) {
  try {
    const fd = openSync(lockPath, "wx");
    try {
      writeSync(fd, `${JSON.stringify({ pid: process.pid, ts: Date.now(), token })}\n`);
    } catch (writeErr) {
      try {
        closeSync(fd);
      } catch {}
      try {
        unlinkSync(lockPath);
      } catch {}
      throw writeErr;
    }
    closeSync(fd);
  } catch (err) {
    const code = err?.code;
    if (code === "EEXIST") {
      return { release: null, permErr: null };
    }
    // On Windows, a just-unlinked lock file can briefly return EPERM/EACCES (pending delete);
    // on POSIX, EPERM/EACCES means the directory is not writable and should fail fast.
    if (process.platform === "win32" && (code === "EPERM" || code === "EACCES")) {
      return { release: null, permErr: err };
    }
    throw err;
  }

  return {
    release: async () => {
      try {
        const raw = readFileSync(lockPath, "utf8");
        const parsed = JSON.parse(raw);
        if (parsed?.token !== token) return;
        await retryFsOp(() => unlinkSync(lockPath), 10, 20);
      } catch {}
    },
    permErr: null,
  };
}

export async function acquireBootstrapLock(
  binDir,
  { staleMs = BOOTSTRAP_LOCK_STALE_MS, waitMs = BOOTSTRAP_LOCK_WAIT_MS } = {},
) {
  const lockPath = path.join(binDir, ".bootstrap.lock");
  const reclaimPath = `${lockPath}.reclaim`;
  const token = `${process.pid}-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
  const deadline = Date.now() + waitMs;
  let delayMs = 25;
  let consecutivePermErrors = 0;

  while (true) {
    const attempt = tryCreateLockFile(lockPath, token);
    if (attempt.release) return attempt.release;
    if (attempt.permErr) {
      consecutivePermErrors++;
      if (consecutivePermErrors >= 8) {
        throw attempt.permErr;
      }
    } else {
      consecutivePermErrors = 0;
    }

    if (isLockFileStale(lockPath, staleMs)) {
      let reclaimFd = -1;
      try {
        reclaimFd = openSync(reclaimPath, "wx");
      } catch (reclaimErr) {
        if (reclaimErr?.code === "EEXIST") {
          try {
            if (Date.now() - statSync(reclaimPath).mtimeMs > 10_000) {
              unlinkSync(reclaimPath);
            }
          } catch {}
        }
      }
      if (reclaimFd >= 0) {
        try {
          closeSync(reclaimFd);
        } catch {}
        try {
          // Re-check inside reclaim mutex so concurrent waiters cannot unlink a live process's fresh lock.
          if (isLockFileStale(lockPath, staleMs)) {
            try {
              unlinkSync(lockPath);
            } catch {}
            const reclaimed = tryCreateLockFile(lockPath, token);
            if (reclaimed.release) return reclaimed.release;
          }
        } finally {
          try {
            unlinkSync(reclaimPath);
          } catch {}
        }
      }
    }

    if (Date.now() >= deadline) {
      throw new Error(`timed out waiting for bootstrap lock (${lockPath})`);
    }
    const jitter = Math.floor(Math.random() * 20);
    await sleepMs(delayMs + jitter);
    delayMs = Math.min(250, Math.round(delayMs * 1.5));
  }
}

export async function swapBinarySafely(
  tmpFile,
  dstBin,
  {
    rename = renameSync,
    unlink = unlinkSync,
    exists = existsSync,
    attempts = 5,
    baseDelayMs = 40,
  } = {},
) {
  let oldBackup = "";
  let movedOld = false;
  if (exists(dstBin)) {
    oldBackup = `${dstBin}.${process.pid}.${Date.now()}.old`;
    try {
      await retryFsOp(() => rename(dstBin, oldBackup), attempts, baseDelayMs);
      movedOld = true;
    } catch (err) {
      if (err?.code !== "ENOENT") {
        throw err;
      }
    }
  }

  try {
    await retryFsOp(() => rename(tmpFile, dstBin), attempts, baseDelayMs);
  } catch (swapErr) {
    if (movedOld) {
      try {
        await retryFsOp(() => rename(oldBackup, dstBin), attempts, baseDelayMs);
      } catch {}
    }
    throw swapErr;
  }

  if (movedOld) {
    try {
      unlink(oldBackup);
    } catch {}
  }
  cleanupOldBinaries(dstBin);
}

export async function ensureBootstrappedBinary(dataDir) {
  const existing = resolveBinary(dataDir);
  if (existing.path && !existing.stale) return existing.path;

  const { version, repository } = readManifestMeta();
  if (!version) {
    throw new Error("missing version in plugin.json");
  }
  const { osName, archName, ext } = mapPlatformTarget();
  const assetName = `agy-ptc_${version}_${osName}_${archName}${ext}`;
  const baseUrl = (
    process.env.AGY_PTC_RELEASE_BASE_URL || `${repository}/releases/download/v${version}`
  ).replace(/\/+$/, "");

  const binDir = path.join(dataDir, "bin");
  const dstBin = path.join(binDir, binName);
  const verStampPath = path.join(binDir, ".version");
  let tmpFile = "";
  let releaseLock = null;

  try {
    mkdirSync(binDir, { recursive: true });
    releaseLock = await acquireBootstrapLock(binDir);

    // Re-check after acquiring the cross-process lock so concurrent cold starts share 1 download.
    const afterLock = resolveBinary(dataDir);
    if (afterLock.path && !afterLock.stale) return afterLock.path;
    if (isExecutableFile(dstBin)) {
      let stampedVer = "";
      try {
        stampedVer = readFileSync(verStampPath, "utf8").trim();
      } catch {}
      if (stampedVer === version) return dstBin;
    }

    const [checksumsRaw, archiveBuf] = await Promise.all([
      fetchBufferWithTimeout(`${baseUrl}/checksums.txt`, 20000),
      fetchBufferWithTimeout(`${baseUrl}/${assetName}`, 90000),
    ]);

    const expectedSha = parseChecksumForAsset(checksumsRaw.toString("utf8"), assetName);
    if (!expectedSha) {
      throw new Error(`asset ${assetName} missing from checksums.txt`);
    }
    const actualSha = createHash("sha256").update(archiveBuf).digest("hex").toLowerCase();
    if (actualSha !== expectedSha) {
      throw new Error(`SHA-256 mismatch for ${assetName} (expected ${expectedSha}, got ${actualSha})`);
    }

    const extracted =
      ext === ".zip"
        ? extractBinaryFromZip(archiveBuf, binName)
        : extractBinaryFromTarGz(archiveBuf, binName);

    tmpFile = path.join(binDir, `.${binName}.tmp-${process.pid}-${Date.now()}`);
    writeFileSync(tmpFile, extracted, { mode: 0o755 });
    if (process.platform !== "win32") {
      chmodSync(tmpFile, 0o755);
    }

    await swapBinarySafely(tmpFile, dstBin);
    tmpFile = "";
    await writeFileAtomic(verStampPath, `${version}\n`, "utf8");
    return dstBin;
  } catch (err) {
    if (tmpFile) {
      try {
        unlinkSync(tmpFile);
      } catch {}
    }
    // Offline fallback: if an older bootstrapped binary already exists in PLUGIN_DATA/bin, keep running instead of breaking.
    if (isExecutableFile(dstBin) && !String(err?.message || "").includes("SHA-256 mismatch")) {
      process.stderr.write(`[agy-ptc] warning: update to v${version} skipped (${err.message}); using cached binary\n`);
      return dstBin;
    }
    throw err;
  } finally {
    if (releaseLock) {
      await releaseLock();
    }
  }
}

function cleanupOldBinaries(binPath) {
  try {
    const dir = path.dirname(binPath);
    if (!existsSync(dir)) return;
    for (const name of readdirSync(dir)) {
      if (name.endsWith(".old")) {
        try {
          unlinkSync(path.join(dir, name));
        } catch {}
      }
    }
  } catch {}
}

function statSignature(filePath) {
  try {
    const st = statSync(filePath);
    return `${st.mtimeMs}:${st.size}`;
  } catch {
    return "";
  }
}

const MAX_FRAME_BYTES = 16 * 1024 * 1024;

function createRpcFramer(onFrame) {
  let buf = Buffer.alloc(0);
  let skipBytes = 0;

  return function push(chunk) {
    buf = buf.length === 0 ? chunk : Buffer.concat([buf, chunk]);

    while (buf.length > 0) {
      if (skipBytes > 0) {
        const drop = Math.min(skipBytes, buf.length);
        buf = buf.subarray(drop);
        skipBytes -= drop;
        if (skipBytes > 0) break;
        continue;
      }

      let trim = 0;
      while (trim < buf.length && (buf[trim] === 0x0a || buf[trim] === 0x0d)) {
        trim++;
      }
      if (trim > 0) {
        buf = buf.subarray(trim);
        if (buf.length === 0) break;
      }

      const probe = buf.subarray(0, Math.min(buf.length, 16)).toString("ascii").toLowerCase();
      if (probe.startsWith("content-length:") || probe.startsWith("content-type:")) {
        let sepIdx = buf.indexOf("\r\n\r\n");
        let sepLen = 4;
        if (sepIdx < 0) {
          sepIdx = buf.indexOf("\n\n");
          sepLen = 2;
        }
        if (sepIdx < 0) {
          if (buf.length > 16384) buf = Buffer.alloc(0);
          break;
        }
        const header = buf.subarray(0, sepIdx).toString("ascii");
        const m = /content-length\s*:\s*(\d+)/i.exec(header);
        const len = m ? Number(m[1]) : -1;
        if (len < 0 || len > MAX_FRAME_BYTES) {
          buf = buf.subarray(sepIdx + sepLen);
          if (len > MAX_FRAME_BYTES) skipBytes = len;
          continue;
        }
        if (buf.length < sepIdx + sepLen + len) {
          break;
        }
        const body = buf.subarray(sepIdx + sepLen, sepIdx + sepLen + len).toString("utf8");
        buf = buf.subarray(sepIdx + sepLen + len);
        if (body.trim()) onFrame(body, true);
        continue;
      }

      const nl = buf.indexOf(0x0a);
      if (nl < 0) {
        if (buf.length > MAX_FRAME_BYTES) buf = Buffer.alloc(0);
        break;
      }
      let end = nl;
      if (end > 0 && buf[end - 1] === 0x0d) end--;
      const line = buf.subarray(0, end).toString("utf8");
      buf = buf.subarray(nl + 1);
      if (line.trim()) onFrame(line, false);
    }
  };
}

function writeFrame(stream, rawJson, useContentLength) {
  if (!stream || stream.destroyed || !stream.writable) return false;
  if (useContentLength) {
    const byteLen = Buffer.byteLength(rawJson, "utf8");
    stream.write(`Content-Length: ${byteLen}\r\n\r\n${rawJson}`);
  } else {
    stream.write(`${rawJson}\n`);
  }
  return true;
}

function idKey(id) {
  return id === undefined ? "" : JSON.stringify(id);
}

const REINIT_ID = "__agy_ptc_supervisor_reinit__";
const CRASH_WINDOW_MS = 10000;
const MAX_CRASHES = 5;
const CRASH_LOOP_MSG = "PTC worker crashed repeatedly within 10s; run `agy-ptc doctor` to diagnose.";

async function runDirect(args) {
  const dataDir = resolveDataDir(args);
  let binPath = resolveExistingBinary(dataDir);
  if (!binPath) {
    // Do not block the 5s SessionStart hook on a cold ~15MB binary download; the MCP server handles bootstrap.
    if (args[0] === "hook") {
      process.stdout.write("{}\n");
      process.exit(0);
      return;
    }
    try {
      binPath = await ensureBootstrappedBinary(dataDir);
    } catch (err) {
      process.stderr.write(`agy-ptc bootstrap error: ${err.message}\n`);
      process.exit(1);
      return;
    }
  }

  const child = spawn(binPath, args, {
    stdio: "inherit",
    windowsHide: true,
  });

  child.on("error", (err) => {
    if (args[0] === "hook") {
      process.stdout.write("{}\n");
      process.exit(0);
    }
    process.stderr.write(`agy-ptc launch error (${binPath}): ${err.message}\n`);
    process.exit(1);
  });

  child.on("exit", (code, signal) => {
    if (signal) {
      process.kill(process.pid, signal);
      return;
    }
    process.exit(code ?? 0);
  });
}

// Supervised MCP stdio proxy: keeps the host MCP pipe alive across binary hot-swaps,
// cold Marketplace binary bootstrap, and unexpected worker exits.
function runSupervisedMCP(args) {
  const dataDir = resolveDataDir(args);
  let shuttingDown = false;
  let fatalExiting = false;
  let hostUseContentLength = false;
  let savedInitParams = null;
  let sawInitializedNotif = false;

  let worker = null;
  let bootstrapping = null;
  let updateStarted = false;
  const pendingFrames = [];
  const inFlight = new Map(); // idKey -> { id, method, useContentLength }
  const crashTimes = [];

  for (const s of [process.stdout, process.stderr]) {
    s?.on?.("error", (err) => {
      if (err?.code === "EPIPE") shutdown();
    });
  }

  function recordInFlightFromPayload(parsed, useContentLength) {
    const items = Array.isArray(parsed) ? parsed : [parsed];
    for (const item of items) {
      if (item && typeof item === "object" && item.id !== undefined && item.id !== null && item.method) {
        inFlight.set(idKey(item.id), {
          id: item.id,
          method: item.method,
          useContentLength,
        });
      }
    }
  }

  function clearInFlightFromResponse(parsed) {
    const items = Array.isArray(parsed) ? parsed : [parsed];
    for (const item of items) {
      if (item && typeof item === "object" && item.id !== undefined) {
        inFlight.delete(idKey(item.id));
      }
    }
  }

  function flushPendingToWorker() {
    if (!worker || !worker.ready) return;
    while (pendingFrames.length > 0) {
      const f = pendingFrames.shift();
      if (f.parsed) {
        recordInFlightFromPayload(f.parsed, f.useContentLength);
      }
      writeFrame(worker.proc.stdin, f.raw, f.useContentLength);
    }
  }

  function failInFlightRequests(reason) {
    if (inFlight.size === 0) return;
    for (const entry of inFlight.values()) {
      let resp;
      if (entry.method === "tools/call") {
        resp = {
          jsonrpc: "2.0",
          id: entry.id,
          result: {
            content: [{ type: "text", text: reason }],
            isError: true,
          },
        };
      } else {
        resp = {
          jsonrpc: "2.0",
          id: entry.id,
          error: { code: -32603, message: reason },
        };
      }
      writeFrame(process.stdout, JSON.stringify(resp), entry.useContentLength);
    }
    inFlight.clear();
  }

  // Answers every queued host frame with an error so the host never waits out its tool timeout.
  function failPendingFrames(reason) {
    while (pendingFrames.length > 0) {
      const f = pendingFrames.shift();
      if (f.parsed) {
        recordInFlightFromPayload(f.parsed, f.useContentLength);
      }
    }
    failInFlightRequests(reason);
  }

  // Prunes crash timestamps older than the window; true while the worker is crash-looping.
  function crashLooping(now = Date.now()) {
    while (crashTimes.length > 0 && now - crashTimes[0] > CRASH_WINDOW_MS) {
      crashTimes.shift();
    }
    return crashTimes.length >= MAX_CRASHES;
  }

  // Downloads the plugin.json version once per session while a stale binary keeps serving;
  // maybeHotReloadIdleWorker swaps to it on the next idle frame.
  function refreshStaleBinary() {
    if (updateStarted) return;
    updateStarted = true;
    ensureBootstrappedBinary(dataDir)
      .then(() => maybeHotReloadIdleWorker())
      .catch((err) => {
        process.stderr.write(`[agy-ptc] background update failed (${err.message}); using cached binary\n`);
      });
  }

  function exitAfterStdout(code) {
    let exited = false;
    const done = () => {
      if (exited) return;
      exited = true;
      process.exit(code);
    };
    try {
      if (process.stdout && !process.stdout.destroyed && process.stdout.writable) {
        process.stdout.write("", done);
        const t = setTimeout(done, 250);
        t.unref?.();
        return;
      }
    } catch {}
    done();
  }

  function handleWorkerSpawnError(w, binPath, err) {
    if (worker === w) worker = null;
    if (shuttingDown || fatalExiting || w.closingForReload) return;
    fatalExiting = true;
    w.spawnFailed = true;
    const reason = `PTC worker spawn error (${err.message}); check agy-ptc installation.`;
    process.stderr.write(`agy-ptc worker spawn error (${binPath}): ${err.message}\n`);
    failInFlightRequests(reason);
    failPendingFrames(reason);
    exitAfterStdout(1);
  }

  function startWorker(needsReplay, explicitBinPath = "") {
    const binPath = explicitBinPath || resolveExistingBinary(dataDir) || binName;
    cleanupOldBinaries(binPath);
    const sig = statSignature(binPath);

    let proc;
    try {
      proc = spawn(binPath, args, {
        stdio: ["pipe", "pipe", "inherit"],
        windowsHide: true,
      });
    } catch (err) {
      const w = {
        proc: null,
        binPath,
        sig,
        ready: false,
        replaying: needsReplay,
        closingForReload: false,
      };
      worker = w;
      process.nextTick(() => handleWorkerSpawnError(w, binPath, err));
      return;
    }
    // A write racing worker exit raises EPIPE (EOF on Windows); the 'exit' handler fails those requests.
    proc.stdin.on("error", () => {});

    const w = {
      proc,
      binPath,
      sig,
      ready: !needsReplay,
      replaying: needsReplay,
      closingForReload: false,
    };
    worker = w;

    const parseOut = createRpcFramer((raw, useCL) => {
      let parsed = null;
      try {
        parsed = JSON.parse(raw);
      } catch {}

      if (w.replaying && parsed && !Array.isArray(parsed) && parsed.id === REINIT_ID) {
        w.replaying = false;
        w.ready = true;
        if (sawInitializedNotif) {
          writeFrame(
            proc.stdin,
            JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }),
            hostUseContentLength,
          );
        }
        flushPendingToWorker();
        return;
      }

      if (parsed) {
        clearInFlightFromResponse(parsed);
        crashTimes.length = 0;
      }
      writeFrame(process.stdout, raw, hostUseContentLength || useCL);
    });

    proc.stdout.on("data", parseOut);

    proc.on("error", (err) => handleWorkerSpawnError(w, binPath, err));

    proc.on("exit", (code) => {
      if (w.closingForReload) {
        cleanupOldBinaries(w.binPath);
        return;
      }
      if (worker === w) worker = null;
      if (w.spawnFailed || fatalExiting) return;
      if (shuttingDown) {
        process.exit(0);
      }

      crashTimes.push(Date.now());
      if (crashLooping()) {
        failInFlightRequests(CRASH_LOOP_MSG);
        if (savedInitParams === null) {
          process.exit(code ?? 1);
        }
        failPendingFrames(CRASH_LOOP_MSG);
        return;
      }
      failInFlightRequests(
        `PTC worker exited unexpectedly (code=${code ?? "signal"}) and was automatically restarted; please retry the call.`,
      );
      if (pendingFrames.length > 0) {
        startWorker(savedInitParams !== null);
        flushPendingToWorker();
      }
    });

    if (needsReplay) {
      const initMsg = JSON.stringify({
        jsonrpc: "2.0",
        id: REINIT_ID,
        method: "initialize",
        params: savedInitParams ?? {},
      });
      writeFrame(proc.stdin, initMsg, hostUseContentLength);
    }
  }

  function maybeHotReloadIdleWorker() {
    if (!worker || !worker.ready || inFlight.size > 0 || savedInitParams === null) {
      return;
    }
    const latestBin = resolveExistingBinary(dataDir);
    if (!latestBin) return;
    const latestSig = statSignature(latestBin);
    if (latestBin === worker.binPath && latestSig === worker.sig) {
      return;
    }
    const old = worker;
    old.closingForReload = true;
    worker = null;
    try {
      old.proc.stdin.end();
    } catch {}
    const killTimer = setTimeout(() => {
      try {
        old.proc.kill();
      } catch {}
    }, 2000);
    killTimer.unref?.();

    startWorker(true, latestBin);
  }

  const parseHostIn = createRpcFramer((raw, useCL) => {
    if (shuttingDown || fatalExiting) return;
    hostUseContentLength = useCL;

    let parsed = null;
    try {
      parsed = JSON.parse(raw);
    } catch {}

    if (parsed && !Array.isArray(parsed)) {
      if (parsed.method === "initialize") {
        savedInitParams = parsed.params ?? {};
      } else if (parsed.method === "notifications/initialized") {
        sawInitializedNotif = true;
      }
    }

    maybeHotReloadIdleWorker();

    if (!worker) {
      const { path: existingBin, stale } = resolveBinary(dataDir);
      if (!existingBin) {
        pendingFrames.push({ raw, parsed, useContentLength: useCL });
        if (!bootstrapping) {
          bootstrapping = ensureBootstrappedBinary(dataDir)
            .then((downloadedBin) => {
              bootstrapping = null;
              if (shuttingDown || fatalExiting || worker) return;
              const firstIsInit =
                pendingFrames.length > 0 &&
                pendingFrames[0].parsed &&
                !Array.isArray(pendingFrames[0].parsed) &&
                pendingFrames[0].parsed.method === "initialize";
              startWorker(savedInitParams !== null && !firstIsInit, downloadedBin);
              flushPendingToWorker();
            })
            .catch((err) => {
              bootstrapping = null;
              failPendingFrames(
                `AgyPTC binary bootstrap failed (${err.message}); verify network access or install manually from https://github.com/Aliothmoon/agy-ptc/releases`,
              );
            });
        }
        return;
      }

      if (crashLooping()) {
        if (parsed) {
          recordInFlightFromPayload(parsed, useCL);
        }
        failInFlightRequests(CRASH_LOOP_MSG);
        return;
      }
      if (stale) {
        refreshStaleBinary();
      }
      const replay =
        savedInitParams !== null &&
        !(parsed && !Array.isArray(parsed) && parsed.method === "initialize");
      startWorker(replay, existingBin);
    }

    if (!worker.ready) {
      pendingFrames.push({ raw, parsed, useContentLength: useCL });
      return;
    }

    if (parsed) {
      recordInFlightFromPayload(parsed, useCL);
    }
    writeFrame(worker.proc.stdin, raw, useCL);
  });

  function shutdown() {
    if (shuttingDown || fatalExiting) return;
    shuttingDown = true;
    if (!worker || !worker.proc) {
      process.exit(0);
    }
    try {
      worker.proc.stdin.end();
    } catch {}
    const forceTimer = setTimeout(() => {
      try {
        worker?.proc?.kill();
      } catch {}
      process.exit(0);
    }, 1500);
    forceTimer.unref?.();
  }

  process.stdin.on("data", parseHostIn);
  process.stdin.on("end", shutdown);
  process.stdin.on("close", shutdown);
  process.on("SIGINT", shutdown);
  process.on("SIGTERM", shutdown);
}

function isMainModule() {
  if (!process.argv[1]) return false;
  for (const flag of process.execArgv) {
    if (
      flag === "-e" ||
      flag === "--eval" ||
      flag === "-p" ||
      flag === "--print" ||
      flag.startsWith("--eval=") ||
      flag.startsWith("--print=")
    ) {
      return false;
    }
  }
  const selfPath = fileURLToPath(import.meta.url);
  let a;
  let b;
  try {
    a = realpathSync(process.argv[1]);
    b = realpathSync(selfPath);
  } catch {
    a = path.resolve(process.argv[1]);
    b = path.resolve(selfPath);
  }
  return process.platform === "win32" ? a.toLowerCase() === b.toLowerCase() : a === b;
}

if (isMainModule()) {
  const subArgs = process.argv.slice(2);
  if (subArgs[0] === "mcp") {
    runSupervisedMCP(subArgs);
  } else {
    runDirect(subArgs);
  }
}
