#!/bin/bash
# Release jobs only. Import into an ephemeral keychain, without changing system trust.
set -euo pipefail
umask 077
: "${RUNNER_TEMP:?}" "${GITHUB_ENV:?}" "${MACOS_RELEASE_P12:?}" "${MACOS_RELEASE_PASSWORD:?}"
expected=ACBC53F0A2E39BB926C930D049BDE86F3A238054B1CCA0D7A2CD9AD96A7937E4
work=$(mktemp -d "$RUNNER_TEMP/signing.XXXXXXXX")
keychain="$work/release.keychain-db"
trap 'rm -f "$work/cert.p12"' EXIT
password=$(openssl rand -hex 32)
printf '%s' "$MACOS_RELEASE_P12" | base64 -D > "$work/cert.p12"
security create-keychain -p "$password" "$keychain"
printf 'RELEASE_KEYCHAIN=%s\n' "$keychain" >> "$GITHUB_ENV"
security set-keychain-settings -lut 7200 "$keychain"
security unlock-keychain -p "$password" "$keychain"
security import "$work/cert.p12" -k "$keychain" -P "$MACOS_RELEASE_PASSWORD" -T /usr/bin/codesign
security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
hashes=$(security find-certificate -a -Z "$keychain")
[[ $(awk '/^SHA-256 hash:/ {print $3}' <<<"$hashes") == "$expected" ]] || { echo "Unexpected release certificate" >&2; exit 1; }
identity=$(awk '/^SHA-1 hash:/ {print $3}' <<<"$hashes")
[[ $identity =~ ^[0-9A-F]{40}$ ]]
# Self-signed certificates are excluded by find-identity -v.
security find-identity -p codesigning "$keychain" | grep -F "$identity" >/dev/null
printf 'MACOS_RELEASE_ID=%s\n' "$identity" >> "$GITHUB_ENV"
# codesign and bundlers resolve the identity through the user search list.
existing=()
while IFS= read -r entry; do
    if [[ -n "$entry" && "$entry" != "$keychain" ]]; then existing+=("$entry"); fi
done < <(security list-keychains -d user | sed -E 's/^[[:space:]]*"//;s/"$//')
security list-keychains -d user -s "$keychain" "${existing[@]}"
