#!/bin/sh
set -eu

AGENT_UID=10001
AGENT_GID=10001

fix_ownership() {
    dir="$1"
    mkdir -p "$dir"
    find "$dir" \( ! -user "$AGENT_UID" -o ! -group "$AGENT_GID" \) -exec chown "$AGENT_UID:$AGENT_GID" {} +
}

if [ "$(id -u)" -eq 0 ]; then
    # Keep existing /root/.sharebridge volumes and bind mounts working on upgrade.
    if [ -d /root/.sharebridge ]; then
        export HOME=/root
        chmod 0711 /root
        fix_ownership /root/.sharebridge
    else
        export HOME="${HOME:-/home/sharebridge}"
        fix_ownership "$HOME/.sharebridge"
    fi

    if [ -n "${SHAREBRIDGE_DATA_DIR:-}" ]; then
        fix_ownership "$SHAREBRIDGE_DATA_DIR"
    fi

    exec su-exec "$AGENT_UID:$AGENT_GID" "$@"
fi

exec "$@"
