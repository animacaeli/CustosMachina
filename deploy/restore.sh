#!/bin/sh
# ./restore.sh ARCHIVE [--data-dir DIR] [--passphrase-file FILE] [--database NAME]
# 请将本脚本和 restore.py 放在一起。只在隔离目录操作可信的平台自备份。
set -eu
umask 077
for python in python3 python3.14 python3.13 python3.12 python3.11 python3.10; do
    if command -v "$python" >/dev/null && "$python" -I -c 'import sqlite3, sys; sys.exit(sys.version_info < (3, 10))' 2>/dev/null; then
        exec "$python" -I "$(dirname "$0")/restore.py" "$@"
    fi
done
echo '恢复需要带 sqlite3 的 Python 3.10 或更高版本' >&2
exit 1
