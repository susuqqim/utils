#!/usr/bin/env sh
# ============================================================================
# wb2api-update.sh —— Linux 命令行 / cron 自更新（对标 wb2api-update.ps1）
#
#   检查：      wb2api check-update
#   更新：      wb2api update
#   仅替换：    wb2api update --no-restart
#
# 用法：
#   sh wb2api-update.sh [--check] [--force] [--quiet] [--no-restart]
#                       [--config <path>] [--bin <path>] [--base-url <url>]
#
# 环境变量：
#   WB2API_PREFIX          安装前缀（默认 ~/.local）
#   WB2API_HOME            数据目录（默认 ~/.workbuddy2api）
#   WB2A_UPDATE_BASE       清单来源覆盖（内网镜像 / 离线测试）
#   WB2A_UPDATE_CHANNEL    preview => preview.json，其余 => latest.json
#
# 锁：与网关内置自更新共用 <配置目录>/update.lock（Go 侧 selfupdate 的
#     DataDir/update.lock，DataDir = 配置所在目录）——CLI 与面板不会互相踩踏。
#
# 流程：拉清单 -> 比版本 -> 排他锁 -> 下载+强制 SHA256/ELF 校验 -> 备份
#       -> 停服 -> 原子替换 -> 启服 -> /healthz 轮询 -> 失败自动回滚
#
# 健康判据：HTTP 200 或 503 且 body 里 "service":"workbuddy2api" 即视为
#   **进程已存活**。503 只是账号池全部冷却/禁用（healthy=0），进程本身是活的，
#   绝不能因此回滚（P1-1）。
#
# 退出码：
#   0  已是最新 / 更新成功 / --no-restart 替换成功
#   1  服务未起来，已自动回滚到旧版本
#   2  参数错误
#   3  所有清单来源都不可达
#   4  没有任何产物通过 SHA256 + ELF 校验（拒绝安装）
#   5  平台不支持（非 Linux / 架构未知），或二进制已替换但未检测到托管服务
#   6  旧进程 10 秒内未退出（已中止更新，原二进制未改动）/ 回滚后旧版本仍不健康
#   7  备份/替换失败
#   8  另一个更新正在进行（锁被占用）
#  10  --check 发现有可用更新
# ============================================================================
set -u

PROG="wb2api-update"
CHECK_ONLY=0
FORCE=0
QUIET=0
NO_RESTART=0
CFG_PATH=""
BIN_PATH=""
BASE_URL_OPT=""
# --base-url 是"严格覆盖"：只从该地址取清单，绝不回落到公网源。
# （仅设置 WB2A_UPDATE_BASE 环境变量时保持"前置优先"的行为，见下。）
BASE_URL_FORCED=0

usage() {
  cat <<'USAGE'
wb2api-update.sh —— WorkBuddy2API Linux 自更新

  --check              只检查是否有新版本（有更新时退出码 10）
  --force              远端与本地同版本也重新安装
  --quiet              只输出错误
  --config <path>      指定 config.json（默认 $WB2API_HOME/config.json）
  --bin <path>         指定要替换的二进制（默认 $WB2API_PREFIX/lib/workbuddy2api/wb2api）
  --no-restart         只替换二进制，不停止/启动服务
  --base-url <url>     严格只从该地址取清单（离线/内网镜像；不回落到公网）
  -h, --help           显示本帮助
USAGE
}

usage_err() { printf '参数错误: %s\n' "$*" >&2; usage >&2; exit 2; }

while [ $# -gt 0 ]; do
  case "$1" in
    --check)      CHECK_ONLY=1 ;;
    --force)      FORCE=1 ;;
    --quiet)      QUIET=1 ;;
    --no-restart) NO_RESTART=1 ;;
    --config)     [ $# -ge 2 ] || usage_err '--config 需要路径'; shift; CFG_PATH="$1" ;;
    --config=*)   CFG_PATH="${1#--config=}" ;;
    --bin)        [ $# -ge 2 ] || usage_err '--bin 需要路径'; shift; BIN_PATH="$1" ;;
    --bin=*)      BIN_PATH="${1#--bin=}" ;;
    --base-url)   [ $# -ge 2 ] || usage_err '--base-url 需要 URL'; shift; BASE_URL_OPT="$1"; BASE_URL_FORCED=1 ;;
    --base-url=*) BASE_URL_OPT="${1#--base-url=}"; BASE_URL_FORCED=1 ;;
    -h|--help)    usage; exit 0 ;;
    *)            usage_err "未知参数: $1" ;;
  esac
  shift
done

# --- 路径 -------------------------------------------------------------------
# WB2A_UPDATE_BASE 环境变量：只做"前置优先"（内网镜像先试，失败仍可回落公网）；
# 显式 --base-url 才切换成严格覆盖（BASE_URL_FORCED=1）。
if [ -z "$BASE_URL_OPT" ]; then
  BASE_URL_OPT="${WB2A_UPDATE_BASE:-}"
fi

