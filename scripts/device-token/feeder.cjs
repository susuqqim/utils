#!/usr/bin/env node
'use strict';
// Opt-in external X-Device-Token feeder for workbuddy2api (per-account isolated profiles).
//
// Calls a locally installed official WorkBuddy desktop native/turing-sdk inside
// short-lived child processes with per-account isolated profile directories
// (LOCALAPPDATA / APPDATA / USERPROFILE / TEMP / TMP), then pushes each token
// to the gateway's in-memory API (PUT /panel/api/accounts/{uid}/device_token
// and/or PUT /panel/api/device_token) or writes atomically to files.
//
// This repository does NOT bundle, download, or fake the official SDK.
// Security: raw token values and api_key are NEVER printed to stdout/stderr.

const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const http = require('node:http');
const https = require('node:https');
const { execFileSync } = require('node:child_process');

const MAX_TOKEN_LEN = 131072; // 128 KiB, matches internal/upstream/device_token.go
const SAFE_UID_RE = /^[A-Za-z0-9_-]{1,64}$/;
const DOMESTIC_CHANNELS = new Set([109144, 109137]);
const OVERSEAS_CHANNELS = new Set([400111, 400101]);

const DEFAULT_GATEWAY = 'http://127.0.0.1:17963';
const DEFAULT_CHANNEL = 109144;
const DEFAULT_PRODUCT = 'WorkBuddy';
const DEFAULT_VERSION = '5.13.2';
const DEFAULT_TTL_SEC = 900;
const DEFAULT_INTERVAL_SEC = 240;
const DEFAULT_TIMEOUT_MS = 15000;

function printHelp() {
  console.log(`Usage:
  node scripts/device-token/feeder.cjs [options]

Modes:
  --once                    Run one full fetch & push cycle, then exit
  --daemon                  Run continuously every --interval seconds (default: ${DEFAULT_INTERVAL_SEC}s)

Target options:
  --push <url>              Gateway base URL (default: ${DEFAULT_GATEWAY})
  --api-key <key>           Panel API key (env: WB2A_API_KEY; optional if keyless)
  --uid <uid>               Fetch & push only this specific account UID
  --all-cn                  Auto-discover enabled CN accounts from /panel/api/overview (default if --uid omitted)
  --include-disabled        Also feed disabled CN accounts when auto-discovering
  --no-login-default        Do not push isolated _login_default token to global PUT /panel/api/device_token
  --out <file>              Write token to a single file (requires --uid or single-token mode)
  --out-dir <dir>           Write per-account <dir>/<uid>.txt and <dir>/default.txt atomically

SDK & isolation options:
  --sdk <path>              Path to official native/turing-sdk dir or index.cjs (env: WB_TURING_SDK_DIR)
  --profiles-dir <dir>      Persistent per-account SDK profile root (default: ~/.workbuddy2api/device-profiles)
  --channel <id>            Turing channelId (default: ${DEFAULT_CHANNEL}; CN=109144, Intl=400111)
  --product <name>          Product name (default: ${DEFAULT_PRODUCT})
  --version <ver>           Client version string (default: ${DEFAULT_VERSION})
  --ttl <sec>               Gateway in-memory push TTL in seconds (default: ${DEFAULT_TTL_SEC})
  --interval <sec>          Daemon refresh interval in seconds (default: ${DEFAULT_INTERVAL_SEC})
  --timeout-ms <ms>         Per-call SDK fetch timeout in ms (default: ${DEFAULT_TIMEOUT_MS})
  --log-file <path>         Also append sanitized logs to this file (auto-rotates at 1 MiB)
  --allow-mismatch          Allow SDK domestic/overseas variant vs channelId mismatch
  --dry-run                 Generate & validate tokens without pushing or writing files
  --help                    Show this help
`);
}

function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (!a.startsWith('--')) continue;
    const eq = a.indexOf('=');
    if (eq > 0) {
      out[a.slice(2, eq)] = a.slice(eq + 1);
    } else {
      const next = argv[i + 1];
      if (next !== undefined && !next.startsWith('--')) {
        out[a.slice(2)] = next;
        i++;
      } else {
        out[a.slice(2)] = 'true';
      }
    }
  }
  return out;
}

function boolFlag(args, name) {
  const v = args[name];
  return v === 'true' || v === '1' || v === true;
}

function intFlag(args, name, fallback, min, max) {
  if (args[name] === undefined) return fallback;
  const n = Number(args[name]);
  if (!Number.isFinite(n) || !Number.isInteger(n) || n < min || n > max) {
    throw new Error(`Invalid --${name}: expected integer in [${min}, ${max}]`);
  }
  return n;
}

