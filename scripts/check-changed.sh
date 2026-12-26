#!/bin/bash
# One local selector for staged changes, or an explicit review range: native
# lint by default; --tests also runs the selection's short tests on request.
set -euo pipefail
exec python3 "$(dirname "$0")/check_changed.py" "$@"
