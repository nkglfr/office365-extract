# Office 365 Extract — User Guide

Office 365 Extract is a single Windows executable (`Office365Extract.exe`) for Windows 10/11. It needs no installation and no runtime. It uses Microsoft Graph to:

1. **Extract** every message of a Microsoft 365 mailbox as standard `.eml` files, keeping the original folder tree.
2. **Verify** the extraction, and in particular the **consistency of message dates**, then produce reports.
3. **Upload** the extracted files to any **S3-compatible object storage** (optional).
4. **Copy** a mailbox, or its **online archive**, to another mailbox in full fidelity.
5. **Back up** a mailbox or online archive as full-fidelity `.fts` files, locally and/or on S3, and **restore** them later into any mailbox, including one in another tenant.

Every long operation can be stopped and resumed: running it again continues where it stopped and never duplicates items.

---

## 1. Quick start

1. Run `Office365Extract.exe`. Windows SmartScreen may warn you the first time, because the file is not signed: click **More info → Run anyway**.
2. **Tab 1**: keep the **Browser** method, leave **Mailbox to extract** empty (it means your own mailbox), choose a **local output folder**, then click **Sign in**.
3. Click **Scan folders**. The table lists every folder with its item count. Untick any folder you don't want.
4. Click **Extract (.eml)**.
5. Click **Verify / report**. The HTML summary opens in your browser.

---

## 2. Sign-in methods

| Method | Use it for | Requirements |
|---|---|---|
| Browser (recommended) | Your own mailbox, or a mailbox you have delegated access to | None. The default App ID is Microsoft's public "Microsoft Graph Command Line Tools" client. If user consent is blocked in your tenant, an administrator must approve `Mail.Read` / `Mail.Read.Shared`. |
| Device code | Same as above, when the local browser sign-in is not possible | Same as above |
| Application + client secret | An administrator processing any mailbox in the tenant. **Required** for online archives, copies, backups and restores. | An app registration (section 3) |

In application mode, **Mailbox to extract** is mandatory.

---

## 3. Creating the app registration (application mode)

The [Entra ID setup guide](ENTRA_SETUP.md) gives every click and field in detail. Summary:

You need an account with at least the *Cloud Application Administrator* role. Granting admin consent usually needs a *Global Administrator*.

1. Go to **https://entra.microsoft.com → Entra ID → App registrations → New registration**. Give it a name, keep "Accounts in this organizational directory only", and leave the redirect URI empty. Click **Register**.
2. On the **Overview** page, note the **Application (client) ID** and the **Directory (tenant) ID**.
3. Open **API permissions → Add a permission → Microsoft Graph → Application permissions**, and add:

   | Permission | Used for |
   |---|---|
   | `Mail.Read` | extracting messages and checking the target |
   | `User.Read.All` | resolving mailboxes |
   | `MailboxFolder.ReadWrite.All` | reading folder trees (including the archive) and creating folders in the target |
   | `MailboxItem.Read.All` | listing items in folders |
   | `MailboxItem.ImportExport.All` | full-fidelity export and import (copy, backup, restore) |

4. Click **Grant admin consent for** *(your organization)*. All five lines must show a green "Granted" mark.
5. Open **Certificates & secrets → New client secret**. Copy the secret **Value** immediately, because it is shown only once. The "Secret ID" is not needed.
6. In Office 365 Extract, tab 1: choose **Application + client secret**, then enter the tenant ID, the application ID and the secret value.

Tips:

- After changing permissions, always click **Sign in** again: a token issued earlier does not include the new permissions. Allow 5 to 10 minutes for the change to propagate.
- To limit the application to specific mailboxes, use Exchange Online *RBAC for Applications*.
- Delete or rotate the secret when you no longer need it.

---

## 4. Tab 1 — Connection & extraction

| Setting | Meaning |
|---|---|
| Local output folder | Root folder. A sub-folder named after the mailbox is created inside it. |
| Parallel downloads | 1 to 8. Whatever the setting, the tool never sends more than 4 requests at a time to the same mailbox (Exchange limit). |
| Date gap tolerance (hours) | Threshold used by the date checks. The default is 24 hours. |
| Include hidden folders | Also lists hidden system folders. |
| Include Recoverable Items | Also extracts deleted items still held in Recoverable Items. |

