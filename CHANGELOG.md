# Changelog

## 0.1.0

First public preview.

- Mailbox extraction to `.eml`, with resume and folder tree preservation.
- Date consistency checks and HTML / CSV reports.
- Optional upload to S3-compatible storage with integrity checks.
- Full-fidelity mailbox copy through the Microsoft Graph mailbox import/export API.
- Online archive (In-Place Archive) listing, copy and backup (beta API).
- `.fts` backup and restore, locally or from S3, including into another tenant.
- Sign-in by browser (PKCE), device code or client secret.
- Step-by-step Microsoft Entra ID setup guide.

Known limitations: the online archive relies on Microsoft's preview (beta) API, and the executable is not code-signed.
