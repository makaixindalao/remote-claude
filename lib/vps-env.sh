# 检测 / 补齐 VPS 上的环境。deploy.sh 传到 VPS 上跑，vps.sh 在 VPS 本机直接跑。
# POSIX sh，不假设有 bash。参数：install|check [locale]
MODE="${1:-install}"
WANT_LOCALE="${2:-}"
FAIL=0

if [ -t 1 ]; then G='\033[32m' Y='\033[33m' R='\033[31m' D='\033[2m' N='\033[0m'; else G= Y= R= D= N=; fi
ok()   { printf "  ${G}✓${N} %s\n" "$*"; }
warn() { printf "  ${Y}!${N} %s\n" "$*"; }
bad()  { printf "  ${R}✗${N} %s\n" "$*"; }
info() { printf "  ${D}%s${N}\n" "$*"; }
have() { command -v "$1" >/dev/null 2>&1; }

# 检测模式下 sudo 不许弹密码
if [ "$(id -u)" = 0 ]; then SUDO=""
elif have sudo; then if [ "$MODE" = check ]; then SUDO="sudo -n"; else SUDO="sudo"; fi
else SUDO=none; fi

OS="$(uname -s)"
[ -r /etc/os-release ] && OS="$(. /etc/os-release; printf '%s' "${PRETTY_NAME:-$ID}")"
PM=""
for p in apt-get dnf yum apk pacman zypper; do have "$p" && { PM="$p"; break; }; done
ok "${OS}（$(uname -m)），包管理 ${PM:-未知}"

APT_UPDATED=0
pkg_install() {
    [ "$SUDO" != none ] || { bad "不是 root 也没有 sudo，装不了：$*"; return 1; }
    [ -n "$PM" ] || { bad "认不出包管理器，手动装：$*"; return 1; }
    info "安装 $*"
    case "$PM" in
        apt-get)
            # 新开的 VPS 常有 unattended-upgrades 占着 dpkg 锁，等它而不是直接失败
            if [ "$APT_UPDATED" = 0 ]; then
                $SUDO apt-get -o DPkg::Lock::Timeout=300 update -qq >/dev/null || return 1
                APT_UPDATED=1
            fi
            $SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get -o DPkg::Lock::Timeout=300 install -y -qq "$@" >/dev/null ;;
        dnf)    $SUDO dnf install -y -q "$@" ;;
        yum)    $SUDO yum install -y -q "$@" ;;
        apk)    $SUDO apk add -q --no-cache "$@" ;;
        pacman) $SUDO pacman -Sy --noconfirm --needed "$@" ;;
        zypper) $SUDO zypper -n -q install "$@" ;;
    esac
}

# ---- 基础工具 ----
need=""
for c in bash curl git tmux; do have "$c" || need="$need $c"; done
[ "$MODE" = install ] && [ -n "$need" ] && pkg_install ca-certificates $need
for c in bash curl git tmux; do
    if have "$c"; then ok "$c"; else bad "$c 缺失"; FAIL=1; fi
done

# mosh 在 RHEL 系要先有 EPEL；装不上不算失败，sshv / scc 还能 --ssh
if ! have mosh-server && [ "$MODE" = install ]; then
    case "$PM" in dnf|yum) rpm -q epel-release >/dev/null 2>&1 || pkg_install epel-release ;; esac
    pkg_install mosh
fi
if have mosh-server; then ok "mosh-server"; else warn "mosh-server 缺失 —— sshv / scc 只能加 --ssh"; fi

# ---- mosh 要的 locale ----
# mosh 把本机的 LANG / LC_* 带过去，远端没有同名的 UTF-8 locale 时 mosh-server 直接拒绝启动
norm_locale() { tr 'A-Z' 'a-z' | sed 's/utf-8$/utf8/'; }
has_locale() { locale -a 2>/dev/null | norm_locale | grep -qxF "$(printf '%s\n' "$1" | norm_locale)"; }
gen_locale() {
    case "$PM" in
        apt-get)
            have locale-gen || pkg_install locales || return 1
            if [ -f /etc/locale.gen ]; then
                if grep -q "^# *$1 UTF-8" /etc/locale.gen; then
                    $SUDO sed -i "s/^# *\($1 UTF-8\)/\1/" /etc/locale.gen
                elif ! grep -q "^$1 UTF-8" /etc/locale.gen; then
                    printf '%s UTF-8\n' "$1" | $SUDO tee -a /etc/locale.gen >/dev/null
                fi
            fi
            # Debian 读 /etc/locale.gen、忽略参数；Ubuntu 认参数。两样都给
            $SUDO locale-gen "$1" >/dev/null ;;
        dnf|yum) pkg_install "glibc-langpack-${1%%_*}" ;;
        *) return 1 ;;
    esac
}
if [ -n "$WANT_LOCALE" ] && have locale; then
    if has_locale "$WANT_LOCALE"; then
        ok "locale $WANT_LOCALE"
    else
        [ "$MODE" = install ] && [ "$SUDO" != none ] && gen_locale "$WANT_LOCALE"
        if has_locale "$WANT_LOCALE"; then ok "locale ${WANT_LOCALE}（已生成）"
        else warn "没有 locale $WANT_LOCALE —— mosh 可能报 needs a UTF-8 native locale"; fi
    fi
