#!/usr/bin/env bash
# sync.sh — 把当前目录这个项目同步到 VPS（macOS / Linux）。命令由 VPS 上的 remote-claude 打印：
#
#   curl -fsSL …/sync.sh | bash -s -- ssh://用户@地址:端口/项目根目录 [选项]
#
#   --name <名字>   在 VPS 上叫什么（默认当前目录名）
#   --stop          停止同步这个项目（两边文件都保留）
#   -y              不确认
#
# 做的事：没有 Mutagen 就下载一份到 ~/.local；配好 SSH 免密；建立双向同步。可以反复执行。

set -uo pipefail

MV=0.18.1
RAW="${RC_RAW_URL:-https://raw.githubusercontent.com/makaixindalao/remote-claude/main}"

ok()   { printf '  \033[32m✓\033[0m %s\n' "$*"; }
info() { printf '  %s\n' "$*"; }
die()  { printf '\n同步没有建立：%s\n' "$*" >&2; exit 1; }
confirm() {
    [ "$YES" = 1 ] && return 0
    local a
    (exec < /dev/tty) 2>/dev/null || die "需要确认「$1」，但这里不能输入；确定的话加 -y"
    printf '  %s [y/N] ' "$1" > /dev/tty
    IFS= read -r a < /dev/tty || return 1
    case "$a" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}

ensure_mutagen() {
    command -v mutagen >/dev/null 2>&1 && { ok "Mutagen"; return 0; }
    local d="$HOME/.local/opt/mutagen/$MV" f want got t
    if [ ! -x "$d/mutagen" ]; then
        case "$(uname -s)-$(uname -m)" in
            Darwin-arm64)               f=darwin_arm64 want=6f810416d9e5fc4fd5e18431146f8b3c5a2056ba5a24f76c1e66da86eb3257e2 ;;
            Darwin-x86_64)              f=darwin_amd64 want=7d06f7d8fcfe90bc7e55cc834a2f2f20c2e0af9ea9bc35911fc4341ad56a9bbf ;;
            Linux-aarch64|Linux-arm64)  f=linux_arm64  want=bcba735aebf8cbc11da9b3742118a665599ac697fa06bc5751cac8dcd540db8a ;;
            Linux-x86_64)               f=linux_amd64  want=7735286c778cc438418209f24d03a64f3a0151c8065ef0fe079cfaf093af6f8f ;;
            *) die "不支持的系统 $(uname -sm)" ;;
        esac
        info "下载同步工具 Mutagen…"
        t="$(mktemp -d)" || die "建不了临时目录"
        curl -fsSL "https://github.com/mutagen-io/mutagen/releases/download/v$MV/mutagen_${f}_v$MV.tar.gz" -o "$t/m.tgz" || die "Mutagen 下载失败，检查网络"
        if command -v sha256sum >/dev/null 2>&1; then got="$(sha256sum "$t/m.tgz")"; else got="$(shasum -a 256 "$t/m.tgz")"; fi
        [ "${got%% *}" = "$want" ] || die "Mutagen 校验和不对"
        mkdir -p "$d" && tar xzf "$t/m.tgz" -C "$d" || die "解压 Mutagen 失败"
        rm -rf "$t"
    fi
    mkdir -p "$HOME/.local/bin" && ln -sf "$d/mutagen" "$HOME/.local/bin/mutagen"
    PATH="$HOME/.local/bin:$PATH"
    mutagen version >/dev/null 2>&1 || die "Mutagen 跑不起来"
    ok "Mutagen（装在 ~/.local）"
}

ssh_() { ssh -n -o BatchMode=yes -o ConnectTimeout=15 -p "$PORT" "$DEST" "$@"; }

ensure_ssh() {
    command -v ssh >/dev/null 2>&1 || die "没有 ssh，请先安装 OpenSSH 客户端"
    local err k
    # accept-new：第一次连自动记下指纹；以后指纹变了仍然拒绝
    err="$(ssh -n -o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=accept-new -p "$PORT" "$DEST" true 2>&1)" && { ok "SSH"; return 0; }
    case "$err" in
        *"IDENTIFICATION HAS CHANGED"*) die "VPS 的主机指纹和以前不一样。如果是重装过系统，执行 ssh-keygen -R '$KNOWN' 后重试" ;;
        *[Pp]"ermission denied"*|*"Too many authentication failures"*) ;;
        *) die "连不上 ${DEST}（端口 ${PORT}）：$(printf '%s' "$err" | tail -n 1)" ;;
    esac
    for k in "$HOME/.ssh/id_ed25519" "$HOME/.ssh/id_ecdsa" "$HOME/.ssh/id_rsa"; do [ -f "$k.pub" ] && break; k=""; done
    if [ -z "$k" ]; then
        k="$HOME/.ssh/id_ed25519"
        [ ! -e "$k" ] || die "$k 没有对应的 .pub 公钥文件，先用 ssh-keygen -y 补上"
        mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh"
        ssh-keygen -q -t ed25519 -N '' -f "$k" < /dev/null || die "生成 SSH 密钥失败"
    fi
    info "第一次连接，请输入 VPS 的登录密码（只用这一次）"
    ssh -o PubkeyAuthentication=no -o PreferredAuthentications=keyboard-interactive,password -p "$PORT" "$DEST" \
        "umask 077; mkdir -p ~/.ssh; { echo; tr -d '\r'; } >> ~/.ssh/authorized_keys" < "$k.pub" ||
        die "没登录上。VPS 如果只允许密钥登录，把 $k.pub 的内容加到 VPS 的 ~/.ssh/authorized_keys，再执行一次"
    ssh_ true 2>/dev/null || die "VPS 不接受密钥登录。在 VPS 上运行 remote-claude install，按提示打开，然后再执行一次"
    ok "SSH 免密已配好"
}

