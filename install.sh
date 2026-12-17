#!/usr/bin/env bash
# install.sh — 把 remote-claude 装到本机
#
# 一键安装（自动下载到 ~/.local/share/remote-claude，装完进入向导）：
#   curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/install.sh | bash
#
# 已经 clone 了仓库：
#   ./install.sh              装命令 + 生成配置，然后问你要不要进入向导
#   ./install.sh --no-setup   只装，不问
#   ./install.sh --vps        这台是 VPS：装好网页端并打印同步命令（带 systemd 的 Linux 默认就是）
#   ./install.sh --client     这台是自己的电脑，从这里部署到 VPS（macOS 默认就是）
#   ./install.sh --force      覆盖已存在的配置文件（原来的留备份）
#   ./install.sh --bin-dir D  命令装到 D（默认 ~/.local/bin）
#   ./install.sh --no-path    不改 shell 配置里的 PATH
#   ./install.sh --keep-existing  已有的同名命令不是本仓库的链接时保留不动
#   ./install.sh --no-ignores     不往配置目录拷忽略规则（rcsync 会直接用仓库里的，随仓库更新）
#
# 环境变量：RC_INSTALL_DIR 改下载位置，RC_REPO_URL 改下载来源（比如你的 fork）
#
# 命令装的是软链接：改仓库里的脚本立刻生效。原有的同名文件会备份成 <名字>.bak.<时间戳>。

set -uo pipefail

ok()    { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn()  { printf '  \033[33m!\033[0m %s\n' "$*"; }
bad()   { printf '  \033[31m✗\033[0m %s\n' "$*"; }
head_() { printf '\n\033[1m%s\033[0m\n' "$*"; }
die()   { printf '\ninstall: %s\n' "$*" >&2; exit 1; }

# 有能打开的终端才接过来（curl | bash 时 stdin 是脚本本身，提问要从 /dev/tty 读）
has_tty() { [ -t 1 ] && (exec < /dev/tty) 2>/dev/null; }

# curl | bash：本地没有仓库，先下载，再换成仓库里的 install.sh 接着跑
bootstrap() {
    local url="${RC_REPO_URL:-https://github.com/makaixindalao/remote-claude.git}"
    local dir="${RC_INSTALL_DIR:-$HOME/.local/share/remote-claude}"
    head_ "下载 remote-claude → $dir"
    if ! command -v git >/dev/null 2>&1 && [ "$(id -u)" = 0 ]; then   # 新开的 VPS 常常没有 git
        if command -v apt-get >/dev/null 2>&1; then apt-get update -qq >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git ca-certificates >/dev/null 2>&1
        elif command -v dnf >/dev/null 2>&1; then dnf install -y -q git
        elif command -v yum >/dev/null 2>&1; then yum install -y -q git
        elif command -v apk >/dev/null 2>&1; then apk add -q git
        elif command -v pacman >/dev/null 2>&1; then pacman -Sy --noconfirm --needed git >/dev/null; fi
    fi
    command -v git >/dev/null 2>&1 || die "需要 git。macOS 运行 xcode-select --install，Linux 用包管理器安装，然后重试"
    if [ -d "$dir/.git" ]; then
        git -C "$dir" pull --ff-only || die "更新失败：$dir 里可能有本地改动，处理后重试"
    elif [ -e "$dir" ]; then
        die "$dir 已存在但不是 remote-claude 仓库；挪走它，或用 RC_INSTALL_DIR 换个位置"
    else
        mkdir -p "$(dirname "$dir")" && git clone -q --depth 1 "$url" "$dir" || die "下载失败，检查网络后重试"
    fi
    [ -x "$dir/install.sh" ] || die "$dir 里没有 install.sh，下载来源不对？"
    ok "下载完成"
    if has_tty; then exec "$dir/install.sh" --keep-existing --no-ignores "$@" < /dev/tty
    else exec "$dir/install.sh" --keep-existing --no-ignores "$@" < /dev/null; fi
}

add_path() {
    case ":$PATH:" in *":$BIN_DIR:"*) ok "PATH 已包含 $BIN_DIR"; return 0 ;; esac
    local rc line
    line="export PATH=\"$BIN_DIR:\$PATH\"  # remote-claude"
    case "$(basename "${SHELL:-}")" in
        zsh)  rc="${ZDOTDIR:-$HOME}/.zshrc" ;;
        bash) if [ "$(uname -s)" = Darwin ]; then rc="$HOME/.bash_profile"; else rc="$HOME/.bashrc"; fi ;;
        *)    rc="" ;;
    esac
    if [ "$ADD_PATH" = 0 ] || [ -z "$rc" ]; then
        warn "PATH 里没有 ${BIN_DIR}，请自己加上：export PATH=\"$BIN_DIR:\$PATH\""
    elif [ -f "$rc" ] && grep -qF "$line" "$rc"; then
        NEW_SHELL=1; ok "$rc 里已经加过 PATH"
    elif printf '\n%s\n' "$line" >> "$rc"; then
        NEW_SHELL=1; ok "已把 $BIN_DIR 加进 PATH（写在 ${rc}）"
    else
        warn "写不了 ${rc}，请自己加上：export PATH=\"$BIN_DIR:\$PATH\""
    fi
}

