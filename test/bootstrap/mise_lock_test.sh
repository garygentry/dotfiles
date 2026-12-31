#!/usr/bin/env bash
# Run the real install script and helpers with local files and a fake mise.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
TMPROOT="$(mktemp -d)"
trap 'rm -rf "$TMPROOT"' EXIT
export HOME="$TMPROOT/home" DOTFILES_DIR="$TMPROOT/engine" DOTFILES_CONTENT_DIR="$TMPROOT/overlay"
export DOTFILES_HOME="$HOME" DOTFILES_XDG_CONFIG_HOME="$HOME/.config"
export DOTFILES_MODULE_DIR="$ROOT/modules/mise" DOTFILES_SETTING_LOCKFILE=mise.lock
export DOTFILES_SETTING_TOOLS=$'fzf=0.65.2\nnode=22.19.0'
export LOG="$TMPROOT/calls" PATH="$TMPROOT/bin:$PATH"
mkdir -p "$TMPROOT/bin" "$DOTFILES_CONTENT_DIR" "$DOTFILES_DIR/.state" "$HOME"
cat >"$TMPROOT/bin/mise" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$LOG"
case "$1" in
    --version) echo "2026.9.14" ;;
    install) if [[ "$*" == *--force* && -n "$FAIL_REFRESH" ]]; then exit 1; fi ;;
esac
FAKE
chmod +x "$TMPROOT/bin/mise"

install_mise() (
    # shellcheck source=lib/helpers.sh
    source "$ROOT/lib/helpers.sh"
    render_template() { : >"$2"; }
    uname() { if [[ "$1" == -s ]]; then echo Linux; else echo aarch64; fi; }
    # shellcheck source=modules/mise/install.sh
    source "$DOTFILES_MODULE_DIR/install.sh"
)

lock="$DOTFILES_CONTENT_DIR/mise.lock"
cfg="$DOTFILES_XDG_CONFIG_HOME/mise"
cp "$ROOT/test/integration/fixtures/mise-overlay/mise.lock" "$lock"
install_mise
if grep -q -- '--force' "$LOG"; then exit 1; fi
# Another installed module, including a backend option. A personal fragment
# and a change to the x64 download must not trigger a reinstall.
: >"$DOTFILES_DIR/.state/extra.json"
printf '%s\n' '# Managed by dotfiles module extra. Do not edit.' '[tools]' '"github:atuinsh/atuin[matching=musl]" = "18.22.0"' >"$cfg/conf.d/extra.toml"
printf '%s\n' '[tools]' '"ripgrep" = "14.1.1"' >"$cfg/conf.d/personal.toml"
sed -e 's/fzf-0.65.2-linux_arm64/fzf-new-linux_arm64/' \
    -e 's/76d12818/00000000/' -e 's/c827481c/11111111/' \
    -e 's/node-v22.19.0-linux-x64/node-new-linux-x64/' "$cfg/mise.lock" >"$lock"
: >"$LOG"
set +e
FAIL_REFRESH=1 install_mise
rc=$?
set -e
if [[ $rc -eq 0 ]]; then
    echo "expected the failed reinstall to fail the module" >&2
    exit 1
fi
: >"$LOG"
install_mise
cmp "$lock" "$cfg/mise.lock"
grep -F -- '--force' "$LOG" | grep -Fq -- 'fzf@0.65.2'
grep -F -- '--force' "$LOG" | grep -Fq -- 'github:atuinsh/atuin[matching=musl]@18.22.0'
if grep -F -- '--force' "$LOG" | grep -Eq 'node@|ripgrep@'; then
    echo "reinstalled an unrelated tool" >&2
    exit 1
fi
: >"$LOG"
install_mise
if grep -q -- '--force' "$LOG"; then exit 1; fi
echo "PASS: re-locking refreshes only matching managed tools and retries failures"