PREFIX="${WB2API_PREFIX:-$HOME/.local}"
HOME_DIR="${WB2API_HOME:-$HOME/.workbuddy2api}"
LIB_DIR="$PREFIX/lib/workbuddy2api"
BIN="${BIN_PATH:-$LIB_DIR/wb2api}"
BIN_DIR=$(dirname -- "$BIN")
CFG="${CFG_PATH:-$HOME_DIR/config.json}"
VERSION_FILE="$BIN_DIR/version.txt"

# 数据目录 = config.json 所在目录（网关启动后会 chdir 到那里，Go 侧 selfupdate
# 的 DataDir 就是 os.Getwd()），所以锁/pidfile 都与内置自更新、launcher 对齐。
DATA_DIR=$(CDPATH= cd -- "$(dirname -- "$CFG")" 2>/dev/null && pwd) || DATA_DIR="$HOME_DIR"
LOCK_FILE="$DATA_DIR/update.lock"
PID_FILE="$DATA_DIR/run.pid"

LOG=""
[ -d "$BIN_DIR" ] && LOG="$BIN_DIR/update.log"

log() {
  [ "$QUIET" -eq 0 ] && printf '%s\n' "$*"
  if [ -n "$LOG" ]; then
    printf '[%s] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >> "$LOG" 2>/dev/null || true
  fi
  return 0
}
die() { # die <code> <message...>
  code="$1"; shift
  printf '错误: %s\n' "$*" >&2
  if [ -n "$LOG" ]; then
    printf '[%s] ERROR: %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >> "$LOG" 2>/dev/null || true
  fi
  exit "$code"
}

# --- 平台识别（只支持 Linux 静态产物） --------------------------------------
OS_RAW=$(uname -s 2>/dev/null || echo unknown)
ARCH_RAW=$(uname -m 2>/dev/null || echo unknown)
case "$OS_RAW" in
  Linux) ;;
  *) printf '错误: 本脚本只支持 Linux（当前: %s）。Windows 请用 wb2api-update.ps1。\n' "$OS_RAW" >&2; exit 5 ;;
esac
case "$ARCH_RAW" in
  x86_64|amd64)  ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) printf '错误: 不支持的架构: %s（仅支持 x86_64 / aarch64）\n' "$ARCH_RAW" >&2; exit 5 ;;
esac

# --- 更新通道与清单来源（与 internal/panel/update.go 保持一致） -------------
OWNER=susuqqim
REPO=utils
CH_RAW="${WB2A_UPDATE_CHANNEL:-stable}"
CH_LOW=$(printf '%s' "$CH_RAW" | tr 'A-Z' 'a-z')
if [ "$CH_LOW" = "preview" ]; then MANIFEST_NAME=preview.json; else MANIFEST_NAME=latest.json; fi

WORK=$(mktemp -d "${TMPDIR:-/tmp}/wb2api-update.XXXXXX" 2>/dev/null || true)
if [ -z "$WORK" ] || [ ! -d "$WORK" ]; then
  WORK="${TMPDIR:-/tmp}/wb2api-update.$$"
  mkdir -p "$WORK" || { echo "错误: 无法创建临时目录 $WORK" >&2; exit 2; }
fi

LOCK_HELD=0

# 锁内容与 Go 侧一致：pid=<pid> at=<RFC3339>
lock_owner_pid() { sed -n 's/^pid=\([0-9][0-9]*\).*/\1/p' "$LOCK_FILE" 2>/dev/null | head -1; }
write_lock() {
  ( set -C; printf 'pid=%s at=%s\n' "$$" "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" > "$LOCK_FILE" ) 2>/dev/null
}