main() {
    local src="${BASH_SOURCE[0]:-}" REPO=""
    [ -n "$src" ] && [ -f "$src" ] && REPO="$(cd "$(dirname "$src")" && pwd)"
    if [ -z "$REPO" ] || [ ! -f "$REPO/bin/remote-claude" ]; then
        bootstrap "$@"
    fi

    BIN_DIR="${BIN_DIR:-$HOME/.local/bin}"
    local RC_HOME="${RC_HOME:-${XDG_CONFIG_HOME:-$HOME/.config}/remote-claude}"
    local FORCE=0 KEEP=0 IGNORES=1 SETUP=1 ROLE=""
    # 已经按客户端配过的 Linux 不改；WSL 当成自己的电脑
    if [ "$(uname -s)" = Linux ] && [ -d /run/systemd/system ] && [ ! -f "$RC_HOME/config" ] &&
        ! grep -qi microsoft /proc/version 2>/dev/null; then ROLE=vps; fi
    ADD_PATH=1 NEW_SHELL=0
    while [ $# -gt 0 ]; do
        case "$1" in
            --force)         FORCE=1; shift ;;
            --keep-existing) KEEP=1; shift ;;
            --no-ignores)    IGNORES=0; shift ;;
            --no-path)       ADD_PATH=0; shift ;;
            --no-setup)      SETUP=0; shift ;;
            --vps)           ROLE=vps; shift ;;
            --client)        ROLE=client; shift ;;
            --bin-dir)       [ $# -ge 2 ] || die "--bin-dir 需要参数"; BIN_DIR="$2"; shift 2 ;;
            -h|--help)       awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$src"; exit 0 ;;
            *)               die "未知参数 ${1}（--help 看用法）" ;;
        esac
    done
    local TS f n t cur c missing="" skipped=""
    TS="$(date +%Y%m%d%H%M%S)"

    head_ "安装命令 → $BIN_DIR"
    mkdir -p "$BIN_DIR" || exit 1
    for f in "$REPO"/bin/*; do
        n="$(basename "$f")"
        t="$BIN_DIR/$n"
        if [ -L "$t" ]; then
            cur="$(readlink "$t")"
            if [ "$cur" = "$f" ]; then ok "${n}（已是本仓库的链接）"; continue; fi
            if [ "$KEEP" = 1 ]; then warn "${n} 保留不动（现在指向 ${cur}）"; skipped="$skipped $n"; continue; fi
            rm -f "$t"
        elif [ -e "$t" ]; then
            if [ "$KEEP" = 1 ]; then warn "${n} 保留不动（是你自己的文件）"; skipped="$skipped $n"; continue; fi
            mv "$t" "$t.bak.$TS" || { bad "$n 备份失败"; continue; }
            warn "$n 原文件已备份为 $n.bak.$TS"
        fi
        ln -s "$f" "$t" && ok "$n"
    done
    [ -z "$skipped" ] || warn "要换成本仓库的版本，运行 $REPO/install.sh（原文件会备份）"
    add_path

    if [ "$ROLE" = vps ]; then
        [ "$SETUP" = 1 ] || return 0
        PATH="$BIN_DIR:$PATH" exec "$REPO/vps.sh" install
    fi

    head_ "配置 → $RC_HOME"
    mkdir -p "$RC_HOME/ignores" || exit 1
    if [ -f "$RC_HOME/config" ] && [ "$FORCE" != 1 ]; then
        ok "config 已存在，保留不动"
    else
        [ -f "$RC_HOME/config" ] && cp "$RC_HOME/config" "$RC_HOME/config.bak.$TS"
        cp "$REPO/config/config.example" "$RC_HOME/config" && ok "config 已生成"
    fi
    if [ "$IGNORES" = 1 ]; then
        for f in "$REPO"/config/ignores/*.ignore; do
            n="$(basename "$f")"
            if [ -f "$RC_HOME/ignores/$n" ] && [ "$FORCE" != 1 ]; then ok "ignores/$n 已存在，保留不动"
            else cp "$f" "$RC_HOME/ignores/$n" && ok "ignores/$n"; fi
        done
    fi
    mkdir -p "$HOME/.ssh/cm" && chmod 700 "$HOME/.ssh" "$HOME/.ssh/cm"   # ssh 连接复用的 socket 放这里

    head_ "依赖"
    for c in ssh mutagen mosh tmux; do
        if command -v "$c" >/dev/null 2>&1; then ok "$c"; else warn "$c 还没装"; missing="$missing $c"; fi
    done
    [ -z "$missing" ] || printf '  缺的会在向导里用 Homebrew 装好\n'

    [ "$SETUP" = 1 ] || return 0
    head_ "装好了"
    if [ -t 0 ] && [ -t 1 ]; then
        local a
        printf '  现在进入向导，配置 VPS？[Y/n] '
        IFS= read -r a || a=n
        case "$a" in ""|y|Y|yes|YES) PATH="$BIN_DIR:$PATH" exec "$REPO/bin/remote-claude" setup ;; esac
    fi
    [ "$NEW_SHELL" = 0 ] || printf '  先新开一个终端（让 PATH 生效），然后\n'
    printf '  运行 remote-claude setup 开始配置\n'
}

# 整个脚本读完才开始跑：curl 传到一半断了不会执行半截
main "$@"; exit $?
