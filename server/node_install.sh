#!/bin/sh
# rcweb 节点安装脚本，由主机 __HUB__ 提供（server/node_install.sh）。在要接进来的那台机器上跑：
#
#   curl -fsSL __HUB__/install.sh | sh -s -- --name <名字> --key <钥匙>       装上 / 升级 / 换钥匙
#   curl -fsSL __HUB__/install.sh | sh -s -- --uninstall                     卸掉（tmux 里的东西不动）
#
# 名字和钥匙在网页「设置 → 机器 → 添加机器」里拿。可选：
#   --root <目录>       项目都在哪个目录下（默认 ~/workspace，没有就是 ~）
#   --projects a,b      固定列出来的项目（相对 --root；不写也会从会话记录里自己发现）
#   --port <端口>       本机回环上听哪个端口（claude 的 hooks 回调用；默认 7682）
#   --no-start          只装好不启动（换掉别的服务时先装、再自己切）
#
# 装成服务：macOS 是 launchd（登录后自启），Linux 是 systemd（root 装系统服务，否则用户服务）。
# 配置都在一个环境文件里，再跑一遍这个脚本只改名字、钥匙、主机地址这几项，别的保留。
# 以后主机上换了新版本，节点自己升级，不用再跑这个。
set -eu

HUB='__HUB__'
NAME='' KEY='' ROOT='' PROJECTS='' PORT='' UNINSTALL=0 NOSTART=0

say() { printf '%s\n' "$*" >&2; }
die() { printf 'rcweb 安装: %s\n' "$*" >&2; exit 1; }

while [ $# -gt 0 ]; do
    case "$1" in
        --name) NAME=${2:-}; shift 2 ;;
        --key) KEY=${2:-}; shift 2 ;;
        --root) ROOT=${2:-}; shift 2 ;;
        --projects) PROJECTS=${2:-}; shift 2 ;;
        --port) PORT=${2:-}; shift 2 ;;
        --hub) HUB=${2:-}; shift 2 ;;
        --no-start) NOSTART=1; shift ;;
        --uninstall) UNINSTALL=1; shift ;;
        *) die "不认识的参数: $1" ;;
    esac
done

case "$(uname -s)" in
    Darwin) OS=darwin ;;
    Linux) OS=linux ;;
    *) die "只支持 macOS 和 Linux" ;;
esac
case "$(uname -m)" in
    x86_64 | amd64) ARCH=amd64 ;;
    arm64 | aarch64) ARCH=arm64 ;;
    *) die "不支持的 CPU: $(uname -m)" ;;
esac
FILE="$OS-$ARCH"

UNIT_USER= # 系统服务（root 装的）才写 User=，用户服务不认它
if [ "$OS" = darwin ]; then
    BIN="$HOME/.local/bin/rcweb-node"
    ENVF="$HOME/.config/rcweb-node/env"
    LABEL=com.remote-claude.rcweb-node
    PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
    LOG="$HOME/Library/Logs/rcweb-node.log"
elif [ "$(id -u)" = 0 ]; then
    BIN=/usr/local/bin/rcweb-node
    ENVF=/etc/rcweb-node.env
    UNIT=/etc/systemd/system/rcweb-node.service
    UNIT_USER="User=$(id -un)
"
    SCTL=systemctl
    WANTED=multi-user.target
else
    BIN="$HOME/.local/bin/rcweb-node"
    ENVF="$HOME/.config/rcweb-node/env"
    UNIT="$HOME/.config/systemd/user/rcweb-node.service"
    SCTL='systemctl --user'
    WANTED=default.target
fi

stop_service() {
    if [ "$OS" = darwin ]; then
        launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
    else
        $SCTL stop rcweb-node 2>/dev/null || true
    fi
}

if [ "$UNINSTALL" = 1 ]; then
    stop_service
    if [ "$OS" = darwin ]; then
        rm -f "$PLIST"
    else
        $SCTL disable rcweb-node 2>/dev/null || true
        rm -f "$UNIT"
        $SCTL daemon-reload 2>/dev/null || true
    fi
    rm -f "$BIN" "$BIN.prev" "$ENVF"
    say "已卸掉。这台机器 tmux 里的东西不受影响；主机上的登记在网页「设置 → 机器」里删。"
    exit 0
fi

