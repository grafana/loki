# Changelog

## 1.4.15 - 2026-12-14

- Credential snapshots now include the credential acquisition path and expose it through `GetCredentialPath`. The path comes from the same credential result, so callers can inspect it without refreshing credentials again.
- Cached OIDC credentials retain the acquisition path of the token source used for the exchange.
