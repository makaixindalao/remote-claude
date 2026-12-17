#!/usr/bin/env bash
# uninstall.sh — 从本机卸载 remote-claude（= remote-claude uninstall）
#
#   ./uninstall.sh           摘掉命令、PATH 那一行、自动发现任务
#   ./uninstall.sh --dry-run 只列出会做什么
#
# 不会动的：项目文件、配置（~/.config/remote-claude）、~/.ssh/config、正在跑的同步、VPS 上的一切。
# 想连这些一起停掉，先运行：remote-claude sync down；remote-claude web uninstall

set -uo pipefail

REPO="$(cd "$(dirname "$0")" && pwd)"
BIN_DIR="${BIN_DIR:-$HOME/.local/bin}"
RC_HOME="${RC_HOME:-${XDG_CONFIG_HOME:-$HOME/.config}/remote-claude}"
DRY=0
case "${1:-}" in
    "") ;;
    --dry-run) DRY=1 ;;
    -h|--help) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
    *) printf 'uninstall: 未知参数 %s\n' "$1" >&2; exit 1 ;;
esac
say() { if [ "$DRY" = 1 ]; then printf '  将%s\n' "$*"; else printf '  已%s\n' "$*"; fi; }

for f in "$REPO"/bin/*; do
    n="$(basename "$f")"
    t="$BIN_DIR/$n"
    if [ -L "$t" ] && [ "$(readlink "$t")" = "$f" ]; then
        [ "$DRY" = 1 ] || rm -f "$t" || continue
        say "移除 $t"
        # 有备份就放回去
        b="$(ls -t "$t".bak.* 2>/dev/null | head -1)"
        if [ -n "$b" ]; then
            [ "$DRY" = 1 ] || mv "$b" "$t"
            say "还原备份 $b"
        fi
    fi
done

# 只删 install.sh 加的那一行；cat 回去而不是 mv，rc 文件是软链时不会断开
for rc in "${ZDOTDIR:-$HOME}/.zshrc" "$HOME/.bash_profile" "$HOME/.bashrc"; do
    line="export PATH=\"$BIN_DIR:\$PATH\"  # remote-claude"
    [ -f "$rc" ] && grep -qxF "$line" "$rc" || continue
    if [ "$DRY" != 1 ]; then
        tmp="$(mktemp)" && cp "$rc" "$tmp" && { grep -vxF "$line" "$tmp" > "$rc"; rm -f "$tmp"; }
    fi
    say "从 $rc 去掉 PATH 那一行"
done

label=com.remote-claude.rcsync-autodiscover
plist="$HOME/Library/LaunchAgents/$label.plist"
if [ -f "$plist" ]; then
    if [ "$DRY" != 1 ]; then launchctl bootout "gui/$(id -u)/$label" 2>/dev/null; rm -f "$plist"; fi
    say "关闭自动发现任务"
fi

cat <<TIP

  这些保留着，不需要了可以自己删：
    仓库      $REPO
    配置      $RC_HOME
    同步      仍在后台运行；查看：mutagen sync list，停掉：mutagen sync terminate <名字>
TIP