function isValidToken(tok) {
  if (typeof tok !== 'string' || tok.length === 0 || tok.length > MAX_TOKEN_LEN) {
    return false;
  }
  for (let i = 0; i < tok.length; i++) {
    const c = tok.charCodeAt(i);
    if (c < 33 || c > 126) return false;
  }
  return true;
}

function resolveSdkEntry(explicitPath) {
  const candidates = [];
  if (explicitPath) {
    candidates.push(explicitPath);
  }
  if (process.env.WB_TURING_SDK_DIR) {
    candidates.push(process.env.WB_TURING_SDK_DIR);
  }
  if (process.platform === 'win32') {
    const localAppData = process.env.LOCALAPPDATA || '';
    const progFiles = process.env.ProgramFiles || 'C:\\Program Files';
    const drives = ['C:', 'D:', 'E:', 'F:', 'G:'];
    if (localAppData) {
      const wbVersions = path.join(localAppData, 'Programs', 'WorkBuddy', 'versions');
      if (fs.existsSync(wbVersions)) {
        try {
          const dirs = fs.readdirSync(wbVersions).sort().reverse();
          for (const d of dirs) {
            candidates.push(path.join(wbVersions, d, 'resources', 'app.asar.unpacked', 'native', 'turing-sdk'));
          }
        } catch {}
      }
      candidates.push(path.join(localAppData, 'Programs', 'WorkBuddy', 'resources', 'app.asar.unpacked', 'native', 'turing-sdk'));
    }
    candidates.push(path.join(progFiles, 'WorkBuddy', 'resources', 'app.asar.unpacked', 'native', 'turing-sdk'));
    for (const drv of drives) {
      candidates.push(path.join(drv + '\\', 'WorkBuddy', 'resources', 'app.asar.unpacked', 'native', 'turing-sdk'));
    }
  } else if (process.platform === 'darwin') {
    candidates.push('/Applications/WorkBuddy.app/Contents/Resources/app.asar.unpacked/native/turing-sdk');
  }

  for (const raw of candidates) {
    if (!raw) continue;
    const p = path.resolve(raw);
    if (!fs.existsSync(p)) continue;
    let entry = p;
    if (fs.statSync(p).isDirectory()) {
      const idx = path.join(p, 'index.cjs');
      if (fs.existsSync(idx)) {
        entry = idx;
      } else {
        continue;
      }
    }
    return entry;
  }
  throw new Error(
    'Could not locate official WorkBuddy native/turing-sdk. Pass --sdk <path> or set WB_TURING_SDK_DIR.'
  );
}

function readSdkVariant(sdkEntry) {
  const baseDir = path.dirname(path.resolve(sdkEntry));
  const candidates = [
    path.join(baseDir, 'build', 'Release', 'turing-sdk-variant.json'),
    path.join(baseDir, 'turing-sdk-variant.json'),
  ];
  for (const p of candidates) {
    if (!fs.existsSync(p)) continue;
    try {
      const raw = JSON.parse(fs.readFileSync(p, 'utf8'));
      if (raw && typeof raw.variant === 'string') {
        return raw.variant.trim().toLowerCase();
      }
    } catch {}
  }
  return '';
}

function validateSdkVariant(sdkEntry, channel, allowMismatch) {
  const variant = readSdkVariant(sdkEntry);
  if (!variant || allowMismatch) return variant;
  if (variant === 'overseas' && DOMESTIC_CHANNELS.has(channel)) {
    throw new Error(
      `SDK variant mismatch: variant="overseas" cannot be used with domestic channel=${channel} (use --allow-mismatch to override)`
    );
  }
  if (variant === 'domestic' && OVERSEAS_CHANNELS.has(channel)) {
    throw new Error(
      `SDK variant mismatch: variant="domestic" cannot be used with overseas channel=${channel} (use --allow-mismatch to override)`
    );
  }
  return variant;
}