main() {
    local target="" name="" stop=0 here hp rest root sname row ign line flags=() rdir
    YES=0
    while [ $# -gt 0 ]; do
        case "$1" in
            --name) [ $# -ge 2 ] || die "--name 需要参数"; name="$2"; shift 2 ;;
            --stop) stop=1; shift ;;
            -y|--yes) YES=1; shift ;;
            ssh://*) target="$1"; shift ;;
            *) die "看不懂的参数：$1" ;;
        esac
    done
    [[ "$target" =~ ^ssh://([A-Za-z0-9._-]+)@(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+):([0-9]+)(/[A-Za-z0-9._/-]+)$ ]] ||
        die "命令不完整，请在 VPS 上运行 remote-claude sync-command 重新复制"
    local user="${BASH_REMATCH[1]}" h="${BASH_REMATCH[2]}"
    PORT="${BASH_REMATCH[3]}" root="${BASH_REMATCH[4]%/}"
    hp="${h#\[}"; hp="${hp%\]}"; DEST="$user@$hp"
    if [ "$PORT" = 22 ]; then KNOWN="$hp"; else KNOWN="[$hp]:$PORT"; fi

    here="$(pwd -P)"
    case "$(cd "$HOME" && pwd -P)/" in "${here%/}/"*) die "当前在 ${here}，这不是项目目录。先 cd 到要同步的项目里" ;; esac
    [ -n "$name" ] || name="$(basename "$here")"
    [[ "$name" =~ ^[A-Za-z0-9_][A-Za-z0-9._-]*$ ]] || die "目录名「${name}」里有空格或特殊字符，用 --name 起个英文名字"
    rdir="$root/$name"

    printf '\n  %s  →  %s:%s\n\n' "$here" "$DEST" "$rdir"
    ensure_mutagen
    # 同一个目录只建一条：按两边的路径认，不按名字认
    row="$(mutagen sync list --template '{{range .}}{{.Identifier}}|{{.Alpha.Path}}|{{.Beta.Path}}|{{.Beta.Host}}{{"\n"}}{{end}}' 2>/dev/null |
        awk -F'|' -v a="$here" -v b="$rdir" '$2 == a && $3 == b { print $1; exit }')"
    if [ "$stop" = 1 ]; then
        [ -n "$row" ] || { info "这个目录没有在同步"; return 0; }
        mutagen sync terminate "$row" && ok "已停止，两边的文件都保留着"; return
    fi
    ensure_ssh
    if [ -n "$row" ]; then
        mutagen sync resume "$row" >/dev/null 2>&1
        mutagen sync flush "$row" >/dev/null || die "同步出错，看详情：mutagen sync list -l"
        ok "这个项目已经在同步了"; return 0
    fi
    if [ -n "$(ssh_ "ls -A '$rdir' 2>/dev/null | head -n 1")" ]; then
        info "VPS 上已经有 ${rdir}，里面有文件。"
        info "两边会合并：只有一边有的文件会补到另一边，两边都有但内容不同的会保留成冲突等你处理。"
        confirm "确定是同一个项目，继续？" || die "已取消。想用别的名字可以加 --name"
    fi
    if [ -f "${RC_IGNORE_FILE:-}" ]; then ign="$(cat "$RC_IGNORE_FILE")"
    else ign="$(curl -fsSL "$RAW/config/ignores/common.ignore")" || die "忽略规则下载失败，检查网络"; fi
    while IFS= read -r line; do
        line="${line%$'\r'}"
        case "$line" in ''|\#*) ;; *) flags+=("--ignore=$line") ;; esac
    done <<IGN
$ign
IGN
    ssh_ "mkdir -p '$root' ~/.local/state/rcweb" || die "在 VPS 上建目录失败"
    sname="rc-$(printf '%s' "$name" | sed 's/[^A-Za-z0-9]/-/g')"
    mutagen sync list "$sname" >/dev/null 2>&1 && sname="$sname-$(printf '%s' "$here$DEST" | cksum | cut -d' ' -f1)"
    mutagen sync create --name "$sname" --label managed-by=remote-claude-sync "${flags[@]}" \
        "$here" "$user@$hp:$PORT:$rdir" < /dev/null || die "建立同步失败（原因见上面）"
    info "第一次同步，文件多的话要等一会儿…"
    mutagen sync flush "$sname" > /dev/null || die "同步出错，看详情：mutagen sync list -l $sname"
    # 记进网页端的项目列表
    ssh_ "f=~/.local/state/rcweb/synced-projects; grep -qxF '$name' \$f 2>/dev/null || echo '$name' >> \$f"
    ok "同步好了，以后两边的改动会自动同步"
    if [ "$(uname -s)" = Darwin ]; then mutagen daemon register >/dev/null 2>&1
    else info "重启电脑后执行一次 mutagen daemon start，同步会接着跑"; fi
    printf '\n  看状态：mutagen sync list\n  停止：  在这个目录里再执行一次刚才的命令，末尾加上 --stop\n\n'
}
main "$@"; exit $?