Extraction details:
- Each message is downloaded in its original MIME format (`.eml`), as `YYYY-MM-DD_HHMMSS_Subject_hash.eml`.
- The file creation and modification times are set to the message's received date, so that sorting by date works in Explorer.
- Throttling responses (HTTP 429/503) are handled automatically: the tool waits and retries.

---

## 5. Verification and date consistency

**Verify / report** re-reads every extracted file and compares the dates stored by Exchange with the dates written in the message itself. It writes these reports in `_reports\`:

| File | Content |
|---|---|
| `summary.html` | Overview: totals, folders, yearly breakdown, detected import batches |
| `folders.csv` | Per folder: items reported by Exchange, listed, extracted, missing, anomalies, date range |
| `years.csv` | Messages per year, by Exchange received date and by `Date` header |
| `anomalies.csv` | One line per message with an anomaly |

The CSV files use `;` as separator and UTF-8 with BOM, so they open directly in Excel.

| Anomaly code | Meaning |
|---|---|
| `LATE_RECEIPT_vs_HEADER` | The received date is more than 7 days after the `Date` header. This typically means the date was rewritten by a migration or import. |
| `SENT_vs_HEADER_GAP` | The sent date stored by Exchange does not match the `Date` header. |
| `RECEIVED_vs_RECEIVED_HEADER_GAP` | The received date differs from the last `Received` header timestamp. |
| `RECEIVED_BEFORE_SENT`, `FUTURE_DATE`, `DATE_BEFORE_1990` | Inconsistent dates or default values. |
| `MISSING_HEADER_DATE`, `UNREADABLE_HEADER_DATE` | No usable `Date` header. This is common for drafts. |
| `MISSING_FILE`, `TRUNCATED_FILE` | Incomplete extraction. Run the extraction again: it resumes. |

The report also flags **import batches**: days on which many messages were "created" although they had been received long before, which points to a PST import or a migration.

---

## 6. Tab 2 — S3 storage (optional)

Works with any S3-compatible provider.

| Setting | Example |
|---|---|
| Endpoint | `https://s3.<region>.amazonaws.com`, or the endpoint given by your provider |
| Region | `eu-west-1`, or your provider's region code |
| Bucket | an existing bucket |
| Prefix | `mail-archives/mailbox-1` (empty = bucket root) |
| Access key / Secret key | credentials with write access to the bucket |
| Path-style addressing | tick it for most non-AWS providers |

- Click **Test S3 connection**: it writes a small test object.
- Every upload is integrity-checked (ETag compared with the MD5 of the file). Each object carries `received`, `sent`, `message-id` and `graph-folder` metadata.
- **Do not keep the local copy after a verified upload**: files are then stored on S3 only.
- The manifest, logs and reports are uploaded as well.

---

## 7. Tab 3 — Copy, backup and restore

These features require **Application + client secret** mode. They use Microsoft's mailbox import/export API, which copies items in full fidelity: dates, read/unread state, flags and attachments are preserved, and items do not turn into drafts.

### 7.1 Copy a mailbox to another mailbox

1. Enter the **Target mailbox**, for example a shared mailbox.
2. **Put everything under an "Import - …" folder**: when ticked, the copy goes into a dedicated folder. When unticked, items are merged into the matching existing folders (Inbox, Sent Items…).
3. Click **Copy / back up**, then **Check target**. The check looks for every extracted Message-ID in the target and compares received dates. Its result is written to `_reports\target_check_<mailbox>.csv`.

Note: an unlicensed shared mailbox is limited to 50 GB.

### 7.2 Online archive (In-Place Archive)

The online archive is **not** visible to the standard Graph mail API. It is available only through the **preview (beta)** version of the import/export API. Test on a small volume first.