cleanup() {
  if [ "${NEW_BIN:-}" != "" ]; then rm -f "$NEW_BIN" 2>/dev/null || true; fi
  if [ "$LOCK_HELD" -eq 1 ]; then
    owner=$(lock_owner_pid)
    if [ "$owner" = "$$" ]; then rm -f "$LOCK_FILE" 2>/dev/null || true; fi
  fi
  rm -rf "$WORK" 2>/dev/null || true
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT TERM HUP

# --- 网络：先直连（--noproxy），失败再回退系统代理 --------------------------
if command -v curl >/dev/null 2>&1; then
  HAVE_CURL=1
elif command -v wget >/dev/null 2>&1; then
  HAVE_CURL=0
else
  die 2 '需要 curl 或 wget'
fi

fetch_direct() { # <url> <out>
  if [ "$HAVE_CURL" -eq 1 ]; then
    curl -fsSL --noproxy '*' --connect-timeout 10 -m 180 -o "$2" "$1" >/dev/null 2>&1
    return $?
  fi
  ( unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY
    wget -q --timeout=30 -O "$2" "$1" ) >/dev/null 2>&1
  return $?
}

fetch_proxied() { # <url> <out>
  if [ "$HAVE_CURL" -eq 1 ]; then
    curl -fsSL --connect-timeout 10 -m 180 -o "$2" "$1" >/dev/null 2>&1
    return $?
  fi
  wget -q --timeout=30 -O "$2" "$1" >/dev/null 2>&1
  return $?
}

fetch_any() { # <url> <out>
  [ -f "$2" ] && rm -f "$2"
  fetch_direct "$1" "$2" && [ -s "$2" ] && return 0
  fetch_proxied "$1" "$2" && [ -s "$2" ] && return 0
  return 1
}

# --- 清单候选源 -------------------------------------------------------------
# 显式 --base-url：严格只用该地址（离线/内网镜像语义必须准确，绝不静默回落公网）。
# 仅 WB2A_UPDATE_BASE：把它放到最前面，失败后才回落公网源。
: > "$WORK/sources"
if [ -n "$BASE_URL_OPT" ]; then
  printf '%s\n' "${BASE_URL_OPT%/}/$MANIFEST_NAME" >> "$WORK/sources"
fi
if [ "$BASE_URL_FORCED" -eq 0 ]; then
  printf '%s\n' "https://raw.githubusercontent.com/$OWNER/$REPO/main/$MANIFEST_NAME" >> "$WORK/sources"
  printf '%s\n' "https://cdn.jsdelivr.net/gh/$OWNER/$REPO@main/$MANIFEST_NAME" >> "$WORK/sources"
  printf '%s\n' "https://gcore.jsdelivr.net/gh/$OWNER/$REPO@main/$MANIFEST_NAME" >> "$WORK/sources"
  # 预发布清单只放 main 分支（releases/latest 只指向最新正式版）
  if [ "$CH_LOW" != "preview" ]; then
    printf '%s\n' "https://github.com/$OWNER/$REPO/releases/latest/download/$MANIFEST_NAME" >> "$WORK/sources"
  fi
fi
# github.com 直连地址再套 gh-proxy 前缀（唯一实测可用的代理）；
# 显式 --base-url 时不做任何扩展，保证"只从该地址取清单"。
if [ "$BASE_URL_FORCED" -eq 0 ]; then
  grep '^https://github\.com/' "$WORK/sources" 2>/dev/null | sed 's|^|https://gh-proxy.com/|' > "$WORK/sources.proxy" || true
  cat "$WORK/sources.proxy" >> "$WORK/sources"
fi

MANIFEST_URL=""
fetch_manifest() {
  while IFS= read -r u; do
    [ -n "$u" ] || continue
    log "清单来源: $u"
    if fetch_any "$u" "$WORK/manifest.json"; then
      MANIFEST_URL="$u"
      return 0
    fi
  done < "$WORK/sources"
  return 1
}

if ! fetch_manifest; then
  if [ "$BASE_URL_FORCED" -eq 1 ]; then
    die 3 "--base-url 指定的清单不可达：${BASE_URL_OPT%/}/$MANIFEST_NAME（严格模式不回落公网）"
  fi
  die 3 '所有清单来源都不可达（GitHub / jsDelivr / gh-proxy 均失败）'
fi

# --- 解析清单：version + binaries["linux/<arch>"] ---------------------------
# 输出 4 行到 $WORK/meta：version / url / sha256 / size
parse_manifest() { # <file> <arch>
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$1" "$2" > "$WORK/meta" 2>/dev/null <<'PYEOF'
import json, sys
try:
    with open(sys.argv[1], 'r', encoding='utf-8-sig') as f:
        d = json.load(f)
except Exception:
    sys.exit(1)
key = 'linux/' + sys.argv[2]
b = (d.get('binaries') or {}).get(key)
if isinstance(b, dict):
    urls = b.get('urls') or []
    url = b.get('url') or (urls[0] if urls else '')
    sha = b.get('sha256') or ''
    size = b.get('size') or 0
else:
    urls = d.get('urls') or []
    url = urls[0] if urls else ''
    sha = d.get('sha256') or ''
    size = d.get('size') or 0
ver = d.get('version') or ''
print(ver)
print(url)
print(sha)
print(size)
if not ver or not url or not sha:
    sys.exit(1)
PYEOF
    if [ $? -eq 0 ] && [ -s "$WORK/meta" ]; then return 0; fi
  fi

  if command -v jq >/dev/null 2>&1; then
    jq -r --arg k "linux/$2" '
      (if (.binaries[$k] // null) != null then
         [ (.version // ""),
           ((.binaries[$k].url) // ((.binaries[$k].urls // [])[0]) // ""),
           (.binaries[$k].sha256 // ""),
           ((.binaries[$k].size // 0) | tostring) ]
       else
         [ (.version // ""),
           ((.urls // [])[0] // ""),
           (.sha256 // ""),
           ((.size // 0) | tostring) ]
       end) | .[]' "$1" > "$WORK/meta" 2>/dev/null
    if [ $? -eq 0 ] && [ -s "$WORK/meta" ] &&
       [ -n "$(sed -n '1p' "$WORK/meta")" ] &&
       [ -n "$(sed -n '2p' "$WORK/meta")" ] &&
       [ -n "$(sed -n '3p' "$WORK/meta")" ]; then
      return 0
    fi
  fi

  # 纯 sh 降级解析（对象是扁平的，用 tr 压成一行后按 key 取块）
  flat=$(tr '\r\n' '  ' < "$1")
  key="linux/$2"
  ver=$(printf '%s' "$flat" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
  block=$(printf '%s' "$flat" | sed -n "s|.*\"$key\"[[:space:]]*:[[:space:]]*{\([^}]*\)}.*|\1|p" | head -1)
  if [ -n "$block" ]; then
    url=$(printf '%s' "$block" | sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
    sha=$(printf '%s' "$block" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
    size=$(printf '%s' "$block" | sed -n 's/.*"size"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' | head -1)
  else
    url=$(printf '%s' "$flat" | sed -n 's/.*"urls"[[:space:]]*:[[:space:]]*\[[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
    sha=$(printf '%s' "$flat" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
    size=$(printf '%s' "$flat" | sed -n 's/.*"size"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' | head -1)
  fi
  [ -n "$size" ] || size=0
  [ -n "$ver" ] && [ -n "$url" ] && [ -n "$sha" ] || return 1
  printf '%s\n' "$ver" "$url" "$sha" "$size" > "$WORK/meta"
  return 0
}

parse_manifest "$WORK/manifest.json" "$ARCH" ||
  die 3 "清单解析失败：缺少 binaries[\"linux/$ARCH\"]（或旧格式的 urls/sha256）：$MANIFEST_URL"

VERSION_REMOTE=$(sed -n '1p' "$WORK/meta" | tr -d ' \r')
DL_URL=$(sed -n '2p' "$WORK/meta" | tr -d ' \r')
DL_SHA=$(sed -n '3p' "$WORK/meta" | tr -d ' \r' | tr 'A-Z' 'a-z')
DL_SIZE=$(sed -n '4p' "$WORK/meta" | tr -d ' \r')
[ -n "$DL_SIZE" ] || DL_SIZE=0

# --- /healthz 探测 ----------------------------------------------------------
# 关键（P1-1）：网关在账号池全部冷却/禁用时返回 **503 + 合法 JSON**
# （{"healthy":0,"total":N,"service":"workbuddy2api",...}），进程是活的。
# 因此这里绝不能用 curl -f（会把 503 当传输失败），必须拿到状态码 + body；
# 200/503 且 body 是本服务 -> 判定"已存活启动成功"，不看 healthy 数量。
health_url() {
  listen=''
  if [ -f "$CFG" ]; then
    listen=$(sed -n 's/.*"listen"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CFG" 2>/dev/null | head -1)
  fi
  [ -n "$listen" ] || listen='127.0.0.1:17963'
  case "$listen" in
    0.0.0.0:*) listen="127.0.0.1:${listen#0.0.0.0:}" ;;
    \[::\]:*)  listen="127.0.0.1:${listen#\[::\]:}" ;;
    :*)        listen="127.0.0.1$listen" ;;
  esac
  printf 'http://%s/healthz' "$listen"
}

# 老 wget（< 1.16）没有 --content-on-error，拿不到 5xx 的响应体
WGET_CONTENT_ON_ERROR=0
if [ "$HAVE_CURL" -eq 0 ]; then
  if wget --help 2>&1 | grep -q -- '--content-on-error'; then WGET_CONTENT_ON_ERROR=1; fi
fi

# 输出 "<body>\n<status-code>"；拿不到 HTTP 状态行则失败
wget_probe() { # <url> <1=直连|2=系统代理>
  wp_url="$1"; wp_mode="$2"
  wp_out="$WORK/wget.body.$$"
  wp_hdr="$WORK/wget.hdr.$$"
  rm -f "$wp_out" "$wp_hdr"
  if [ "$wp_mode" -eq 1 ]; then
    if [ "$WGET_CONTENT_ON_ERROR" -eq 1 ]; then
      ( unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY
        wget -q --server-response --content-on-error -O "$wp_out" "$wp_url" ) >"$wp_hdr" 2>&1 || true
    else
      ( unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY
        wget -q --server-response -O "$wp_out" "$wp_url" ) >"$wp_hdr" 2>&1 || true
    fi
  else
    if [ "$WGET_CONTENT_ON_ERROR" -eq 1 ]; then
      wget -q --server-response --content-on-error -O "$wp_out" "$wp_url" >"$wp_hdr" 2>&1 || true
    else
      wget -q --server-response -O "$wp_out" "$wp_url" >"$wp_hdr" 2>&1 || true
    fi
  fi
  wp_code=$(sed -n 's/^[[:space:]]*HTTP\/[0-9.]*[[:space:]]\{1,\}\([0-9][0-9][0-9]\).*$/\1/p' "$wp_hdr" 2>/dev/null | tail -1)
  [ -n "$wp_code" ] || return 1
  if [ -f "$wp_out" ]; then cat "$wp_out"; fi
  printf '\n%s\n' "$wp_code"
  return 0
}

# 结果落在全局变量里（命令替换是子 shell，不能靠 $(health_probe) 带回 HTTP_CODE）
HTTP_CODE=""
HEALTH_BODY=""
health_probe() {
  HTTP_CODE=""
  HEALTH_BODY=""
  hp_url=$(health_url)
  attempt=0
  while [ "$attempt" -lt 2 ]; do
    attempt=$((attempt + 1))
    if [ "$HAVE_CURL" -eq 1 ]; then
      if [ "$attempt" -eq 1 ]; then
        hp_resp=$(curl -sS -m 5 --noproxy '*' -w '\n%{http_code}' "$hp_url" 2>/dev/null) || hp_resp=""
      else
        hp_resp=$(curl -sS -m 5 -w '\n%{http_code}' "$hp_url" 2>/dev/null) || hp_resp=""
      fi
    else
      hp_resp=$(wget_probe "$hp_url" "$attempt") || hp_resp=""
    fi
    [ -n "$hp_resp" ] || continue
    hp_code=$(printf '%s\n' "$hp_resp" | tail -n 1 | tr -d '\r ')
    case "$hp_code" in
      200|503)
        HTTP_CODE="$hp_code"
        HEALTH_BODY=$(printf '%s\n' "$hp_resp" | sed '$d')
        return 0
        ;;
    esac
  done
  return 1
}

health_ok() {
  health_probe || return 1
  # 200 = 正常；503 = 进程存活但账号池全部不可用（合法健康响应，不能回滚）
  case "$HTTP_CODE" in
    200|503) ;;
    *) return 1 ;;
  esac
  if [ -n "$HEALTH_BODY" ]; then
    printf '%s' "$HEALTH_BODY" | grep -qE '"service"[[:space:]]*:[[:space:]]*"workbuddy2api"' || return 1
    return 0
  fi
  # body 为空：只有老 wget 丢失 5xx 响应体时才会走到这里；端口确实用 503 应答
  [ "$HTTP_CODE" = "503" ]
}

# --- 本地版本：version.txt -> 二进制 -version -> /healthz -> 0.0.0 ----------
bin_version() { # 打印二进制内嵌版本（Go 侧 -version），失败输出空
  [ -x "$1" ] || return 1
  if command -v timeout >/dev/null 2>&1; then
    timeout 5 "$1" -version 2>/dev/null
  else
    "$1" -version 2>/dev/null
  fi
}

LOCAL_VERSION=""
if [ -f "$VERSION_FILE" ]; then
  LOCAL_VERSION=$(head -n 1 "$VERSION_FILE" 2>/dev/null | tr -d ' \r')
fi
if [ -z "$LOCAL_VERSION" ]; then
  LOCAL_VERSION=$(bin_version "$BIN" | head -n 1 | tr -d '\r' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
  case "$LOCAL_VERSION" in
    [0-9]*) ;;
    *) LOCAL_VERSION="" ;;
  esac
fi
if [ -z "$LOCAL_VERSION" ]; then
  if health_probe; then
    LOCAL_VERSION=$(printf '%s' "$HEALTH_BODY" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
  fi
fi
[ -n "$LOCAL_VERSION" ] || LOCAL_VERSION=0.0.0

log "清单 OK（$MANIFEST_URL）：远端=$VERSION_REMOTE 本地=$LOCAL_VERSION 平台=linux/$ARCH"

# --- 版本比较（与 Go 侧 panel.compareVersion 语义一致） ---------------------
# 忽略 -panel 这类构建变体后缀；-preview.N/-rc.N 等预发布比同号正式版旧。
version_cmp() { # <a> <b> -> 1 / 0 / -1
  awk -v A="$1" -v B="$2" '
    function splitpre(v, arr,   i) {
      i = index(v, "-")
      if (i > 0) { arr["core"] = substr(v, 1, i - 1); arr["pre"] = substr(v, i + 1) }
      else { arr["core"] = v; arr["pre"] = "" }
    }
    function leading(s,   n, i, c, got) {
      n = 0; got = 0
      for (i = 1; i <= length(s); i++) {
        c = substr(s, i, 1)
        if (c < "0" || c > "9") break
        n = n * 10 + (c + 0); got = 1
      }
      if (!got) return 0
      return n
    }
    function allnum(s,   i, c) {
      if (s == "") return 0
      for (i = 1; i <= length(s); i++) {
        c = substr(s, i, 1)
        if (c < "0" || c > "9") return 0
      }
      return 1
    }
    function ispre(p,   l) {
      l = tolower(p)
      return (substr(l, 1, 7) == "preview" || substr(l, 1, 2) == "rc" ||
              substr(l, 1, 5) == "alpha"   || substr(l, 1, 4) == "beta")
    }
    function cmppre(a, b,   pa, pb, la, lb, i) {
      la = split(a, pa, "."); lb = split(b, pb, ".")
      for (i = 1; i <= la || i <= lb; i++) {
        if (i > la) return -1
        if (i > lb) return 1
        if (allnum(pa[i]) && allnum(pb[i])) {
          if ((pa[i] + 0) != (pb[i] + 0)) return ((pa[i] + 0) > (pb[i] + 0)) ? 1 : -1
          continue
        }
        if (pa[i] != pb[i]) return (pa[i] > pb[i]) ? 1 : -1
      }
      return 0
    }
    BEGIN {
      splitpre(A, x); splitpre(B, y)
      na = split(x["core"], va, "."); nb = split(y["core"], vb, ".")
      n = (na > nb) ? na : nb
      for (i = 1; i <= n; i++) {
        ai = (i <= na) ? leading(va[i]) : 0
        bi = (i <= nb) ? leading(vb[i]) : 0
        if (ai != bi) { print (ai > bi) ? 1 : -1; exit }
      }
      pa = x["pre"]; pb = y["pre"]
      if (pa == "" && pb == "") { print 0; exit }
      if (pa == "") { print (ispre(pb) ? 1 : 0); exit }
      if (pb == "") { print (ispre(pa) ? -1 : 0); exit }
      ap = ispre(pa); bp = ispre(pb)
      if (!ap && !bp) { print 0; exit }
      if (ap && !bp) { print -1; exit }
      if (!ap && bp) { print 1; exit }
      print cmppre(pa, pb)
    }'
}

NEED=0
if [ "$FORCE" -eq 1 ]; then
  NEED=1
else
  CMP=$(version_cmp "$VERSION_REMOTE" "$LOCAL_VERSION")
  [ -n "$CMP" ] || CMP=0
  if [ "$CMP" -gt 0 ]; then
    NEED=1
  elif [ "$CMP" -lt 0 ]; then
    log "远端 $VERSION_REMOTE 不比本地 $LOCAL_VERSION 新，拒绝降级"
  fi
fi

if [ "$NEED" -eq 0 ]; then
  log '已是最新版本，无需更新'
  exit 0
fi
if [ "$CHECK_ONLY" -eq 1 ]; then
  log "发现新版本：$LOCAL_VERSION -> $VERSION_REMOTE"
  exit 10
fi

# --- 排他锁（与网关内置自更新同一个 <DATA_DIR>/update.lock） ----------------
# P2-3：以前锁在 $BIN_DIR/update.lock，面板自更新（Go selfupdate）看不到，
# 两边可能同时替换二进制。现在统一到 DataDir，并改成原子排他文件创建
# （set -C 的 noclobber 重定向 == O_CREAT|O_EXCL），语义与 Go 侧一致。
acquire_lock() {
  mkdir -p "$DATA_DIR" 2>/dev/null || true
  # 旧版本把锁写成了目录：它一定是残留（新版只用文件），直接清掉
  if [ -d "$LOCK_FILE" ]; then
    log "清理旧版锁目录：$LOCK_FILE"
    rm -rf "$LOCK_FILE" 2>/dev/null || true
  fi
  if write_lock; then
    LOCK_HELD=1
    return 0
  fi
  if [ -n "$(find "$LOCK_FILE" -mmin +30 -print 2>/dev/null | head -1)" ]; then
    log '检测到陈旧锁（>30 分钟），自动接管'
    rm -f "$LOCK_FILE" 2>/dev/null || true
    if write_lock; then
      LOCK_HELD=1
      return 0
    fi
  fi
  return 1
}

if ! acquire_lock; then
  die 8 "另一个更新正在进行（锁：$LOCK_FILE，持有者 pid=$(lock_owner_pid)）"
fi

# --- 下载：主地址 -> gh-proxy 镜像；强制 SHA256 + ELF 校验 -------------------
hash_of() { # <file>
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$1" | awk '{print $NF}'
  else
    printf ''
  fi
}
command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 || \
  command -v openssl >/dev/null 2>&1 || die 2 '需要 sha256sum / shasum / openssl 之一来校验下载'

# P2-8：不只看魔数，还要核对 EI_CLASS/EI_DATA/e_machine，否则会把 32 位或
# 别的架构的 ELF 换到线上（exec 直接失败，服务再也起不来）。
# 只用 od（POSIX），不依赖 xxd / python。
elf_ok() { # <file> <amd64|arm64>
  [ -f "$1" ] || return 1
  case "$2" in
    amd64) elf_want_machine="3e00" ;;
    arm64) elf_want_machine="b700" ;;
    *) return 1 ;;
  esac
  elf_hdr=$(od -An -tx1 -N 20 "$1" 2>/dev/null | tr -d ' \n')
  # 20 字节 = 40 个十六进制字符
  [ "${#elf_hdr}" -eq 40 ] || return 1
  # bytes 0..3 == 7f 45 4c 46
  [ "$(printf '%s' "$elf_hdr" | cut -c1-8)" = "7f454c46" ] || return 1
  # byte 4 EI_CLASS == 02 (ELFCLASS64)
  [ "$(printf '%s' "$elf_hdr" | cut -c9-10)" = "02" ] || return 1
  # byte 5 EI_DATA == 01 (ELFDATA2LSB)
  [ "$(printf '%s' "$elf_hdr" | cut -c11-12)" = "01" ] || return 1
  # bytes 16..17 e_type (LE)：只接受 ET_EXEC(0200) / ET_DYN(0300)，
  # 拒绝 .o(ET_REL=0100)、core(ET_CORE=0400) 之类不可执行的 ELF
  elf_type=$(printf '%s' "$elf_hdr" | cut -c33-36)
  case "$elf_type" in
    0200|0300) ;;
    *) return 1 ;;
  esac
  # bytes 18..19 e_machine (LE)
  [ "$(printf '%s' "$elf_hdr" | cut -c37-40)" = "$elf_want_machine" ]
}

: > "$WORK/urls"
if [ -n "$BASE_URL_OPT" ]; then
  base_name=$(printf '%s' "$DL_URL" | sed 's|.*/||')
  [ -n "$base_name" ] && printf '%s\n' "${BASE_URL_OPT%/}/$base_name" >> "$WORK/urls"
fi
printf '%s\n' "$DL_URL" >> "$WORK/urls"
case "$DL_URL" in
  https://github.com/*) printf '%s\n' "https://gh-proxy.com/$DL_URL" >> "$WORK/urls" ;;
esac

TMP_BIN="$WORK/wb2api.new"
GOT=0
LAST_URL=""
while IFS= read -r u; do
  [ -n "$u" ] || continue
  # --base-url 时镜像地址可能与清单地址相同，避免重复下载
  [ "$u" = "$LAST_URL" ] && continue
  LAST_URL="$u"
  log "下载: $u"
  if ! fetch_any "$u" "$TMP_BIN"; then
    log '  下载失败'
    continue
  fi
  got=$(hash_of "$TMP_BIN")
  if [ "$got" != "$DL_SHA" ]; then
    log "  SHA256 不匹配：期望 $DL_SHA 实得 ${got:-<空>}"
    rm -f "$TMP_BIN"
    continue
  fi
  if [ "$DL_SIZE" != "0" ]; then
    sz=$(wc -c < "$TMP_BIN" | tr -d ' ')
    if [ "$sz" != "$DL_SIZE" ]; then
      log "  大小不匹配：期望 $DL_SIZE 实得 $sz"
      rm -f "$TMP_BIN"
      continue
    fi
  fi
  if ! elf_ok "$TMP_BIN" "$ARCH"; then
    log "  不是 linux/$ARCH 的 ELF64 可执行文件（魔数/字长/字节序/e_machine 校验失败）"
    rm -f "$TMP_BIN"
    continue
  fi
  GOT=1
  break
done < "$WORK/urls"

if [ "$GOT" -ne 1 ]; then
  die 4 '没有任何来源通过 SHA256 + ELF 校验，拒绝安装'
fi
log "下载完成并通过 SHA256 校验：$DL_SHA"

if [ ! -f "$BIN" ]; then
  die 7 "目标二进制不存在：$BIN（请先用 install.sh 安装）"
fi

# --- 服务控制 ---------------------------------------------------------------
LAUNCHER=""
if [ -x "$PREFIX/bin/wb2api" ]; then
  LAUNCHER="$PREFIX/bin/wb2api"
elif [ -x "$LIB_DIR/wb2api-launcher.sh" ]; then
  LAUNCHER="$LIB_DIR/wb2api-launcher.sh"
fi

RUN_MODE=none
if command -v systemctl >/dev/null 2>&1 && systemctl --user cat workbuddy2api.service >/dev/null 2>&1; then
  RUN_MODE=systemd
elif [ -n "$LAUNCHER" ]; then
  RUN_MODE=launcher
fi

# P2-9：pgrep -f "$BIN" 会命中本脚本自己（argv 里的 --bin 路径），以前会白等 10 秒。
# 优先用 launcher/Go 写的 run.pid，其次 pgrep 但必须排除自身与父进程。
bin_process_running() {
  command -v pgrep >/dev/null 2>&1 || return 1
  for p in $(pgrep -f "$BIN" 2>/dev/null); do
    [ "$p" = "$$" ] && continue
    [ "$p" = "${PPID:-0}" ] && continue
    return 0
  done
  return 1
}

# 当前是否有本服务进程在跑：pidfile 优先，其次命令行匹配（排除自身）
service_running() {
  if [ -f "$PID_FILE" ]; then
    sr_pid=$(head -n 1 "$PID_FILE" 2>/dev/null | tr -dc '0-9')
    if [ -n "$sr_pid" ] && kill -0 "$sr_pid" 2>/dev/null; then return 0; fi
  fi
  bin_process_running
}

wait_stopped() {
  # 1) 有 pidfile 就以它为准（最精确，且不会误伤别的进程）
  if [ -f "$PID_FILE" ]; then
    wp_pid=$(head -n 1 "$PID_FILE" 2>/dev/null | tr -dc '0-9')
    if [ -n "$wp_pid" ]; then
      i=0
      while [ "$i" -lt 10 ]; do
        kill -0 "$wp_pid" 2>/dev/null || return 0
        i=$((i + 1))
        sleep 1
      done
      kill -0 "$wp_pid" 2>/dev/null && return 1
      return 0
    fi
  fi
  # 2) 没有 pidfile：按命令行匹配，并排除自己
  i=0
  while [ "$i" -lt 10 ]; do
    bin_process_running || return 0
    i=$((i + 1))
    sleep 1
  done
  bin_process_running && return 1
  return 0
}

# P2-4：旧进程 10 秒内没退出就返回非 0，让调用方中止更新——
# 绝不能带着旧进程继续替换、再拿旧进程的 /healthz 当"新版本启动成功"。
stop_service() {
  case "$RUN_MODE" in
    systemd)
      log '停止 systemd --user 服务 workbuddy2api.service'
      systemctl --user stop workbuddy2api.service >/dev/null 2>&1 || true
      ;;
    launcher)
      log "停止服务：$LAUNCHER stop"
      sh "$LAUNCHER" stop >/dev/null 2>&1 || true
      ;;
    *)
      log "未检测到 systemd --user 单元或 wb2api-launcher.sh，跳过停止步骤"
      return 0
      ;;
  esac
  if ! wait_stopped; then
    return 1
  fi
  return 0
}

start_service() {
  case "$RUN_MODE" in
    systemd)
      log '启动 systemd --user 服务 workbuddy2api.service'
      systemctl --user start workbuddy2api.service >/dev/null 2>&1 || true
      ;;
    launcher)
      log "启动服务：$LAUNCHER start"
      sh "$LAUNCHER" start >/dev/null 2>&1 || true
      ;;
    *)
      log "未自动启动；请手动运行：$BIN -config $CFG"
      ;;
  esac
}

wait_healthy() { # -> 0 = 进程已存活（200 或 503 且是本服务）
  i=0
  while [ "$i" -lt 30 ]; do
    sleep 2
    i=$((i + 1))
    health_ok && return 0
  done
  return 1
}

# --- 备份（只保留最近 5 份） ------------------------------------------------
BAK=""
backup_bin() {
  ts=$(date '+%Y%m%d-%H%M%S')
  BAK="$BIN.bak-auto-$ts"
  cp -p "$BIN" "$BAK" || die 7 "备份失败：$BAK"
  log "已备份：$BAK"
  ls -1t "$BIN".bak-auto-* 2>/dev/null > "$WORK/baks" || true
  n=0
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    n=$((n + 1))
    if [ "$n" -gt 5 ]; then
      rm -f "$f" 2>/dev/null || true
      log "清理旧备份：$(basename "$f")"
    fi
  done < "$WORK/baks"
}

# --- 应用 -------------------------------------------------------------------
backup_bin

# 暂存到与目标同目录：mv 才是同文件系统内的原子 rename（跨 /tmp -> $HOME 的 mv 是复制+删除）
NEW_BIN="$BIN_DIR/.wb2api.new.$$"
stage_binary() {
  cp "$TMP_BIN" "$NEW_BIN" || die 7 "暂存新二进制失败：$NEW_BIN"
  chmod +x "$NEW_BIN" || { rm -f "$NEW_BIN" 2>/dev/null || true; die 7 'chmod +x 失败'; }
}
drop_staged() { rm -f "$NEW_BIN" 2>/dev/null || true; }

if [ "$NO_RESTART" -eq 1 ]; then
  log '--no-restart：只替换二进制，不停止/启动服务'
  stage_binary
  mv -f "$NEW_BIN" "$BIN" || { drop_staged; die 7 "替换失败：$BIN"; }
  # 旧进程仍在跑旧版本：此时写 version.txt 会让下次更新误判"已是最新"而跳过更新
  if service_running; then
    log "二进制已替换（--no-restart：当前运行中进程仍为旧版 $LOCAL_VERSION，请重启生效）"
    log "  重启示例：wb2api stop && wb2api start   或   systemctl --user restart workbuddy2api"
    exit 0
  fi
  printf '%s\n' "$VERSION_REMOTE" > "$VERSION_FILE" 2>/dev/null || true
  log "更新完成（未重启）：$LOCAL_VERSION -> $VERSION_REMOTE"
  exit 0
fi

# P2-4：旧进程没停干净就中止，绝不能在旧进程还活着时替换并"测到健康"。
if ! stop_service; then
  die 6 "旧进程 10 秒内未退出，已中止更新（原二进制未改动）：$BIN"
fi
stage_binary
if ! mv -f "$NEW_BIN" "$BIN"; then
  log "替换失败：$BIN"
  drop_staged
  cp -p "$BAK" "$BIN" 2>/dev/null || log '警告: 从备份恢复失败'
  start_service
  die 7 '原子替换二进制失败（已尝试恢复旧版本）'
fi

# P2-1：没有托管服务时旧进程还在跑旧版本。绝不能拿它的 /healthz 当"新版本已生效"，
# 也不写 version.txt（否则 version.txt 会谎报运行中版本）。
if [ "$RUN_MODE" = "none" ]; then
  log '二进制已替换，但未检测到托管服务（systemd --user workbuddy2api.service / wb2api-launcher.sh）'
  log "运行中的进程仍是旧版本 $LOCAL_VERSION；请手动重启使 $VERSION_REMOTE 生效："
  log "  $BIN -config $CFG"
  exit 5
fi

printf '%s\n' "$VERSION_REMOTE" > "$VERSION_FILE" 2>/dev/null || true
log '二进制已替换，等待服务健康检查…'

start_service
if wait_healthy; then
  log "更新成功：$LOCAL_VERSION -> $VERSION_REMOTE"
  exit 0
fi

# --- 回滚 -------------------------------------------------------------------
log '健康检查失败 → 自动回滚'
# 回滚阶段不再中止：即使新进程停不干净，也要尽力把旧二进制放回去并拉起
stop_service || log '警告: 新进程未在 10 秒内退出，继续尝试回滚'
if cp -p "$BAK" "$BIN"; then
  printf '%s\n' "$LOCAL_VERSION" > "$VERSION_FILE" 2>/dev/null || true
else
  log "错误: 回滚复制失败（$BAK -> $BIN）"
fi
start_service
if wait_healthy; then
  log "已回滚：$LOCAL_VERSION 恢复运行并健康"
  exit 1
fi
log '回滚失败：旧版本仍不健康，需人工介入'
exit 6