[ -n "$NAME" ] || die "要给 --name（网页「设置 → 机器」里起的名字）"
[ -n "$KEY" ] || die "要给 --key（添加机器时给的那一串）"
case "$NAME" in *[!A-Za-z0-9_-]* | -* | _*) die "名字只能是字母、数字、- 和 _: $NAME" ;; esac
command -v curl >/dev/null 2>&1 || die "要有 curl"
command -v tmux >/dev/null 2>&1 || die "这台机器上没有 tmux（对话、终端都跑在 tmux 里）：先装上（brew install tmux / apt install tmux）"
command -v claude >/dev/null 2>&1 || command -v codex >/dev/null 2>&1 || command -v agy >/dev/null 2>&1 || command -v omp >/dev/null 2>&1 || command -v opencode >/dev/null 2>&1 || say "提醒: 没找到 claude / codex / agy / omp / opencode，装上以后才能在这台上开对话"

# 签名（见 node_auth.go）：HMAC-SHA256(钥匙, "<用途>|<名字>|<时间>|<随机数>")，钥匙本身不上网
hmac() {
    if command -v openssl >/dev/null 2>&1; then
        printf '%s' "$1" | openssl dgst -sha256 -hmac "$KEY" | awk '{print $NF}'
    elif command -v python3 >/dev/null 2>&1; then
        printf '%s' "$1" | python3 -c 'import hmac,hashlib,sys; print(hmac.new(sys.argv[1].encode(), sys.stdin.buffer.read(), hashlib.sha256).hexdigest())' "$KEY"
    else
        die "要有 openssl 或 python3 才能算签名"
    fi
}
sha256() {
    if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT INT TERM

say "从 $HUB 下载 $FILE 的 rcweb"
TS=$(date +%s)
N=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
AUTH="Rcweb-Node v=1,name=$NAME,ts=$TS,n=$N,mac=$(hmac "download:$FILE|$NAME|$TS|$N")"
CODE=$(curl -sS -D "$TMP/headers" -o "$TMP/rcweb" -w '%{http_code}' -H "Authorization: $AUTH" "$HUB/node/download/$FILE") ||
    die "连不上 $HUB"
if [ "$CODE" != 200 ]; then
    die "主机回了 $CODE: $(head -c 300 "$TMP/rcweb")"
fi
WANT=$(awk -F': *' 'tolower($1)=="x-rcweb-sha256"{print $2}' "$TMP/headers" | tr -d '\r')
GOT=$(sha256 "$TMP/rcweb")
[ -n "$WANT" ] && [ "$WANT" = "$GOT" ] || die "校验和对不上（$GOT ≠ ${WANT}），没装"
chmod 755 "$TMP/rcweb"
BUILD=$("$TMP/rcweb" version 2>/dev/null) || die "下载的程序在这台机器上跑不起来"
say "版本 $BUILD"

# ---- 环境文件：留着原来的，只改这几项 ----
mkdir -p "$(dirname "$BIN")" "$(dirname "$ENVF")"
: > "$TMP/env"
if [ -f "$ENVF" ]; then
    cat "$ENVF" > "$TMP/env"
elif [ "$OS" = darwin ] && [ -f "$PLIST" ]; then
    # 以前 rcweb node install（经 SSH 连 dev 的那种）装的：配置在 plist 里，搬过来
    /usr/libexec/PlistBuddy -c 'Print :EnvironmentVariables' "$PLIST" 2>/dev/null |
        sed -n 's/^    \([A-Za-z_][A-Za-z0-9_]*\) = \(.*\)$/\1=\2/p' > "$TMP/env" || true
    [ -s "$TMP/env" ] && say "沿用旧服务（${PLIST}）里的配置"
fi
has() { grep -q "^$1=" "$TMP/env"; }
del() { grep -v "^$1=" "$TMP/env" > "$TMP/env.x" || true; mv "$TMP/env.x" "$TMP/env"; }
put() {
    del "$1"
    case "$2" in
        *' '*) printf '%s="%s"\n' "$1" "$2" >> "$TMP/env" ;;
        *) printf '%s=%s\n' "$1" "$2" >> "$TMP/env" ;;
    esac
}
for k in RCWEB_HUB_SSH RCWEB_NODE_TOKEN RCWEB_HUB_TOKEN_FILE RCWEB_ENV_FILE; do del "$k"; done
put RCWEB_HUB "$HUB"
put RCWEB_NAME "$NAME"
put RCWEB_NODE_KEY "$KEY"
put RCWEB_SUPERVISED 1
if [ -n "$PORT" ]; then put RCWEB_LISTEN "127.0.0.1:$PORT"; elif ! has RCWEB_LISTEN; then put RCWEB_LISTEN 127.0.0.1:7682; fi
if [ -n "$ROOT" ]; then
    put RCWEB_ROOT "$ROOT"
