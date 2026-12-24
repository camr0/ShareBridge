#!/bin/sh
set -eu

AGENT_UID=10001
AGENT_GID=10001

fix_ownership() {
    dir="$1"
    if [ ! -d "$dir" ]; then
        mkdir -p "$dir"
    fi
    # Never follow symlinks: exclude them from find and pass -h to chown.
    find "$dir" ! -type l \( ! -user "$AGENT_UID" -o ! -group "$AGENT_GID" \) -exec chown -h "$AGENT_UID:$AGENT_GID" {} +
}

if [ "$(id -u)" -eq 0 ]; then
    # Keep existing /root/.sharebridge volumes and bind mounts working on upgrade.
    if [ -d /root/.sharebridge ]; then
        export HOME=/root
        if [ "$(stat -c '%a' /root 2>/dev/null || true)" != "711" ]; then
            chmod 0711 /root
        fi
        fix_ownership /root/.sharebridge
    else
        export HOME="${HOME:-/home/sharebridge}"
        fix_ownership "$HOME/.sharebridge"
    fi

    if [ -n "${SHAREBRIDGE_DATA_DIR:-}" ]; then
        fix_ownership "$SHAREBRIDGE_DATA_DIR"
    fi

    # Pass HOME explicitly because su-exec resets HOME to the target user's passwd entry.
    exec su-exec "$AGENT_UID:$AGENT_GID" env HOME="$HOME" "$@"
fi

exec "$@"
