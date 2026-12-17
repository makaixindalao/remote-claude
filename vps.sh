#!/usr/bin/env bash
# vps.sh — 在 VPS 上直接安装和管理 remote-claude（一般经 remote-claude 命令调用）
#
#   remote-claude                 菜单
#   remote-claude install         安装 / 修复：环境、Claude Code、网页端，最后打印同步命令
#   remote-claude sync-command    打印同步命令（macOS / Linux / Windows），到本机项目目录里执行
#   remote-claude open            网页端怎么打开
#   remote-claude password        网页端的登录密码
#   remote-claude public on|off   网页端开到公网 / 只留本机（默认）
#   remote-claude status          运行状态
#   remote-claude logs [-f]       网页端日志
#   remote-claude update          升级
#   remote-claude uninstall       卸载（不删项目）
#
# install 可用的参数：--host <地址> --port <SSH 端口> --root <项目根目录> -y

set -uo pipefail

self="$0"
while [ -L "$self" ]; do
    link="$(readlink "$self")"
    case "$link" in /*) self="$link" ;; *) self="$(dirname "$self")/$link" ;; esac
done
REPO="$(cd "$(dirname "$self")" && pwd)"
RC_HOME="${RC_HOME:-${XDG_CONFIG_HOME:-$HOME/.config}/remote-claude}"
CONF="$RC_HOME/server"    # 有这个文件 = 这台是 VPS
RAW="${RC_RAW_URL:-https://raw.githubusercontent.com/makaixindalao/remote-claude/main}"
RELEASE="${RC_RELEASE_URL:-https://github.com/makaixindalao/remote-claude/releases/latest/download}"

ok()    { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn()  { printf '  \033[33m!\033[0m %s\n' "$*" >&2; }
info()  { printf '  \033[2m%s\033[0m\n' "$*"; }
head_() { printf '\n\033[1m%s\033[0m\n' "$*"; }
die()   { printf '\nremote-claude: %s\n' "$*" >&2; exit 1; }
have()  { command -v "$1" >/dev/null 2>&1; }

YES=0
interactive() { [ "$YES" != 1 ] && [ -t 0 ] && [ -t 1 ]; }
confirm() {  # 提示 [Y|N]
    local a def="${2:-Y}"
    interactive || { [ "$def" = Y ]; return; }
    printf '  %s %s ' "$1" "$([ "$def" = Y ] && echo '[Y/n]' || echo '[y/N]')"
    IFS= read -r a || { echo; return 1; }
    case "${a:-$def}" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}

if [ "$(id -u)" = 0 ]; then
    WBIN=/usr/local/bin/rcweb WENV=/etc/rcweb.env UNIT=/etc/systemd/system/rcweb.service
    sctl() { systemctl "$@"; }
    jctl() { journalctl -u rcweb "$@"; }
else
    WBIN="$HOME/.local/bin/rcweb-server" WENV="$HOME/.config/rcweb.env" UNIT="$HOME/.config/systemd/user/rcweb.service"
    export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
    sctl() { systemctl --user "$@"; }
    jctl() { journalctl --user -u rcweb "$@"; }
fi

kv() { [ -f "$1" ] && sed -n "s/^$2=//p" "$1" | tail -n 1 | sed -e 's/^"\(.*\)"$/\1/'; }
set_kv() {
    local tmp; tmp="$(mktemp)" || return 1
    { [ -f "$1" ] && grep -v "^$2=" "$1"; printf '%s=%s\n' "$2" "$3"; } > "$tmp"
    (umask 077; cat "$tmp" > "$1"); local rc=$?
    rm -f "$tmp"; return $rc
}
need() { [ -f "$CONF" ] && [ -f "$WENV" ] || die "还没装好，先运行：remote-claude install"; }
port() { local l; l="$(kv "$WENV" RCWEB_LISTEN)"; printf '%s' "${l##*:}"; }
is_public() { case "$(kv "$WENV" RCWEB_LISTEN)" in 127.*|localhost*|'') return 1 ;; esac; }
healthy() { curl -fsS -m 5 -o /dev/null "http://127.0.0.1:$(port)/healthz" 2>/dev/null; }
wait_healthy() { local i; for i in 1 2 3 4 5 6 7 8 9 10; do healthy && return 0; sleep 1; done; return 1; }
url_host() { case "$1" in *:*) printf '[%s]' "$1" ;; *) printf '%s' "$1" ;; esac; }

# ---- 安装 ----

private_ip() {
    case "$1" in
        ''|10.*|127.*|192.168.*|169.254.*|172.1[6-9].*|172.2[0-9].*|172.3[01].*|100.6[4-9].*|100.[7-9][0-9].*|100.1[01][0-9].*|100.12[0-7].*) return 0 ;;
        fe80:*|fc*|fd*|::1) return 0 ;;
    esac
    return 1
}

# 别的电脑用什么地址连这台。云主机网卡上常常只有内网地址，这时问一下外面看到的是什么
find_addr() {
    local h="$ARG_HOST" p="$ARG_PORT" a
    [ -n "$h" ] || h="$(kv "$CONF" HOST)"
    [ -n "$p" ] || p="$(kv "$CONF" PORT)"
    if [ -z "$p" ]; then
        p="$(printf '%s' "${SSH_CONNECTION:-}" | awk '{print $4}')"
        [ -n "$p" ] || p=22
    fi
    if [ -z "$h" ]; then
        h="$(printf '%s' "${SSH_CONNECTION:-}" | awk '{print $3}')"
        if private_ip "$h"; then
            a="$(curl -4 -fsS -m 8 https://checkip.amazonaws.com 2>/dev/null | tr -d '[:space:]')"
            [ -n "$a" ] && h="$a"
        fi
        if interactive; then
            printf '  你平时 SSH 连这台用的地址 [%s]: ' "$h"
            IFS= read -r a && h="${a:-$h}"
            printf '  SSH 端口 [%s]: ' "$p"
            IFS= read -r a && p="${a:-$p}"
        fi
    fi
    [[ "$h" =~ ^[A-Za-z0-9.:-]+$ ]] || die "不知道这台的公网地址，用 --host 指定：remote-claude install --host 1.2.3.4"
    [[ "$p" =~ ^[0-9]+$ ]] || die "SSH 端口不对：$p"
    HOST="$h" SSH_PORT="$p"
}

# 同步在后台跑，没法输密码，必须能用密钥登录。有些服务商的镜像默认关着（PubkeyAuthentication no）
setup_sshd() {
    [ "$(id -u)" = 0 ] && have sshd || return 0
    # 管道里别用 grep -q：它提前退出会让前面的命令收到 SIGPIPE，pipefail 下偶尔误判成失败
    pubkey_on() { sshd -T 2>/dev/null | grep -i '^pubkeyauthentication yes' >/dev/null; }
    head_ "SSH"
    if pubkey_on; then ok "允许密钥登录"; return 0; fi
    local f=/etc/ssh/sshd_config.d/00-remote-claude.conf
    if ! confirm "这台关掉了 SSH 密钥登录，同步要用到，现在打开？（密码登录不变）"; then
        warn "没有打开。同步会连不上，需要时重新运行 remote-claude install"; return 0
    fi
    mkdir -p /etc/ssh/sshd_config.d
    printf '# remote-claude：同步要用密钥登录\nPubkeyAuthentication yes\n' > "$f"
    # 重载不会断开现有连接；配置不对、或者主配置没有 Include 这个目录，就撤掉
    if sshd -t 2>/dev/null && pubkey_on && { systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null; }; then
        ok "已允许密钥登录（$f）"
    else
        rm -f "$f"
        warn "没能自动打开。请在 /etc/ssh/sshd_config 里改成 PubkeyAuthentication yes，再重启 SSH 服务"
    fi
}

setup_claude() {
    head_ "Claude 登录"
    local c; c="$(bash -lc 'command -v claude' 2>/dev/null)"
    [ -n "$c" ] || die "没有找到 claude，装好后重新运行 remote-claude install"
    if [ -s "$HOME/.claude/.credentials.json" ]; then ok "已登录"; return 0; fi
    if interactive && confirm "还没登录，现在登录？（按提示登录，完成后输入 /exit 回到这里）"; then "$c"; fi
    [ -s "$HOME/.claude/.credentials.json" ] && ok "已登录" ||
        warn "没检测到登录信息。用 API key 可以忽略，否则稍后运行一次 claude 登录"
}

fetch_binary() {  # → $1。先下载发布好的，没有再在本机编译
    local arch f; f="$1"
    case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) die "不支持的 CPU：$(uname -m)" ;; esac
    if curl -fsSL -m 300 "$RELEASE/rcweb-linux-$arch" -o "$f" 2>/dev/null &&
       curl -fsSL -m 30 "$RELEASE/SHA256SUMS" -o "$f.sums" 2>/dev/null; then
        local want got
        want="$(awk -v n="rcweb-linux-$arch" '$2 == n { print $1 }' "$f.sums")"
        got="$(sha256sum "$f" | cut -d' ' -f1)"
        [ -n "$want" ] && [ "$want" = "$got" ] || die "下载的程序校验和不对，已停止"
        ok "下载完成，校验通过"; return 0
    fi
    if have go && have npm; then
        info "没有下载到发布版，用源码编译（要几分钟）"
        (cd "$REPO/server/ui" && npm ci --no-audit --no-fund --silent && npm run build --silent) || die "前端构建失败"
        (cd "$REPO/server" && CGO_ENABLED=0 go build -trimpath -buildvcs=false \
            -ldflags "-s -w -X main.buildID=$(date -u +%Y%m%d%H%M%S)-local" -o "$f" .) || die "编译失败"
        ok "编译完成"; return 0
    fi
    die "下载不到网页端程序（$RELEASE/rcweb-linux-$arch）。检查网络；或者装好 Go 和 Node.js 后重试，会用源码编译"
}

setup_web() {
    head_ "网页端"
    local tmp="$WBIN.new" cl lp pw
    mkdir -p "$(dirname "$WBIN")" "$(dirname "$WENV")" "$(dirname "$UNIT")" "$ROOT" || die "建目录失败"
    fetch_binary "$tmp"; rm -f "$tmp.sums"
    chmod 755 "$tmp"; "$tmp" version >/dev/null 2>&1 || die "网页端程序在这台上跑不起来"
    cl="$(bash -lc 'command -v claude')"; lp="$(bash -lc 'printf %s "$PATH"')"
    if [ ! -f "$WENV" ]; then
        pw="$(head -c 4096 /dev/urandom | LC_ALL=C tr -dc 'A-Za-z0-9' | cut -c1-20)"
        [ ${#pw} = 20 ] || die "生成密码失败"
        (umask 077; printf '%s\n' "# 网页端配置。改完运行 remote-claude restart" "RCWEB_PASSWORD=$pw" \
            "RCWEB_LISTEN=127.0.0.1:7681" "RCWEB_ROOT=$ROOT" "RCWEB_NAME=$(hostname -s)" > "$WENV") || die "写不了 $WENV"
        ok "已生成登录密码"
    fi
    set_kv "$WENV" RCWEB_CLAUDE_BIN "$cl"
    set_kv "$WENV" PATH "\"$lp\""
    [ -f "$WBIN" ] && cp -p "$WBIN" "$WBIN.bak"
    mv -f "$tmp" "$WBIN"
    {
        printf '[Unit]\nDescription=remote-claude web (rcweb)\nAfter=network.target\n\n[Service]\nType=simple\n'
        [ "$(id -u)" = 0 ] && echo "User=root"
        # KillMode=process：重启网页端时别把它起的 tmux 和里面的 claude 一起带走
        printf 'WorkingDirectory=%s\nEnvironmentFile=%s\nEnvironment=LANG=C.UTF-8\nExecStart=%s\nRestart=on-failure\nRestartSec=3\nKillMode=process\n\n' "$HOME" "$WENV" "$WBIN"
        printf '[Install]\nWantedBy=%s\n' "$([ "$(id -u)" = 0 ] && echo multi-user.target || echo default.target)"
    } > "$UNIT" || die "写不了 $UNIT"
    if [ "$(id -u)" != 0 ]; then
        loginctl enable-linger "$(id -un)" 2>/dev/null || sudo -n loginctl enable-linger "$(id -un)" 2>/dev/null ||
            warn "退出登录后网页端会停，请执行一次：sudo loginctl enable-linger $(id -un)"
    fi
    sctl daemon-reload && sctl enable rcweb >/dev/null 2>&1 && sctl restart rcweb || die "启动失败，看日志：remote-claude logs"
    if wait_healthy; then ok "网页端已启动"; rm -f "$WBIN.bak"; return 0; fi
    jctl -n 15 --no-pager >&2
    if [ -f "$WBIN.bak" ]; then mv -f "$WBIN.bak" "$WBIN"; sctl restart rcweb; die "新版本没起来，已换回原来的（原因见上面的日志）"; fi
    die "网页端没起来（原因见上面的日志）"
}

cmd_install() {
    ARG_HOST="" ARG_PORT="" ARG_ROOT=""
    while [ $# -gt 0 ]; do
        case "$1" in
            --host|--port|--root) [ $# -ge 2 ] || die "$1 需要参数"
                case "$1" in --host) ARG_HOST="$2" ;; --port) ARG_PORT="$2" ;; --root) ARG_ROOT="$2" ;; esac; shift 2 ;;
            -y|--yes) YES=1; shift ;;
            *) die "未知参数 $1" ;;
        esac
    done
    [ "$(uname -s)" = Linux ] && [ -d /run/systemd/system ] || die "要在带 systemd 的 Linux 上运行"
    [ ! -f /etc/rcweb-node.env ] && [ ! -f "$HOME/.config/rcweb-node/env" ] ||
        die "这台已经作为节点接在别的网页主机上了，不能再单独装一份网页端"
    head_ "环境"
    sh "$REPO/lib/vps-env.sh" install || die "环境没装齐（见上面的 ✗）"
    setup_claude
    ROOT="${ARG_ROOT:-$(kv "$CONF" ROOT)}"; [ -n "$ROOT" ] || ROOT="$(kv "$WENV" RCWEB_ROOT)"; ROOT="${ROOT:-$HOME/workspace}"
    [[ "$ROOT" =~ ^/[A-Za-z0-9._/-]+$ ]] || die "项目根目录要是绝对路径，且只含字母数字和 . _ - /：$ROOT"
    setup_web
    [ -z "$ARG_ROOT" ] || { set_kv "$WENV" RCWEB_ROOT "$ROOT" && sctl restart rcweb; }
    setup_sshd
    head_ "这台的地址"
    find_addr
    mkdir -p "$RC_HOME"
    printf 'HOST=%s\nPORT=%s\nROOT=%s\n' "$HOST" "$SSH_PORT" "$ROOT" > "$CONF" || die "写不了 $CONF"
    ok "$(id -un)@$HOST，SSH 端口 $SSH_PORT"
    head_ "装好了"
    cmd_open
    cmd_sync_command
    info "以后要再看这些，运行 remote-claude"
}

# ---- 其他命令 ----

cmd_sync_command() {
    need
    local t; t="ssh://$(id -un)@$(url_host "$(kv "$CONF" HOST)"):$(kv "$CONF" PORT)$(kv "$CONF" ROOT)"
    cat <<TXT

  同步本机的项目：在自己电脑上进到项目根目录，执行对应系统的命令。

  macOS
    curl -fsSL $RAW/sync.sh | bash -s -- $t

  Linux
    curl -fsSL $RAW/sync.sh | bash -s -- $t

  Windows（PowerShell）
    & ([scriptblock]::Create((irm $RAW/sync.ps1))) $t

  每个项目执行一次。项目会出现在这台的 $(kv "$CONF" ROOT)/<项目名>，网页上也能看到。

TXT
}

cmd_open() {
    need
    local h p; h="$(url_host "$(kv "$CONF" HOST)")"; p="$(port)"
    if is_public; then
        printf '\n  网页端：浏览器打开 http://%s:%s\n' "$h" "$p"
    else
        cat <<TXT

  网页端现在只有这台 VPS 自己能访问，选一种方式打开：

    电脑   在自己电脑上执行下面这条，别关，然后浏览器开 http://localhost:$p
             ssh -N -L $p:127.0.0.1:$p -p $(kv "$CONF" PORT) $(id -un)@$(kv "$CONF" HOST)
    手机   VPS 和手机都装上 Tailscale，在 VPS 上执行一次 tailscale serve --bg $p
    公网   remote-claude public on（任何设备直接打开，但是明文 HTTP）
TXT
    fi
    printf '\n  登录密码：%s\n' "$(kv "$WENV" RCWEB_PASSWORD)"
}

cmd_public() {
    need
    local p S=""; p="$(port)"; [ "$(id -u)" = 0 ] || S="sudo"
    case "${1:-}" in
        on)
            warn "开到公网后走明文 HTTP；拿到密码的人就能在这台上执行命令"
            confirm "确定要开？" N || { [ "$YES" = 1 ] || { info "没有改动"; return 1; }; }
            set_kv "$WENV" RCWEB_LISTEN "0.0.0.0:$p" ;;
        off) set_kv "$WENV" RCWEB_LISTEN "127.0.0.1:$p" ;;
        *) die "用法：remote-claude public on|off" ;;
    esac
    sctl restart rcweb && wait_healthy || die "重启失败：remote-claude logs"
    if [ "$1" = off ]; then ok "已改成只有本机能访问"; return 0; fi
    if have ufw && $S ufw status 2>/dev/null | grep '^Status: active' >/dev/null; then $S ufw allow "$p/tcp" >/dev/null && ok "ufw 已放行 TCP $p"
    elif have firewall-cmd && $S firewall-cmd --state >/dev/null 2>&1; then
        $S firewall-cmd -q --permanent --add-port="$p/tcp" && $S firewall-cmd -q --reload && ok "firewalld 已放行 TCP $p"
    fi
    cmd_open
    info "打不开的话，去云服务商控制台的安全组里放行 TCP $p"
}

cmd_status() {
    need
    if healthy; then ok "网页端运行中（$(kv "$WENV" RCWEB_LISTEN)）"; else warn "网页端没在运行：remote-claude logs"; fi
    if [ -s "$HOME/.claude/.credentials.json" ]; then ok "Claude 已登录"; else warn "Claude 没有登录信息"; fi
    local f="${XDG_STATE_HOME:-$HOME/.local/state}/rcweb/synced-projects"
    if [ -s "$f" ]; then ok "同步过来的项目："; sed 's/^/      /' "$f"; else info "还没有同步过来的项目（remote-claude sync-command）"; fi
}

cmd_update() {
    git -C "$REPO" pull --ff-only || die "升级失败：$REPO 里可能有本地改动"
    exec "$REPO/vps.sh" install -y   # 换成新脚本接着跑
}

cmd_uninstall() {
    confirm "卸载网页端和 remote-claude 命令？项目文件不会动" N || { [ "$YES" = 1 ] || return 1; }
    sctl disable --now rcweb 2>/dev/null
    rm -f "$UNIT" "$WBIN" "$WENV" "$CONF"; sctl daemon-reload
    ok "网页端已卸载"
    "$REPO/uninstall.sh"
}

cmd_menu() {
    if [ ! -t 0 ] || [ ! -t 1 ]; then usage; return; fi
    [ -f "$CONF" ] || { cmd_install; return; }
    local a
    while :; do
        printf '\n  remote-claude（VPS）\n\n    1) 同步本机项目的命令\n    2) 打开网页端 / 看密码\n    3) 运行状态\n    4) 网页端日志\n    5) 升级\n    0) 退出\n\n  选一个: '
        IFS= read -r a || { echo; return 0; }
        case "$a" in
            1) cmd_sync_command ;; 2) cmd_open ;; 3) cmd_status ;;
            4) jctl -n 50 --no-pager ;; 5) cmd_update ;; 0|q|'') return 0 ;;
            *) warn "没有这一项：$a" ;;
        esac
    done
}
usage() { awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$self"; }

main() {
    local c="${1:-menu}"; [ $# -gt 0 ] && shift
    case " $* " in *" -y "*) YES=1 ;; esac
    case "$c" in
        menu) cmd_menu ;;
        install|setup) cmd_install "$@" ;;
        sync-command|sync) cmd_sync_command ;;
        open|web) cmd_open ;;
        password) need; kv "$WENV" RCWEB_PASSWORD ;;
        public) cmd_public "$@" ;;
        status|doctor) cmd_status ;;
        restart) need; sctl restart rcweb && wait_healthy && ok "已重启" ;;
        logs) if [ "${1:-}" = -f ]; then jctl -n 50 -f; else jctl -n 200 --no-pager; fi ;;
        update|upgrade) cmd_update ;;
        uninstall) cmd_uninstall ;;
        help|-h|--help) usage ;;
        *) die "没有这个命令：${c}（remote-claude help 看全部）" ;;
    esac
}
main "$@"; exit $?