1. Tick **Source = ONLINE ARCHIVE**, then click **Scan folders**: the table now shows the archive folders and item counts. Tick the folders you want.
2. Archive folders cannot be extracted as `.eml`. Use a copy (7.1) or a backup (7.3).
3. To copy into the **archive** of the target mailbox, tick **Target = ONLINE ARCHIVE**. The target archive must be enabled first:
   ```powershell
   Enable-Mailbox target@example.com -Archive
   ```
   This needs a licence that includes archiving.

Auto-expanding archives are supported: redirected folders and auxiliary archives are handled automatically.

### 7.3 Full-fidelity backup (.fts)

1. Tick **Full-fidelity backup (.fts)**. Leave **Target mailbox** empty for a backup only.
2. Optionally enable S3 (tab 2). With "Do not keep the local copy", backups exist on S3 only.
3. Click **Copy / back up**.

Each item is saved as one `.fts` file in `Backup_FTS\` (mailbox) or `Backup_Archive_FTS\` (online archive), with the original folder tree.

**About the .fts format**: it is Microsoft's full-fidelity export stream. It keeps everything, but no common application can open it. Use it by restoring it (7.4). To get readable `.eml` files of an archive, copy the archive into a mailbox first, then run Scan → Extract → Verify on that mailbox.

### 7.4 Restore a backup

1. Sign in (application mode) to the tenant that holds the destination mailbox. It can be **another tenant**: in that case, create the app registration in that tenant (section 3).
2. Tab 3: enter the destination in **Target mailbox**. Tick **Source = ONLINE ARCHIVE** if the backup was made from an archive, and **Target = ONLINE ARCHIVE** to restore into the destination's archive.
3. Keep the same S3 settings if the `.fts` files are stored on S3 only.
4. Click **Restore .fts → target**, then select the backup folder: the folder named after the original mailbox, which contains `_extraction`.

The folder tree is recreated. If the restore is interrupted, run it again: items already restored are skipped.

---

## 8. Output folder structure

```
<output folder>\<mailbox address>\
  Mails\<folder tree>\YYYY-MM-DD_HHMMSS_Subject_hash.eml
  Backup_FTS\<folder tree>\*.fts              (mailbox backup)
  Backup_Archive_FTS\<folder tree>\*.fts      (online archive backup)
  _extraction\manifest.jsonl                  (one line per extracted message)
  _extraction\folders.json, errors.jsonl, run.log
  _extraction\reimport_*.jsonl                (copy / backup / restore resume logs)
  _reports\summary.html, folders.csv, years.csv, anomalies.csv, target_check_*.csv
```

---

## 9. Troubleshooting

| Message | Cause and fix |
|---|---|
| `HTTP 403 ErrorAccessDenied` | A permission is missing or was not granted. Check the five permissions and the admin consent, then **Sign in** again. |
| `Authorization_RequestDenied` | Missing `User.Read.All`, or no admin consent. |
| `HTTP 429 ApplicationThrottled — MailboxConcurrency` | Another process uses the same app on the same mailbox, for example a second window of the tool. Run operations one after the other. The tool retries automatically. |
| `no online archive found` | The archive is not enabled for that mailbox, or the beta API is not available on the tenant. |
| `session expired: please sign in again` | The refresh token was revoked or expired. Click **Sign in**. |
| Device code does not appear | The code is also shown in the log at the bottom of the window. |

---

## 10. Security and privacy

- Settings are stored in `%APPDATA%\Office365Extract\config.json`. The client secret and the S3 secret key are encrypted with Windows DPAPI, so only your Windows account can read them.
- The tool talks only to Microsoft (sign-in and Graph) and, if configured, to your S3 endpoint. It sends no telemetry.
- An application with these permissions can read every mailbox of the tenant: protect the secret, and delete it when the work is done.

---

## 11. Limits

- The online archive relies on a Microsoft **preview (beta)** API, which may change without notice.
- Exchange limits each application to 4 concurrent requests per mailbox. Large mailboxes take several hours.
- The `.fts` format can only be restored into an Exchange Online mailbox.
- This software is provided "as is", without warranty. Test on a small mailbox or a few folders before running large operations.

---

## 12. Building from source

See the [README](../README.md#building-from-source).
