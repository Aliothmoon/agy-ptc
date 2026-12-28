import { execFile } from 'node:child_process';
import {
  accessSync,
  closeSync,
  constants as fsConstants,
  existsSync,
  mkdirSync,
  openSync,
  readFileSync,
  readSync,
  renameSync,
  statSync,
  unlinkSync,
  writeFileSync,
} from 'node:fs';
import { homedir } from 'node:os';
import { delimiter, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { buildUiHtml } from './ui.mjs';

const __dirname = dirname(fileURLToPath(import.meta.url));
const BIN_NAME = process.platform === 'win32' ? 'agy-ptc.exe' : 'agy-ptc';

function installEpipeGuard(proc = process) {
  const isEpipe = err => err?.code === 'EPIPE';
  for (const stream of [proc.stdout, proc.stderr]) {
    stream?.on?.('error', err => {
      if (!isEpipe(err)) throw err;
    });
  }
  const fatal = err => {
    if (isEpipe(err)) return;
    try {
      console.error('[agy-ptc-panel] fatal:', err);
    } catch {}
    proc.exit(1);
  };
  proc.on('uncaughtException', fatal);
  proc.on('unhandledRejection', fatal);
}

function isExecutableFile(p) {
  try {
    if (!statSync(p).isFile()) return false;
    if (process.platform !== 'win32') {
      accessSync(p, fsConstants.X_OK);
    }
    return true;
  } catch {
    return false;
  }
}

function findOnPath(exeName) {
  if (process.env.AGY_PTC_SKIP_PATH === '1') return '';
  const pathEnv = process.env.PATH || process.env.Path || '';
  for (const rawDir of pathEnv.split(delimiter)) {
    const dir = rawDir.trim().replace(/^"|"$/g, '');
    if (!dir) continue;
    const cand = join(dir, exeName);
    if (isExecutableFile(cand)) return cand;
  }
  return '';
}

function resolvePluginRoot() {
  const envRoot = (process.env.PLUGIN_ROOT || '').trim();
  if (envRoot) return envRoot;
  return resolve(__dirname, '..', '..');
}

function resolveDataDir() {
  const envData = (process.env.PLUGIN_DATA || '').trim();
  if (envData) return envData;
  const home = homedir();
  const candidates = [
    join(home, '.gemini', 'antigravity-cli', 'plugin_data', 'agy-ptc'),
    join(home, '.gemini', 'antigravity', 'plugin_data', 'agy-ptc'),
    join(home, '.gemini', 'config', 'plugin_data', 'agy-ptc'),
  ];
  for (const dir of candidates) {
    if (existsSync(join(dir, 'logs'))) return dir;
  }
  for (const dir of candidates) {
    if (isExecutableFile(join(dir, 'bin', BIN_NAME))) return dir;
  }
  for (const dir of candidates) {
    if (existsSync(dir)) return dir;
  }
  return join(home, '.gemini', 'cache', 'agy-ptc');
}

export function discoverLogDirs(primaryDataDir) {
  const explicit = (process.env.PLUGIN_DATA || '').trim();
  if (explicit) {
    const dir = join(explicit, 'logs');
    return existsSync(dir) ? [dir] : [];
  }
  const home = homedir();
  const candidates = [
    primaryDataDir ? join(primaryDataDir, 'logs') : '',
    join(home, '.gemini', 'antigravity-cli', 'plugin_data', 'agy-ptc', 'logs'),
    join(home, '.gemini', 'antigravity', 'plugin_data', 'agy-ptc', 'logs'),
    join(home, '.gemini', 'config', 'plugin_data', 'agy-ptc', 'logs'),
    join(home, '.gemini', 'cache', 'agy-ptc', 'logs'),
  ].filter(Boolean);

  const seen = new Set();
  const out = [];
  for (const c of candidates) {
    const key = process.platform === 'win32' ? resolve(c).toLowerCase() : resolve(c);
    if (seen.has(key)) continue;
    seen.add(key);
    try {
      if (statSync(c).isDirectory()) out.push(c);
    } catch {}
  }
  return out;
}

function resolveBinary(pluginRoot, dataDir = resolveDataDir()) {
  const envBin = (process.env.AGY_PTC_BIN || '').trim();
  if (envBin && isExecutableFile(envBin)) {
    return envBin;
  }
  if (process.env.AGY_PTC_SKIP_LOCAL !== '1') {
    const localBin = join(pluginRoot, 'scripts', BIN_NAME);
    if (isExecutableFile(localBin)) return localBin;
  }
  const dataBin = join(dataDir, 'bin', BIN_NAME);
  if (isExecutableFile(dataBin)) return dataBin;
  const onPath = findOnPath(BIN_NAME);
  if (onPath) return onPath;
  return BIN_NAME;
}

export function getPluginRoot() {
  return resolvePluginRoot();
}

export function getDataDir() {
  return resolveDataDir();
}

export function getBinPath(pluginRoot = getPluginRoot(), dataDir = getDataDir()) {
  return resolveBinary(pluginRoot, dataDir);
}

function hasResolvedBinary(binPath) {
  if (!binPath || binPath === BIN_NAME) {
    const envBin = (process.env.AGY_PTC_BIN || '').trim();
    return Boolean(envBin && envBin === binPath && isExecutableFile(binPath));
  }
  return isExecutableFile(binPath);
}

function readJsonSafe(filePath, fallback = null) {
  try {
    if (!existsSync(filePath)) return fallback;
    const raw = readFileSync(filePath, 'utf-8');
    return JSON.parse(raw);
  } catch {
    return fallback;
  }
}

const jsonlTailCache = new Map();

function safeStat(filePath) {
  try {
    if (!existsSync(filePath)) return null;
    return statSync(filePath);
  } catch {
    return null;
  }
}

function readSingleJsonlTail(filePath, fileSize, maxBytes) {
  if (!fileSize || maxBytes <= 0) return [];
  const offset = Math.max(0, fileSize - maxBytes);
  const len = fileSize - offset;
  const buf = Buffer.allocUnsafe(len);
  const fd = openSync(filePath, 'r');
  let bytesRead = 0;
  try {
    while (bytesRead < len) {
      const n = readSync(fd, buf, bytesRead, len - bytesRead, offset + bytesRead);
      if (n <= 0) break;
      bytesRead += n;
    }
  } finally {
    closeSync(fd);
  }
  let raw = buf.subarray(0, bytesRead).toString('utf-8');
  if (offset > 0) {
    const nl = raw.indexOf('\n');
    raw = nl >= 0 ? raw.slice(nl + 1) : '';
  }
  const entries = [];
  for (const line of raw.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    try {
      entries.push(JSON.parse(trimmed));
    } catch {}
  }
  return entries;
}

// Streams only the trailing `<= maxBytes` slice from disk (backfilling from rotated `.1` backup
// when the active log file is smaller than `maxBytes`) and memoizes by (mtimeMs, size)
// so 2.5s UI polling performs 0 disk reads and 0 JSON parses while idle.
export function readJsonlWindow(filePath, maxBytes = 4 * 1024 * 1024) {
  try {
    const curSt = safeStat(filePath);
    const bakPath = `${filePath}.1`;
    const bakSt = safeStat(bakPath);
    const curSize = curSt ? curSt.size : 0;
    const bakSize = bakSt ? bakSt.size : 0;
    const totalSize = curSize + bakSize;
    if (totalSize === 0) return { entries: [], fileSizeBytes: 0, windowBytes: maxBytes, truncated: false };

    const curMtime = curSt ? curSt.mtimeMs : 0;
    const bakMtime = bakSt ? bakSt.mtimeMs : 0;
    const cached = jsonlTailCache.get(filePath);
    if (
      cached &&
      cached.curMtime === curMtime &&
      cached.curSize === curSize &&
      cached.bakMtime === bakMtime &&
      cached.bakSize === bakSize &&
      cached.maxBytes === maxBytes
    ) {
      return {
        entries: cached.entries,
        fileSizeBytes: totalSize,
        windowBytes: maxBytes,
        truncated: totalSize > maxBytes,
      };
    }

    let entries = [];
    if (curSize >= maxBytes) {
      entries = readSingleJsonlTail(filePath, curSize, maxBytes);
    } else {
      const curEntries = curSize > 0 ? readSingleJsonlTail(filePath, curSize, curSize) : [];
      const bakEntries = bakSize > 0 ? readSingleJsonlTail(bakPath, bakSize, maxBytes - curSize) : [];
      if (bakEntries.length > 0 && curEntries.length > 0) {
        const seen = new Set();
        for (const e of [...bakEntries, ...curEntries]) {
          const key = e.id ? `${e.id}:${e.timestamp || ''}` : '';
          if (key && seen.has(key)) continue;
          if (key) seen.add(key);
          entries.push(e);
        }
      } else {
        entries = bakEntries.length > 0 ? bakEntries : curEntries;
      }
    }

    if (jsonlTailCache.size >= 16 && !jsonlTailCache.has(filePath)) {
      const oldestKey = jsonlTailCache.keys().next().value;
      if (oldestKey) jsonlTailCache.delete(oldestKey);
    }
    jsonlTailCache.set(filePath, { curMtime, curSize, bakMtime, bakSize, maxBytes, entries });
    return {
      entries,
      fileSizeBytes: totalSize,
      windowBytes: maxBytes,
      truncated: totalSize > maxBytes,
    };
  } catch {
    return { entries: [], fileSizeBytes: 0, windowBytes: maxBytes, truncated: false };
  }
}

export function readJsonlEntries(filePath, maxBytes = 4 * 1024 * 1024) {
  return readJsonlWindow(filePath, maxBytes).entries;
}

function loadMergedEntriesWithMeta(primaryDataDir, errorsOnly = false) {
  const fileName = errorsOnly ? 'errors.jsonl' : 'executions.jsonl';
  const dirs = discoverLogDirs(primaryDataDir);
  const logWindow = { truncated: false, fileSizeBytes: 0, windowBytes: 4 * 1024 * 1024 };
  if (dirs.length === 0) return { entries: [], logWindow };
  if (dirs.length === 1) {
    const w = readJsonlWindow(join(dirs[0], fileName));
    return {
      entries: w.entries,
      logWindow: { truncated: w.truncated, fileSizeBytes: w.fileSizeBytes, windowBytes: w.windowBytes },
    };
  }
  const seen = new Set();
  const merged = [];
  for (const d of dirs) {
    const w = readJsonlWindow(join(d, fileName));
    if (w.truncated) logWindow.truncated = true;
    logWindow.fileSizeBytes += w.fileSizeBytes;
    for (const e of w.entries) {
      const key = e.id ? `${e.id}:${e.timestamp || ''}` : '';
      if (key && seen.has(key)) continue;
      if (key) seen.add(key);
      merged.push(e);
    }
  }
  merged.sort((a, b) => String(a.timestamp || '').localeCompare(String(b.timestamp || '')));
  return { entries: merged, logWindow };
}

function loadMergedEntries(primaryDataDir, errorsOnly = false) {
  return loadMergedEntriesWithMeta(primaryDataDir, errorsOnly).entries;
}

// The 2.5s list poll ships only header fields (~0.2 KB/entry instead of code/traces/result, ~8 KB/entry);
// the UI fetches one full entry via `/api/logs?id=` when a row is expanded.
const LIST_FIELDS = ['id', 'title', 'status', 'failedOps', 'durationMs', 'hostOps', 'responseBytes'];

export function summarizeEntry(e) {
  const out = {};
  for (const k of LIST_FIELDS) {
    if (e[k] !== undefined) out[k] = e[k];
  }
  return out;
}

// Newest match wins; pass errors.jsonl first since it keeps larger code/result bodies than executions.jsonl.
export function findEntry(lists, id) {
  for (const list of lists) {
    for (let i = list.length - 1; i >= 0; i--) {
      if (list[i]?.id === id) return list[i];
    }
  }
  return null;
}

// Single-dir windows are cached by identity (readJsonlWindow), so stats are recomputed only when a log changes.
const statsCache = new WeakMap();
function cachedStats(entries) {
  let s = statsCache.get(entries);
  if (!s) {
    s = computeStats(entries);
    statsCache.set(entries, s);
  }
  return s;
}

export function computeStats(entries) {
  const stats = {
    totalRuns: entries.length,
    okRuns: 0,
    partialRuns: 0,
    errorRuns: 0,
    spilledRuns: 0,
    totalOps: 0,
    turnsSaved: 0,
    opsPerRun: 0,
    avgDurationMs: 0,
    categories: {},
    caughtCategories: {},
    failingCapabilities: [],
    caughtCapabilities: [],
  };
  let totalDur = 0;
  const capTotal = {};
  const capFail = {};
  const capCaught = {};
  const capFailSamples = {};
  const capCaughtSamples = {};
  let sampleSeq = 0;

  const isSecondaryCancelTrace = (tr) => {
    const st = String(tr?.status || '').toLowerCase();
    const kind = String(tr?.kind || '');
    if (st === 'canceled' || kind === 'Canceled') return true;
    if (kind && kind !== 'Error') return false;
    const low = String(tr?.error || '').trim().toLowerCase();
    return low.includes('context canceled') ||
      low.includes('outer execution already ended') ||
      low.includes('outer program ended') ||
      low.startsWith('canceled after ') ||
      low.includes(' canceled after ') ||
      low.endsWith(': canceled');
  };

  const recordSample = (bucket, cap, errText) => {
    const clean = String(errText || '').trim().slice(0, 110);
    if (!clean) return;
    if (!bucket[cap]) bucket[cap] = Object.create(null);
    sampleSeq++;
    const cur = bucket[cap][clean];
    if (cur) {
      cur.count++;
      cur.lastSeq = sampleSeq;
    } else {
      bucket[cap][clean] = { count: 1, lastSeq: sampleSeq };
    }
  };

  const pickTopSample = (bucket, cap) => {
    const map = bucket[cap];
    if (!map) return '';
    let bestMsg = '';
    let bestCount = 0;
    let bestSeq = -1;
    for (const [msg, info] of Object.entries(map)) {
      if (info.count > bestCount || (info.count === bestCount && info.lastSeq > bestSeq)) {
        bestMsg = msg;
        bestCount = info.count;
        bestSeq = info.lastSeq;
      }
    }
    return bestMsg;
  };

  for (const e of entries) {
    totalDur += Number(e.durationMs || 0);
    const ops = Number(e.hostOps || 0);
    stats.totalOps += ops;
    if (ops > 1) stats.turnsSaved += ops - 1;
    if (e.autoSpilled) stats.spilledRuns++;

    let isCaught = false;
    let isHardFailure = false;
    if (e.status === 'ok' && !Number(e.failedOps || 0)) {
      stats.okRuns++;
    } else if (e.status === 'partial_op_error') {
      stats.partialRuns++;
      isCaught = true;
    } else {
      stats.errorRuns++;
      isHardFailure = true;
    }

    const cat = e.errorCategory || (e.status && e.status !== 'ok' ? e.status : '');
    if (cat) {
      if (isHardFailure) {
        stats.categories[cat] = (stats.categories[cat] || 0) + 1;
      } else if (isCaught) {
        stats.caughtCategories[cat] = (stats.caughtCategories[cat] || 0) + 1;
      }
    }

    if (Array.isArray(e.traces)) {
      for (const tr of e.traces) {
        const cap = tr.capability || tr.op || '';
        if (!cap) continue;
        capTotal[cap] = (capTotal[cap] || 0) + 1;
        if (isSecondaryCancelTrace(tr)) continue;
        const isTraceErr = tr.status ? tr.status === 'error' : tr.ok === false;
        if (!isTraceErr) continue;
        if (isHardFailure) {
          capFail[cap] = (capFail[cap] || 0) + 1;
          recordSample(capFailSamples, cap, tr.error);
        } else if (isCaught) {
          capCaught[cap] = (capCaught[cap] || 0) + 1;
          recordSample(capCaughtSamples, cap, tr.error);
        }
      }
    }
  }

  if (entries.length > 0) {
    stats.avgDurationMs = Math.round(totalDur / entries.length);
    stats.opsPerRun = Number((stats.totalOps / entries.length).toFixed(1));
  }

  stats.failingCapabilities = Object.keys(capFail)
    .sort((a, b) => capFail[b] - capFail[a] || a.localeCompare(b))
    .slice(0, 8)
    .map(cap => ({
      capability: cap,
      failed: capFail[cap],
      total: capTotal[cap] || capFail[cap],
      sample: pickTopSample(capFailSamples, cap),
    }));

  stats.caughtCapabilities = Object.keys(capCaught)
    .sort((a, b) => capCaught[b] - capCaught[a] || a.localeCompare(b))
    .slice(0, 8)
    .map(cap => ({
      capability: cap,
      failed: capCaught[cap],
      total: capTotal[cap] || capCaught[cap],
      sample: pickTopSample(capCaughtSamples, cap),
    }));

  return stats;
}

function resolvePolicyPath(dataDir) {
  if ((process.env.PLUGIN_DATA || '').trim()) {
    return join(dataDir, 'policy.json');
  }
  return join(homedir(), '.gemini', 'config', 'agy-ptc', 'policy.json');
}

function readPolicy(dataDir) {
  const primary = resolvePolicyPath(dataDir);
  const globalDesktop = join(homedir(), '.gemini', 'config', 'agy-ptc', 'policy.json');
  const cliSettings = join(homedir(), '.gemini', 'antigravity-cli', 'settings.json');

  const merged = {
    allowNonWorkspaceAccess: true,
    permissions: { allow: [], ask: [], deny: [] },
    policyFile: primary,
  };

  for (const p of [cliSettings, globalDesktop, primary]) {
    const cfg = readJsonSafe(p);
    if (!cfg || typeof cfg !== 'object') continue;
    if (typeof cfg.allowNonWorkspaceAccess === 'boolean') {
      merged.allowNonWorkspaceAccess = cfg.allowNonWorkspaceAccess;
    }
  }

  const local = readJsonSafe(primary) || readJsonSafe(globalDesktop) || {};
  if (typeof local.allowNonWorkspaceAccess === 'boolean') {
    merged.allowNonWorkspaceAccess = local.allowNonWorkspaceAccess;
  }
  if (typeof local.agyPtcTrustWorkspaceMcp === 'boolean') {
    merged.agyPtcTrustWorkspaceMcp = local.agyPtcTrustWorkspaceMcp;
  }
  const perms = local.permissions || {};
  merged.permissions = {
    allow: Array.isArray(perms.allow) ? perms.allow : [],
    ask: Array.isArray(perms.ask) ? perms.ask : [],
    deny: Array.isArray(perms.deny) ? perms.deny : [],
  };
  return merged;
}

function writePolicy(dataDir, payload) {
  const target = resolvePolicyPath(dataDir);
  mkdirSync(dirname(target), { recursive: true });
  const existing = readJsonSafe(target);
  const base = existing && typeof existing === 'object' && !Array.isArray(existing) ? existing : {};
  const normList = arr =>
    Array.isArray(arr)
      ? arr.map(s => String(s ?? '').trim()).filter(Boolean)
      : [];
  const next = {
    ...base,
    allowNonWorkspaceAccess: payload?.allowNonWorkspaceAccess !== false,
    permissions: {
      allow: normList(payload?.permissions?.allow),
      ask: normList(payload?.permissions?.ask),
      deny: normList(payload?.permissions?.deny),
    },
  };
  if (typeof payload?.agyPtcTrustWorkspaceMcp === 'boolean') {
    next.agyPtcTrustWorkspaceMcp = payload.agyPtcTrustWorkspaceMcp;
  }
  const tmpTarget = join(
    dirname(target),
    `.policy.json.tmp-${process.pid}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
  );
  try {
    writeFileSync(tmpTarget, JSON.stringify(next, null, 2) + '\n', 'utf-8');
    renameSync(tmpTarget, target);
  } catch (err) {
    try {
      unlinkSync(tmpTarget);
    } catch {}
    throw err;
  }
  return { ok: true, policyFile: target, ...next };
}

function runCliCommand(binPath, args, { env = process.env, timeoutMs = 15000 } = {}) {
  return new Promise(resolvePromise => {
    const started = Date.now();
    execFile(
      binPath,
      args,
      {
        encoding: 'utf-8',
        env,
        windowsHide: true,
        timeout: timeoutMs,
        maxBuffer: 2 * 1024 * 1024,
      },
      (err, stdout, stderr) => {
        const out = [stdout, stderr].filter(Boolean).join('\n').trim();
        resolvePromise({
          ok: !err,
          durationMs: Date.now() - started,
          output: out || (err ? err.message : ''),
        });
      },
    );
  });
}

installEpipeGuard();

export function registerSidecarRoutes(app) {
  const uiHtml = buildUiHtml();

  app.page('/', () => uiHtml);
  app.page('/ui.html', () => uiHtml);

  app.api('/api/overview', () => {
    const pluginRoot = getPluginRoot();
    const dataDir = getDataDir();
    const binPath = getBinPath(pluginRoot, dataDir);
    const liveStatus = readJsonSafe(join(dataDir, 'live-status.json'), {
      active: false,
      totalRuns: 0,
      totalHostOps: 0,
      lastDurationMs: 0,
      lastStatus: 'idle',
      updatedAt: '',
    });
    const { entries: execEntries, logWindow } = loadMergedEntriesWithMeta(dataDir, false);
    const stats = cachedStats(execEntries);
    const policy = readPolicy(dataDir);
    return {
      liveStatus,
      stats,
      logWindow,
      policy,
      env: {
        dataDir,
        pluginRoot,
        binPath,
        binExists: hasResolvedBinary(binPath),
      },
    };
  }, 'GET');

  app.api('/api/logs', (_data, req) => {
    const dataDir = getDataDir();
    const url = new URL(req?.url || '/api/logs', 'http://localhost');
    const id = url.searchParams.get('id');
    if (id) {
      return { entry: findEntry([loadMergedEntries(dataDir, true), loadMergedEntries(dataDir, false)], id) };
    }
    const errorsOnly = url.searchParams.get('errorsOnly') === '1';
    const rawLimit = url.searchParams.get('limit');
    const parsedLimit = rawLimit && rawLimit.trim() !== '' ? Number(rawLimit) : 50;
    const limit = Math.min(200, Math.max(1, Math.floor(Number.isFinite(parsedLimit) ? parsedLimit : 50)));
    const q = (url.searchParams.get('q') || '').trim().toLowerCase();

    let entries = loadMergedEntries(dataDir, errorsOnly);
    if (q) {
      entries = entries.filter(e => {
        const caps = Array.isArray(e.traces) ? e.traces.map(tr => tr.capability || tr.op || '').join(' ') : '';
        const hay = `${e.id || ''} ${e.title || ''} ${e.status || ''} ${e.errorCategory || ''} ${e.errorMessage || ''} ${e.cwd || ''} ${caps}`.toLowerCase();
        return hay.includes(q);
      });
    }
    return {
      total: entries.length,
      entries: entries.slice(-limit).reverse().map(summarizeEntry),
    };
  }, 'GET');

  app.api('/api/logs/clear', () => {
    const dataDir = getDataDir();
    const activeFiles = ['executions.jsonl', 'errors.jsonl', 'events.jsonl'];
    const rotatedFiles = ['executions.jsonl.1', 'errors.jsonl.1', 'events.jsonl.1'];
    const warnings = [];
    for (const logsDir of discoverLogDirs(dataDir)) {
      for (const name of activeFiles) {
        const p = join(logsDir, name);
        jsonlTailCache.delete(p);
        try {
          if (existsSync(p)) writeFileSync(p, '', 'utf-8');
        } catch (err) {
          warnings.push(`${name}: ${err?.message || err}`);
        }
      }
      for (const name of rotatedFiles) {
        const p = join(logsDir, name);
        jsonlTailCache.delete(p);
        try {
          if (existsSync(p)) unlinkSync(p);
        } catch (err) {
          warnings.push(`${name}: ${err?.message || err}`);
        }
      }
    }
    return warnings.length > 0 ? { ok: true, warnings } : { ok: true };
  }, 'POST');

  app.api('/api/policy', () => readPolicy(getDataDir()), 'GET');
  app.api('/api/policy', data => writePolicy(getDataDir(), data), 'POST');

  app.api('/api/doctor', async () => {
    const pluginRoot = getPluginRoot();
    const binPath = getBinPath(pluginRoot, getDataDir());
    return await runCliCommand(binPath, ['doctor', '--plugin-dir', pluginRoot], {
      timeoutMs: 15000,
    });
  }, 'POST');

  app.api('/api/bench', async () => {
    const binPath = getBinPath(getPluginRoot(), getDataDir());
    return await runCliCommand(binPath, ['bench', '--recent', '15'], {
      timeoutMs: 15000,
    });
  }, 'POST');
}

if (process.env.ANTIGRAVITY_SIDECAR_WEB_PORT) {
  const { SidecarApp } = await import('sidecar_sdk');
  const app = new SidecarApp();
  registerSidecarRoutes(app);

  await app.run();

  const shutdown = async () => {
    try {
      await app?.close?.();
    } finally {
      process.exit(0);
    }
  };
  for (const sig of ['SIGTERM', 'SIGINT']) {
    process.once(sig, () => void shutdown());
  }
}