// Child worker mode: runs strictly inside a per-account redirected env so the
// native TuringShieldSDK singleton state cannot bleed across accounts.
async function runWorker(args) {
  const sdkEntry = path.resolve(args.sdk || '');
  const channel = intFlag(args, 'channel', DEFAULT_CHANNEL, 1, 999999999);
  const product = String(args.product || DEFAULT_PRODUCT);
  const version = String(args.version || DEFAULT_VERSION);
  const timeoutMs = intFlag(args, 'timeout-ms', DEFAULT_TIMEOUT_MS, 1000, 120000);

  const t0 = Date.now();
  const sdk = require(sdkEntry);
  if (typeof sdk.isSupported === 'function' && !sdk.isSupported()) {
    const errMsg = typeof sdk.getLoadError === 'function' ? sdk.getLoadError() : 'unsupported platform';
    throw new Error(`turing-sdk unavailable: ${errMsg}`);
  }
  sdk.configure(channel, product, version, false);
  const rawToken = await sdk.fetchDeviceToken({
    usingCachedMessage: true,
    includesOutdatedMessage: false,
    includesDeviceInfo: true,
    timeoutMs,
  });
  const token = typeof rawToken === 'string' ? rawToken.trim() : '';
  if (!isValidToken(token)) {
    throw new Error(`SDK returned invalid token (len=${token.length})`);
  }
  const elapsedMs = Date.now() - t0;
  // Emit ONLY one structured JSON line to stdout for parent consumption.
  process.stdout.write(JSON.stringify({ ok: true, token, elapsedMs }) + '\n');
  // Exit cleanly so native handles release promptly.
  process.exit(0);
}