fi

# ---- Claude Code ----
# 用登录 shell 找：rcweb deploy、scc 里的 tmux 看到的都是这个 PATH
claude_path() { bash -lc 'command -v claude' </dev/null 2>/dev/null; }
fix_path() {
    line='export PATH="$HOME/.local/bin:$PATH"  # remote-claude: claude 装在 ~/.local/bin'
    prof="$HOME/.profile"
    for f in "$HOME/.bash_profile" "$HOME/.bash_login"; do [ -f "$f" ] && { prof="$f"; break; }; done
    files="$prof $HOME/.bashrc"
    [ -f "$HOME/.zshrc" ] && files="$files $HOME/.zshrc"
    for f in $files; do
        grep -qF '# remote-claude: claude' "$f" 2>/dev/null || printf '\n%s\n' "$line" >> "$f"
    done
    info "~/.local/bin 已加进 PATH（${files}）"
}
if [ "$MODE" = install ] && ! claude_path >/dev/null; then
    if [ ! -x "$HOME/.local/bin/claude" ] && have curl && have bash; then
        [ "$PM" = apk ] && pkg_install libgcc libstdc++ ripgrep
        info "安装 Claude Code（官方脚本 https://claude.ai/install.sh）"
        curl -fsSL https://claude.ai/install.sh | bash
    fi
    [ -x "$HOME/.local/bin/claude" ] && ! claude_path >/dev/null && fix_path
fi
if CL="$(claude_path)" && [ -n "$CL" ]; then
    ok "claude $("$CL" --version 2>/dev/null | head -n 1)  $CL"
    if [ -s "$HOME/.claude/.credentials.json" ]; then
        ok "claude 已登录"
    else
        warn "claude 还没登录（没有 ~/.claude/.credentials.json；用 API key 的可忽略）"
    fi
elif [ -x "$HOME/.local/bin/claude" ]; then
    bad "claude 在 ~/.local/bin，但登录 shell 的 PATH 里没有"; FAIL=1
else
    bad "claude 缺失"; FAIL=1
fi

# ---- systemd（rcweb 装成服务要它）----
if have systemctl && [ -d /run/systemd/system ]; then
    ok "systemd"
    if [ "$MODE" = check ]; then
        if [ "$(id -u)" = 0 ]; then st="$(systemctl is-active rcweb 2>/dev/null)"
        else st="$(systemctl --user is-active rcweb 2>/dev/null)"; fi
        if [ "$st" = active ]; then ok "rcweb 服务运行中"; else info "rcweb 服务：${st:-未知}"; fi
    fi
else
    warn "没有 systemd —— 网页端 rcweb 装不成服务"
fi

# ---- 防火墙：mosh 走 UDP 60000-61000 ----
if have mosh-server; then
    if [ "$SUDO" = none ]; then
        info "不是 root 也没有 sudo，看不了防火墙；mosh 要放行 UDP 60000-61000"
    elif have ufw && $SUDO ufw status 2>/dev/null | grep -q '^Status: active'; then
        if $SUDO ufw status | grep -q '60000:61000/udp'; then ok "ufw 已放行 UDP 60000-61000（mosh）"
        elif [ "$MODE" = install ] && $SUDO ufw allow 60000:61000/udp >/dev/null; then ok "ufw 放行 UDP 60000-61000（mosh）"
        else warn "ufw 没放行 UDP 60000-61000，mosh 连不上"; fi
    elif have firewall-cmd && $SUDO firewall-cmd --state >/dev/null 2>&1; then
        if $SUDO firewall-cmd -q --query-port=60000-61000/udp; then ok "firewalld 已放行 UDP 60000-61000（mosh）"
        elif [ "$MODE" = install ] && $SUDO firewall-cmd -q --permanent --add-port=60000-61000/udp &&
             $SUDO firewall-cmd -q --reload; then ok "firewalld 放行 UDP 60000-61000（mosh）"
        else warn "firewalld 没放行 UDP 60000-61000，mosh 连不上"; fi
    else
        info "系统防火墙没开；云厂商的安全组若有限制，要放行 UDP 60000-61000（mosh）"
    fi
fi

exit $FAIL