elif ! has RCWEB_ROOT; then
    if [ -d "$HOME/workspace" ]; then put RCWEB_ROOT "$HOME/workspace"; else put RCWEB_ROOT "$HOME"; fi
fi
[ -z "$PROJECTS" ] || put RCWEB_PROJECTS "$PROJECTS"
has RCWEB_TERM_SKIP_PERMISSIONS || put RCWEB_TERM_SKIP_PERMISSIONS 0
has PATH || put PATH "$PATH"
has LANG || put LANG "${LANG:-en_US.UTF-8}"
envval() { sed -n "s/^$1=//p" "$TMP/env" | tail -n 1 | sed 's/^"\(.*\)"$/\1/'; }

# ---- 换上去 ----
stop_service
[ -f "$BIN" ] && cp -p "$BIN" "$BIN.prev"
mv -f "$TMP/rcweb" "$BIN"
(umask 077 && cp "$TMP/env" "$ENVF.new" && mv -f "$ENVF.new" "$ENVF") # 里面有钥匙
rm -f "$HOME/.local/state/rcweb/upgrade-skip" 2>/dev/null || true

xml() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }
if [ "$OS" = darwin ]; then
    mkdir -p "$(dirname "$PLIST")" "$(dirname "$LOG")"
    cat > "$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- 由 $HUB/install.sh 生成。配置在 $(xml "$ENVF") 里 -->
<plist version="1.0">
<dict>
    <key>Label</key><string>$LABEL</string>
    <key>ProgramArguments</key><array><string>$(xml "$BIN")</string></array>
    <key>WorkingDirectory</key><string>$(xml "$HOME")</string>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>ThrottleInterval</key><integer>10</integer>
    <key>StandardOutPath</key><string>$(xml "$LOG")</string>
    <key>StandardErrorPath</key><string>$(xml "$LOG")</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>RCWEB_ENV_FILE</key><string>$(xml "$ENVF")</string>
        <key>PATH</key><string>$(xml "$(envval PATH)")</string>
        <key>LANG</key><string>$(xml "$(envval LANG)")</string>
    </dict>
</dict>
</plist>
EOF
    if [ "$NOSTART" = 1 ]; then
        say "已装好，没启动（launchctl bootstrap gui/$(id -u) $PLIST 启动）"
        exit 0
    fi
    START=$({ wc -c < "$LOG"; } 2>/dev/null || echo 0)
    launchctl bootstrap "gui/$(id -u)" "$PLIST" || die "launchd 没收下 $PLIST"
    newlog() { tail -c +$((START + 1)) "$LOG" 2>/dev/null; }
else
    mkdir -p "$(dirname "$UNIT")"
    cat > "$UNIT" <<EOF
# 由 $HUB/install.sh 生成。配置在 $ENVF 里
[Unit]
Description=rcweb 节点 ${NAME}（连到 ${HUB}）
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
${UNIT_USER}EnvironmentFile=$ENVF
Environment=RCWEB_ENV_FILE=/dev/null
# 系统服务不写 User= 就没有 HOME：rcweb 找不到 ~/.rec（reclaude），起的 tmux、claude 也没有
Environment=HOME=$HOME
WorkingDirectory=$HOME
ExecStart=$BIN
Restart=always
RestartSec=3
# 重启（包括自动升级）只换 rcweb 自己，它起的 tmux、claude、reclaude 留着
KillMode=process

[Install]
WantedBy=$WANTED
EOF
    $SCTL daemon-reload
    $SCTL enable rcweb-node >/dev/null 2>&1 || true
    if [ "$NOSTART" = 1 ]; then
        say "已装好，没启动（$SCTL start rcweb-node 启动）"
        exit 0
    fi
    SINCE=$(date '+%Y-%m-%d %H:%M:%S')
    $SCTL restart rcweb-node
    if [ "$(id -u)" = 0 ]; then
        newlog() { journalctl -u rcweb-node --since "$SINCE" --no-pager -o cat 2>/dev/null; }
    else
        newlog() { journalctl --user -u rcweb-node --since "$SINCE" --no-pager -o cat 2>/dev/null; }
    fi
fi

i=0
while [ $i -lt 30 ]; do
    if newlog | grep -q "已连上主机"; then
        say "已连上 ${HUB}，这台在页面上叫 ${NAME}。"
        exit 0
    fi
    i=$((i + 1))
    sleep 1
done
say "装好了，但 30 秒内没看到连上主机。这次启动以来的日志："
newlog | tail -n 20 >&2
exit 1
