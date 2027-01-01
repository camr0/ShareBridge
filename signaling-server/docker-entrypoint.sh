#!/bin/sh
set -eu

if [ "$(id -u)" -eq 0 ]; then
    # Older releases wrote PocketBase files as root. Leave symlink targets alone.
    find /data -xdev ! -type l \( ! -user sharebridge -o ! -group sharebridge \) \
        -exec chown -h sharebridge:sharebridge {} +
    exec su-exec sharebridge "$@"
fi

exec "$@"
