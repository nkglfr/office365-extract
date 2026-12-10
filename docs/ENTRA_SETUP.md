# Microsoft Entra ID setup — step by step

This guide explains **where to go and what to click** in Microsoft 365 so that Office 365 Extract can read (and, if needed, write to) mailboxes.

Portal labels may vary slightly with your language and Microsoft's interface updates. The paths below use the English interface as of late 2026.

---

## 1. Which setup do you need?

| What you want to do | Sign-in method in the tool | What to set up |
|---|---|---|
| Extract **your own** mailbox | Browser (or Device code) | Usually nothing. If you see "Need admin approval", follow [section 2](#2-browser-sign-in-user-consent). |
| Extract **someone else's** mailbox, a shared mailbox or a delegated mailbox | Browser (or Device code) | Full Access on that mailbox ([section 3](#3-give-yourself-access-to-another-mailbox)) |
| Extract **any** mailbox as an administrator | Application + client secret | An app registration ([section 4](#4-create-the-app-registration-application-mode)) |
| Use the **online archive**, **copy**, **back up** or **restore** | Application + client secret | An app registration ([section 4](#4-create-the-app-registration-application-mode)) |
| Copy or restore **into an online archive** | Application + client secret | The app registration, plus an enabled archive on the target ([section 5](#5-enable-the-online-archive-of-a-target-mailbox)) |

**Roles you need:**

- *Cloud Application Administrator* (or *Application Administrator*) to create an app registration.
- *Global Administrator* (or *Privileged Role Administrator*) to grant admin consent.
- *Exchange Administrator* to give mailbox permissions or enable archives.

---

## 2. Browser sign-in: user consent

With the **Browser** or **Device code** method, the tool uses Microsoft's public application *Microsoft Graph Command Line Tools*. The first time you sign in, Microsoft asks you to accept the permissions `Mail.Read`, `User.Read` (and `Mail.Read.Shared` for another mailbox).

If you see **"Need admin approval"**, your organization blocks user consent. An administrator has two options:

- **Option A, the quickest:** the administrator signs in once with the tool. On the consent screen, they tick **Consent on behalf of your organization**, then click **Accept**.
- **Option B, through the portal:**
  1. Go to **https://entra.microsoft.com**.
  2. Open **Entra ID → Enterprise apps → All applications**.
  3. Search for **Microsoft Graph Command Line Tools** and open it.
  4. Open **Security → Permissions**, then click **Grant admin consent for (your organization)**.

If you prefer your own application to Microsoft's public one, see [section 6](#6-optional-use-your-own-app-for-browser-sign-in).

---

## 3. Give yourself access to another mailbox

This is only for the Browser or Device code methods. Application mode does not need it.

1. Go to the **Exchange admin center**: **https://admin.exchange.microsoft.com**.
2. Open **Recipients → Mailboxes** and click the mailbox you want to extract.
3. In the panel that opens, choose the **Delegation** tab.
4. Under **Read and manage (Full Access)**, click **Edit → Add members**, select your account, and save.
5. Wait up to one hour for the permission to apply.
6. In the tool, enter that mailbox address in **Mailbox to extract**, then click **Sign in**.

PowerShell equivalent (Exchange Online module):

```powershell
Connect-ExchangeOnline
Add-MailboxPermission -Identity mailbox@example.com -User you@example.com -AccessRights FullAccess -AutoMapping $false
```

---

## 4. Create the app registration (application mode)

### 4.1 Register the application

1. Go to **https://entra.microsoft.com**. If you manage several tenants, check the tenant name at the top right: use the **Settings** (gear) icon to switch if needed.
2. In the left menu, open **Entra ID → App registrations**.
3. Click **+ New registration** and fill in the form:
   - **Name**: for example `Office 365 Extract`.
   - **Supported account types**: *Accounts in this organizational directory only (Single tenant)*.
   - **Redirect URI**: leave empty.
4. Click **Register**.
5. On the **Overview** page that opens, copy two values:
   - **Application (client) ID**, which goes into the tool's *Application (client) ID* field;
   - **Directory (tenant) ID**, which goes into the tool's *Tenant ID* field.

### 4.2 Add the API permissions

1. In the application's left menu, open **API permissions**.
2. A delegated permission `User.Read` is already listed. You can leave it.
3. Click **+ Add a permission → Microsoft Graph → Application permissions**. Make sure you pick *Application*, not *Delegated*.
4. In the **Select permissions** search box, type each name below, tick it, and repeat for the next one:

   | Permission | Why the tool needs it |
   |---|---|
   | `Mail.Read` | read messages (extraction, target check) |
   | `User.Read.All` | find mailboxes by address |
   | `MailboxFolder.ReadWrite.All` | read folder trees, including the archive, and create folders in the target |
   | `MailboxItem.Read.All` | list the items of a folder |
   | `MailboxItem.ImportExport.All` | full-fidelity export and import (copy, backup, restore) |

5. Click **Add permissions**.
6. Back on the list, click **Grant admin consent for (your organization)** and confirm with **Yes**.
7. Check the **Status** column: all five lines must show a green tick and **Granted for (your organization)**.

If you only need to extract messages as `.eml` (no archive, no copy, no backup), `Mail.Read` and `User.Read.All` are enough.

### 4.3 Create a client secret

1. In the application's left menu, open **Certificates & secrets**.
2. On the **Client secrets** tab, click **+ New client secret**.
3. Enter a description, for example `extraction`, and choose an expiry. A short one, such as 90 days, is safer.
4. Click **Add**.
5. Copy the **Value** column **immediately**: it is shown only once. Do not copy the *Secret ID*, which is not used.

### 4.4 Enter the values in the tool

In **tab 1**:

| Field | Value |
|---|---|
| Authentication method | Application + client secret |
| Tenant ID | Directory (tenant) ID from 4.1 |
| Application (client) ID | Application (client) ID from 4.1 |
| Client secret | secret **Value** from 4.3 |
| Mailbox to extract | address of the source mailbox (mandatory in this mode) |

Click **Sign in**, then **Scan folders**. If the folders appear, the setup is complete.

After changing permissions or granting consent, always click **Sign in** again: a token issued earlier does not contain the new permissions. Changes can take 5 to 10 minutes to propagate.

---

## 5. Enable the online archive of a target mailbox

This is only needed to copy or restore **into** an online archive (*Target = ONLINE ARCHIVE*). The target mailbox needs a licence that includes archiving, for example Exchange Online Plan 2 or Exchange Online Archiving.

1. Go to **https://admin.exchange.microsoft.com → Recipients → Mailboxes**.
2. Click the target mailbox, open the **Others** tab, then **Manage mailbox archive**.
3. Set **Mailbox archive** to **Enabled** and save.

PowerShell equivalent:

```powershell
Connect-ExchangeOnline
Enable-Mailbox -Identity target@example.com -Archive
# optional: auto-expanding archive
Enable-Mailbox -Identity target@example.com -AutoExpandingArchive
```

Note: an unlicensed **shared mailbox** is limited to 50 GB, and cannot have an archive.

---

## 6. Optional: use your own app for browser sign-in

Some organizations prefer not to use Microsoft's public *Microsoft Graph Command Line Tools* application. In that case:

1. Create an app registration as in 4.1.
2. Under **Authentication**, click **+ Add a platform → Mobile and desktop applications**, tick or enter `http://localhost`, and save.
3. Still under **Authentication**, set **Allow public client flows** to **Yes**. This is needed for the Device code method.
4. Under **API permissions → + Add a permission → Microsoft Graph → Delegated permissions**, add `Mail.Read`, `Mail.Read.Shared` and `User.Read`, then grant admin consent.
5. In the tool, enter this application's ID in **Application (client) ID**. You can use your tenant ID or keep `organizations` in **Tenant ID**.

---

## 7. Restrict the application to specific mailboxes (optional)

Application permissions apply to **every mailbox** of the tenant. To limit what the application can reach, Exchange Online offers *RBAC for Applications*: see Microsoft's documentation, "Role Based Access Control for Applications in Exchange Online". Check that the roles you need are supported before removing the tenant-wide permissions.

---

## 8. When the job is done

- In **Certificates & secrets**, delete the client secret.
- If the application is no longer needed, open **App registrations**, select it, and click **Delete**.
- To revoke a browser sign-in consent, open **Entra ID → Enterprise apps**, select the application, then **Security → Permissions** (or delete the enterprise application).

---

## 9. Common errors and where to fix them

| Error shown in the tool | Where to fix it |
|---|---|
| `Need admin approval` (in the browser) | [Section 2](#2-browser-sign-in-user-consent): admin consent for the public app |
| `AADSTS7000215: Invalid client secret` | You copied the *Secret ID* instead of the *Value*, or the secret expired. Create a new one (4.3). |
| `AADSTS700016: Application ... was not found in the directory` | Wrong tenant ID or application ID: copy both again from the app's **Overview** page. |
| `HTTP 403 ErrorAccessDenied` | A permission is missing or not granted. Open **API permissions** and check all five lines show "Granted", then **Sign in** again. |
| `Authorization_RequestDenied` | `User.Read.All` is missing or not granted. |
| `HTTP 403` on another user's mailbox with the Browser method | Full Access is missing ([section 3](#3-give-yourself-access-to-another-mailbox)). |
| `no online archive found` | The archive is not enabled for that mailbox ([section 5](#5-enable-the-online-archive-of-a-target-mailbox)). |
| `HTTP 429 ApplicationThrottled — MailboxConcurrency` | Not a setup issue: another process uses the same app on the same mailbox. The tool retries automatically. |
