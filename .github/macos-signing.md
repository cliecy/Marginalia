# macOS release signing

Release certificate SHA-256: `ACBC53F0A2E39BB926C930D049BDE86F3A238054B1CCA0D7A2CD9AD96A7937E4`

The release job imports this project’s dedicated self-signed certificate from
`MACOS_RELEASE_P12` (base64 PKCS#12) and `MACOS_RELEASE_PASSWORD` into a temporary
runner keychain. The fingerprint must match. Keep the original identity in the
maintainer’s login keychain. Restore that identity if either secret is lost.
Never commit private keys. The job runs in the `release`
environment, which only `main` can use, and takes these scripts from `main`.
Review changes to them and to the workflows before merging.

A consistent signing identity can help macOS recognize an update. The first
transition may require renewed permissions. This certificate does not provide
Apple notarization or Developer ID trust.
