#!/bin/bash
set -euo pipefail
codesign --force --sign "${MACOS_RELEASE_ID:?}" --timestamp=none "$1"
codesign --verify --strict --deep -R="certificate leaf = H\"$MACOS_RELEASE_ID\"" "$1"
