# Office 365 Extract

A small Windows tool to **extract, verify, back up and move Microsoft 365 mailboxes** through Microsoft Graph, including the **online archive** (In-Place Archive).

It is a single executable with a simple graphical interface: no installation, no runtime, no telemetry.

## Features

- **Extract** a whole mailbox as standard `.eml` files, keeping the original folder tree.
- **Verify date consistency**: compare the dates stored by Exchange with the dates written in each message, and spot dates rewritten by past migrations or PST imports. The results go into HTML and CSV reports.
- **Upload to S3**: send every file to any S3-compatible object storage (AWS or other providers), with an integrity check on each upload.
- **Copy a mailbox** to another mailbox, for example a shared mailbox, in full fidelity: dates, read state, flags and attachments are preserved.
- **Online archive**: list, copy and back up the In-Place Archive, including auto-expanding archives.
- **Full-fidelity backup and restore**: save items as `.fts` files, locally and/or on S3, and restore them into any mailbox, even in another tenant.
- **Resumable**: every long operation can be stopped and restarted without duplicates. Exchange throttling is handled automatically.

## Download

Get `Office365Extract.exe` from the [Releases](../../releases) page, then run it. Windows SmartScreen may warn you the first time, because the file is not code-signed: click **More info → Run anyway**.

## Quick start

1. **Tab 1**: keep the **Browser** sign-in method and leave **Mailbox to extract** empty (it means your own mailbox). Choose a local output folder, then click **Sign in**.
2. Click **Scan folders**, then untick any folder you don't want.
3. Click **Extract (.eml)**.
4. Click **Verify / report**. The HTML summary opens in your browser.

Online archives, copies, backups and restores need an **app registration** with application permissions. See the [User Guide](docs/USER_GUIDE.md#3-creating-the-app-registration-application-mode).

## Permissions (application mode)

| Microsoft Graph application permission | Used for |
|---|---|
| `Mail.Read` | extracting messages, checking the target |
| `User.Read.All` | resolving mailboxes |
| `MailboxFolder.ReadWrite.All` | reading folder trees, creating folders in the target |
| `MailboxItem.Read.All` | listing items |
| `MailboxItem.ImportExport.All` | full-fidelity export / import |

## Documentation

- [User Guide](docs/USER_GUIDE.md): sign-in modes, app registration, extraction, date checks, S3, copy, archive, backup and restore, troubleshooting.

## Building from source

Requirements: [Go](https://go.dev/dl/) 1.24 or later. The build works from Windows, Linux or macOS, because Go cross-compiles to Windows.

```bash
go mod tidy
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H windowsgui" -o Office365Extract.exe .
```

On Windows (PowerShell):

```powershell
go mod tidy
$env:GOOS="windows"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w -H windowsgui" -o Office365Extract.exe .
```

Run the tests (they use a simulated Graph server and run on any OS):

```bash
go test ./...
```

`rsrc_windows_amd64.syso` embeds the Windows manifest and the icon. To regenerate it after changing `app.manifest` or `app.ico`:

```bash
go run github.com/akavel/rsrc@latest -manifest app.manifest -ico app.ico -arch amd64 -o rsrc_windows_amd64.syso
```

Each tag `v*` pushed to the repository triggers a GitHub Actions build that publishes the executable as a release.

## Project layout

| File | Role |
|---|---|
| `main.go` | Windows user interface (lxn/walk) |
| `auth.go` | Sign-in: browser (PKCE), device code, client secret |
| `graph.go` | Microsoft Graph client: retries, throttling, 4-request concurrency limit per mailbox |
| `extract.go` | `.eml` extraction, manifest, resume, S3 upload |
| `verify.go` | Header parsing, date checks, reports |
| `migrate.go` | Mailbox import/export API: copy, online archive, `.fts` backup and restore, target check |
| `s3.go` | Minimal S3 client (AWS Signature V4) |
| `sys_windows.go` | File timestamps and DPAPI encryption of stored secrets |

## Limitations

- The online archive is reachable only through Microsoft's **preview (beta)** mailbox import/export API, which may change without notice.
- Exchange allows 4 concurrent requests per application and per mailbox, so large mailboxes take hours.
- `.fts` files can only be restored into an Exchange Online mailbox.

## License

[MIT](LICENSE). The software is provided "as is", without warranty: test on a small mailbox before running large operations.
