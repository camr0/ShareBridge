#!/bin/sh
set -eu

GATEWAY_UID=10001
GATEWAY_GID=10001

fix_ownership() {
    dir="$1"
    if [ ! -d "$dir" ]; then
        mkdir -p "$dir"
    fi
    # Never follow symlinks: exclude them from find and pass -h to chown.
    find "$dir" ! -type l \( ! -user "$GATEWAY_UID" -o ! -group "$GATEWAY_GID" \) -exec chown -h "$GATEWAY_UID:$GATEWAY_GID" {} +
}

if [ "$(id -u)" -eq 0 ]; then
    # Keep existing /root/.sharebridge volumes and bind mounts working on upgrade.
    if [ -d /root/.sharebridge ]; then
        export HOME=/root
    else
        export HOME="${HOME:-/home/sharebridge}"
    fi

    # Only migrate ownership and drop privileges when CAP_SETUID/CAP_SETGID are available
    # (containers using cap_drop: ALL without user: 10001:10001 cannot run chown/su-exec).
    if su-exec "$GATEWAY_UID:$GATEWAY_GID" true 2>/dev/null; then
        if [ -d /root/.sharebridge ]; then
            if [ "$(stat -c '%a' /root 2>/dev/null || true)" != "711" ]; then
                chmod 0711 /root
            fi
            fix_ownership /root/.sharebridge
        else
            fix_ownership "$HOME/.sharebridge"
        fi

        if [ -n "${SHAREBRIDGE_DATA_DIR:-}" ]; then
            fix_ownership "$SHAREBRIDGE_DATA_DIR"
        fi

        # Pass HOME explicitly because su-exec resets HOME to the target user's passwd entry.
        exec su-exec "$GATEWAY_UID:$GATEWAY_GID" env HOME="$HOME" "$@"
    fi

    echo "sharebridge-gateway: cannot drop privileges (missing CAP_SETUID/CAP_SETGID); running as uid 0. Set user: \"$GATEWAY_UID:$GATEWAY_GID\" and chown your data directory to run non-root." >&2
fi

exec "$@"