function fetchTokenIsolated({ sdkEntry, profileDir, channel, product, version, timeoutMs }) {
  const subdirs = {
    LOCALAPPDATA: path.join(profileDir, 'localappdata'),
    APPDATA: path.join(profileDir, 'appdata'),
    USERPROFILE: path.join(profileDir, 'userprofile'),
    HOME: path.join(profileDir, 'userprofile'),
    TEMP: path.join(profileDir, 'tmp'),
    TMP: path.join(profileDir, 'tmp'),
  };
  for (const dir of Object.values(subdirs)) {
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  }
  const env = { ...process.env, ...subdirs };
  const childArgs = [
    __filename,
    '--worker',
    '--sdk', sdkEntry,
    '--channel', String(channel),
    '--product', product,
    '--version', version,
    '--timeout-ms', String(timeoutMs),
  ];
  const stdout = execFileSync(process.execPath, childArgs, {
    env,
    encoding: 'utf8',
    timeout: timeoutMs + 15000,
    maxBuffer: 4 * 1024 * 1024,
    windowsHide: true,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  const lines = stdout.trim().split(/\r?\n/).filter(Boolean);
  for (let i = lines.length - 1; i >= 0; i--) {
    try {
      const parsed = JSON.parse(lines[i]);
      if (parsed && parsed.ok && typeof parsed.token === 'string') {
        if (!isValidToken(parsed.token)) {
          throw new Error('worker produced invalid device token');
        }
        return { token: parsed.token, elapsedMs: parsed.elapsedMs || 0 };
      }
    } catch {}
  }
  throw new Error('worker did not return a valid token payload');
}

function httpRequest(method, urlStr, headers, bodyBuf, timeoutMs = 10000) {
  return new Promise((resolve, reject) => {
    const u = new URL(urlStr);
    const mod = u.protocol === 'https:' ? https : http;
    const req = mod.request(
      {
        protocol: u.protocol,
        hostname: u.hostname,
        port: u.port || (u.protocol === 'https:' ? 443 : 80),
        path: u.pathname + u.search,
        method,
        headers,
        timeout: timeoutMs,
      },
      (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => {
          resolve({
            status: res.statusCode || 0,
            body: Buffer.concat(chunks).toString('utf8'),
          });
        });
      }
    );
    req.on('timeout', () => {
      req.destroy(new Error(`HTTP timeout after ${timeoutMs}ms`));
    });
    req.on('error', reject);
    if (bodyBuf) req.write(bodyBuf);
    req.end();
  });
}

function authHeaderValue(apiKey) {
  // Keyless wb2api panels enforce a non-empty Authorization header for CSRF protection on write methods.
  return 'Bearer ' + (apiKey && apiKey.trim() ? apiKey.trim() : 'local-feeder');
}

async function discoverCNAccounts(gatewayBase, apiKey, includeDisabled) {
  const url = gatewayBase.replace(/\/+$/, '') + '/panel/api/overview';
  const headers = {};
  if (apiKey && apiKey.trim()) {
    headers.Authorization = 'Bearer ' + apiKey.trim();
  }
  const resp = await httpRequest('GET', url, headers, null, 10000);
  if (resp.status !== 200) {
    throw new Error(`GET /panel/api/overview failed: HTTP ${resp.status}`);
  }
  const data = JSON.parse(resp.body);
  const accounts = Array.isArray(data.accounts) ? data.accounts : [];
  const uids = [];
  for (const a of accounts) {
    if (!a || typeof a.uid !== 'string' || !SAFE_UID_RE.test(a.uid)) continue;
    const realm = String(a.realm || 'cn').toLowerCase();
    if (realm === 'global') continue;
    if (!includeDisabled && a.disabled) continue;
    uids.push(a.uid);
  }
  return uids;
}

async function pushTokenToGateway(gatewayBase, apiKey, uid, token, ttlSec) {
  const base = gatewayBase.replace(/\/+$/, '');
  const endpoint = uid
    ? `${base}/panel/api/accounts/${encodeURIComponent(uid)}/device_token`
    : `${base}/panel/api/device_token`;
  const payload = Buffer.from(JSON.stringify({ token, ttl_seconds: ttlSec }), 'utf8');
  const headers = {
    'Content-Type': 'application/json',
    'Content-Length': String(payload.length),
    Authorization: authHeaderValue(apiKey),
  };
  const resp = await httpRequest('PUT', endpoint, headers, payload, 10000);
  if (resp.status !== 200) {
    throw new Error(`PUT ${uid ? 'account' : 'global'} device_token failed: HTTP ${resp.status} ${resp.body.slice(0, 160)}`);
  }
  return JSON.parse(resp.body);
}

function writeFileAtomic(filePath, content) {
  const dir = path.dirname(filePath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const tmp = `${filePath}.tmp.${process.pid}.${Date.now()}`;
  fs.writeFileSync(tmp, content + '\n', { encoding: 'utf8', mode: 0o600 });
  fs.renameSync(tmp, filePath);
}

function tsNow() {
  const d = new Date();
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

let activeLogFile = '';
const MAX_LOG_FILE_BYTES = 1024 * 1024;

function appendLogFile(line) {
  if (!activeLogFile) return;
  try {
    fs.mkdirSync(path.dirname(activeLogFile), { recursive: true });
    try {
      const st = fs.statSync(activeLogFile);
      if (st.size >= MAX_LOG_FILE_BYTES) {
        fs.renameSync(activeLogFile, activeLogFile + '.1');
      }
    } catch {}
    fs.appendFileSync(activeLogFile, line + '\n', 'utf8');
  } catch {}
}

function logInfo(msg) {
  const line = `[${tsNow()}] [feeder] ${msg}`;
  console.log(line);
  appendLogFile(line);
}

function logErr(msg) {
  const line = `[${tsNow()}] [feeder] ERROR: ${msg}`;
  console.error(line);
  appendLogFile(line);
}

async function runCycle(cfg) {
  const targets = [];
  if (cfg.uid) {
    if (!SAFE_UID_RE.test(cfg.uid)) {
      throw new Error(`Invalid --uid: ${cfg.uid}`);
    }
    targets.push({ uid: cfg.uid, profileName: cfg.uid, label: `uid=${cfg.uid.slice(0, 8)}` });
  } else if (cfg.autoCN) {
    const uids = await discoverCNAccounts(cfg.gateway, cfg.apiKey, cfg.includeDisabled);
    for (const uid of uids) {
      targets.push({ uid, profileName: uid, label: `uid=${uid.slice(0, 8)}` });
    }
    if (cfg.pushLoginDefault) {
      targets.push({ uid: '', profileName: '_login_default', label: 'login_default' });
    }
  } else {
    targets.push({ uid: '', profileName: '_login_default', label: 'global' });
  }

  if (targets.length === 0) {
    logInfo('no eligible CN accounts found; nothing to feed this cycle');
    return { ok: 0, fail: 0 };
  }

  let ok = 0;
  let fail = 0;
  for (const t of targets) {
    const profileDir = path.join(cfg.profilesDir, t.profileName);
    try {
      const { token, elapsedMs } = fetchTokenIsolated({
        sdkEntry: cfg.sdkEntry,
        profileDir,
        channel: cfg.channel,
        product: cfg.product,
        version: cfg.version,
        timeoutMs: cfg.timeoutMs,
      });
      const prefix = token.slice(0, 3);
      const segs = token.split('#').length;
      if (cfg.dryRun) {
        logInfo(`${t.label}: dry-run ok len=${token.length} prefix=${prefix} segs=${segs} elapsed=${elapsedMs}ms`);
        ok++;
        continue;
      }
      if (cfg.outFile && targets.length === 1) {
        writeFileAtomic(cfg.outFile, token);
      }
      if (cfg.outDir) {
        const fname = t.uid ? `${t.uid}.txt` : 'default.txt';
        writeFileAtomic(path.join(cfg.outDir, fname), token);
      }
      if (cfg.gateway) {
        await pushTokenToGateway(cfg.gateway, cfg.apiKey, t.uid, token, cfg.ttlSec);
      }
      logInfo(`${t.label}: pushed ok len=${token.length} prefix=${prefix} segs=${segs} ttl=${cfg.ttlSec}s elapsed=${elapsedMs}ms`);
      ok++;
    } catch (err) {
      logErr(`${t.label}: ${err && err.message ? err.message : String(err)}`);
      fail++;
    }
  }
  return { ok, fail };
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  if (boolFlag(args, 'help')) {
    printHelp();
    return;
  }
  if (boolFlag(args, 'worker')) {
    await runWorker(args);
    return;
  }
  if (args['log-file']) {
    activeLogFile = path.resolve(String(args['log-file']));
  }

  const sdkEntry = resolveSdkEntry(args.sdk);
  const channel = intFlag(args, 'channel', Number(process.env.WB_TURING_CHANNEL || DEFAULT_CHANNEL), 1, 999999999);
  const allowMismatch = boolFlag(args, 'allow-mismatch');
  const variant = validateSdkVariant(sdkEntry, channel, allowMismatch);

  const daemon = boolFlag(args, 'daemon');
  const once = boolFlag(args, 'once') || !daemon;
  const uid = args.uid ? String(args.uid).trim() : '';
  const outFile = args.out ? path.resolve(args.out) : '';
  const outDir = args['out-dir'] ? path.resolve(args['out-dir']) : '';
  const gateway = args.push !== undefined ? String(args.push).trim() : (outFile || outDir ? '' : DEFAULT_GATEWAY);
  const apiKey = args['api-key'] !== undefined ? String(args['api-key']) : (process.env.WB2A_API_KEY || '');
  const autoCN = boolFlag(args, 'all-cn') || (!uid && Boolean(gateway));
  const includeDisabled = boolFlag(args, 'include-disabled');
  const pushLoginDefault = !boolFlag(args, 'no-login-default');
  const dryRun = boolFlag(args, 'dry-run');
  const profilesDir = path.resolve(
    args['profiles-dir'] ||
      process.env.WB_TURING_PROFILES_DIR ||
      path.join(os.homedir(), '.workbuddy2api', 'device-profiles')
  );
  const cfg = {
    sdkEntry,
    variant,
    channel,
    product: String(args.product || process.env.WB_TURING_PRODUCT || DEFAULT_PRODUCT),
    version: String(args.version || process.env.WB_TURING_VERSION || DEFAULT_VERSION),
    ttlSec: intFlag(args, 'ttl', DEFAULT_TTL_SEC, 60, 86400),
    intervalSec: intFlag(args, 'interval', DEFAULT_INTERVAL_SEC, 30, 3600),
    timeoutMs: intFlag(args, 'timeout-ms', DEFAULT_TIMEOUT_MS, 1000, 120000),
    gateway,
    apiKey,
    uid,
    autoCN,
    includeDisabled,
    pushLoginDefault,
    outFile,
    outDir,
    profilesDir,
    dryRun,
  };

  logInfo(
    `started mode=${daemon ? 'daemon' : 'once'} variant=${variant || 'unknown'} channel=${cfg.channel} ` +
      `autoCN=${cfg.autoCN} loginDefault=${cfg.pushLoginDefault} ttl=${cfg.ttlSec}s gateway=${cfg.gateway || 'none'}`
  );

  if (once) {
    const res = await runCycle(cfg);
    if (res.fail > 0 && res.ok === 0) {
      process.exit(1);
    }
    return;
  }

  let stopping = false;
  let timer = null;
  const stop = (sig) => {
    if (stopping) return;
    stopping = true;
    if (timer) clearTimeout(timer);
    logInfo(`received ${sig}, exiting`);
    process.exit(0);
  };
  process.on('SIGINT', () => stop('SIGINT'));
  process.on('SIGTERM', () => stop('SIGTERM'));

  const loop = async () => {
    if (stopping) return;
    try {
      await runCycle(cfg);
    } catch (err) {
      logErr(`cycle failed: ${err && err.message ? err.message : String(err)}`);
    }
    if (stopping) return;
    const jitterMs = Math.floor((Math.random() * 20 - 10) * 1000);
    const delayMs = Math.max(15000, cfg.intervalSec * 1000 + jitterMs);
    timer = setTimeout(loop, delayMs);
  };
  await loop();
}

if (require.main === module) {
  main().catch((err) => {
    logErr(err && err.message ? err.message : String(err));
    process.exit(1);
  });
}

module.exports = {
  parseArgs,
  isValidToken,
  validateSdkVariant,
  authHeaderValue,
  discoverCNAccounts,
  pushTokenToGateway,
  writeFileAtomic,
};
