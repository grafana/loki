#!/bin/sh
# Run with sh tools/packaging/loki-postinstall_test.sh
set -eu

script=$(dirname "$0")/loki-postinstall.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Give the postinstall script an isolated PATH so it cannot manage host services.
ln -s "$(command -v awk)" "$tmp/awk"
cat > "$tmp/id" <<'MOCK'
#!/bin/sh
exit 0
MOCK
cat > "$tmp/systemctl" <<'MOCK'
#!/bin/sh
if [ "$1" = --version ]; then
    echo 'systemd 255'
else
    echo "systemctl $*" >> "$LOG"
fi
MOCK
cat > "$tmp/deb-systemd-invoke" <<'MOCK'
#!/bin/sh
echo "deb-systemd-invoke $*" >> "$LOG"
# A policy denial is a successful no-op. A helper failure must not trigger a fallback.
case "$POLICY" in
    deny) exit 0 ;;
    error) exit 1 ;;
    allow) systemctl "$@" ;;
esac
MOCK
chmod +x "$tmp/id" "$tmp/systemctl" "$tmp/deb-systemd-invoke"

check() {
    expected=$1
    shift
    : > "$tmp/log"
    PATH="$tmp" LOG="$tmp/log" /bin/sh "$script" "$@" >/dev/null
    actual=$(cat "$tmp/log")
    if [ "$actual" != "$expected" ]; then
        printf 'Failed for %s (RUNLEVEL=%s, policy=%s)\nExpected:\n%s\nGot:\n%s\n' \
            "$*" "$RUNLEVEL" "$POLICY" "$expected" "$actual" >&2
        exit 1
    fi
}

setup='systemctl daemon-reload
systemctl unmask loki
systemctl preset loki
systemctl enable loki'
request="$setup
deb-systemd-invoke start loki.service"

export RUNLEVEL='' POLICY=allow
check "$request
systemctl start loki.service" configure
POLICY=deny check "$request" configure ''
POLICY=error check "$request" configure
RUNLEVEL=1 check "$setup" configure
check '' configure 3.0.0
RUNLEVEL=1 check "$setup
systemctl restart loki" 1
check '' 2
