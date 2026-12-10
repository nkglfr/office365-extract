//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

const appTitle = "Office 365 Extract — Microsoft Graph"

// version is set at build time: -ldflags "-X main.version=0.1.0"
var version = "dev"

// ---------- Folder table model ----------

type folderRow struct {
	f       *MailFolder
	checked bool
}

type FolderModel struct {
	walk.TableModelBase
	rows []*folderRow
	stat func(id string) *FolderStat
}

func (m *FolderModel) RowCount() int      { return len(m.rows) }
func (m *FolderModel) Checked(i int) bool { return m.rows[i].checked }
func (m *FolderModel) SetChecked(i int, c bool) error {
	m.rows[i].checked = c
	return nil
}
func (m *FolderModel) Value(row, col int) interface{} {
	r := m.rows[row]
	var st *FolderStat
	if m.stat != nil {
		st = m.stat(r.f.ID)
	}
	switch col {
	case 0:
		p := r.f.Path
		if r.f.IsHidden {
			p += "  (hidden)"
		}
		return p
	case 1:
		return r.f.TotalItemCount
	case 2:
		if r.f.SizeByte > 0 {
			return fmt.Sprintf("%.1f", float64(r.f.SizeByte)/1e6)
		}
		return ""
	case 3:
		if st != nil {
			return fmt.Sprintf("%d / %d", st.Done.Load(), st.Listed.Load())
		}
	case 4:
		if st != nil && st.Errors.Load() > 0 {
			return st.Errors.Load()
		}
	case 5:
		if st != nil && st.Anomalies.Load() > 0 {
			return st.Anomalies.Load()
		}
	}
	return ""
}

// ---------- Persisted configuration ----------

type Config struct {
	AuthMode   int
	Tenant     string
	ClientID   string
	SecretEnc  string
	Mailbox    string
	OutDir     string
	Workers    int
	Tolerance  int
	Hidden     bool
	Recover    bool
	S3On       bool
	S3Endpoint string
	S3Region   string
	S3Bucket   string
	S3Prefix   string
	S3Access   string
	S3SecEnc   string
	S3Path     bool
	S3Only     bool
	Target     string
	UnderRoot  bool
	SrcArchive bool
	SaveFTS    bool
	TgtArchive bool
}

func configPath() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = "."
	}
	return filepath.Join(d, "Office365Extract", "config.json")
}

// ---------- Application ----------

type App struct {
	mw                                         *walk.MainWindow
	authMode                                   *walk.ComboBox
	tenant, clientID, secret, mailbox          *walk.LineEdit
	outDir                                     *walk.LineEdit
	workers, tolerance                         *walk.NumberEdit
	hidden, recover                            *walk.CheckBox
	s3On, s3Path, s3Only                       *walk.CheckBox
	s3Endpoint, s3Region, s3Bucket, s3Prefix   *walk.LineEdit
	s3Access, s3Secret                         *walk.LineEdit
	target                                     *walk.LineEdit
	underRoot, srcArchive, saveFTS, tgtArchive *walk.CheckBox
	status, progressLbl                        *walk.Label
	progress                                   *walk.ProgressBar
	table                                      *walk.TableView
	logView                                    *walk.TextEdit
	btns                                       []*walk.PushButton
	btnStop                                    *walk.PushButton

	model   *FolderModel
	auth    *Auth
	g       *Graph
	who     string
	root    string
	folders []*MailFolder

	tableArchive bool // the table shows the online archive (not the primary mailbox)
	running      atomic.Bool
	cancel       context.CancelFunc
	logMu        sync.Mutex
	logFile      *os.File
}

func main() {
	a := &App{model: &FolderModel{}}
	cfg := a.loadConfig()
	var btnConnect, btnScan, btnExtract, btnVerify, btnMigrate, btnCheck, btnOpen, btnS3Test, btnRestore *walk.PushButton

	lbl := func(t string) Widget { return Label{Text: t} }
	err := MainWindow{
		AssignTo: &a.mw,
		Title:    appTitle + " — v" + version,
		MinSize:  Size{Width: 980, Height: 720},
		Size:     Size{Width: 1180, Height: 860},
		Layout:   VBox{},
		Children: []Widget{
			TabWidget{
				Pages: []TabPage{
					{
						Title:  "1. Connection & extraction",
						Layout: Grid{Columns: 4},
						Children: []Widget{
							lbl("Authentication method:"),
							ComboBox{AssignTo: &a.authMode, Model: []string{
								"Browser (user account, recommended)",
								"Device code (user account)",
								"Application + client secret (admin, any mailbox)",
							}, CurrentIndex: cfg.AuthMode},
							lbl("Tenant ID:"),
							LineEdit{AssignTo: &a.tenant, Text: cfg.Tenant, ToolTipText: "\"organizations\" in user mode; tenant ID or domain in application mode"},
							lbl("Application (client) ID:"),
							LineEdit{AssignTo: &a.clientID, Text: cfg.ClientID, ToolTipText: "Keep the default (Microsoft Graph Command Line Tools) or enter your own App ID"},
							lbl("Client secret (application mode):"),
							LineEdit{AssignTo: &a.secret, PasswordMode: true, Text: unprotect(cfg.SecretEnc)},
							lbl("Mailbox to extract (empty = mine):"),
							LineEdit{AssignTo: &a.mailbox, Text: cfg.Mailbox, ToolTipText: "Source mailbox address. Required in application mode."},
							PushButton{AssignTo: &btnConnect, Text: "Sign in", OnClicked: a.onConnect},
							Label{AssignTo: &a.status, Text: "Not connected", ColumnSpan: 1},

							lbl("Local output folder:"),
							LineEdit{AssignTo: &a.outDir, Text: cfg.OutDir, ColumnSpan: 2},
							PushButton{Text: "Browse…", OnClicked: a.onBrowse},
							lbl("Parallel downloads:"),
							NumberEdit{AssignTo: &a.workers, Value: float64(cfg.Workers), MinValue: 1, MaxValue: 8, Decimals: 0, ToolTipText: "Exchange allows 4 concurrent requests per mailbox: 4 is the optimal value"},
							lbl("Date gap tolerance (hours):"),
							NumberEdit{AssignTo: &a.tolerance, Value: float64(cfg.Tolerance), MinValue: 1, MaxValue: 720, Decimals: 0},
							CheckBox{AssignTo: &a.hidden, Text: "Include hidden folders", Checked: cfg.Hidden, ColumnSpan: 2},
							CheckBox{AssignTo: &a.recover, Text: "Include Recoverable Items (deleted)", Checked: cfg.Recover, ColumnSpan: 2},
						},
					},
					{
						Title:  "2. S3 storage",
						Layout: Grid{Columns: 4},
						Children: []Widget{
							CheckBox{AssignTo: &a.s3On, Text: "Upload each .eml to S3-compatible object storage", Checked: cfg.S3On, ColumnSpan: 2},
							CheckBox{AssignTo: &a.s3Only, Text: "Do not keep the local copy after a verified upload", Checked: cfg.S3Only, ColumnSpan: 2},
							lbl("Endpoint:"),
							LineEdit{AssignTo: &a.s3Endpoint, Text: cfg.S3Endpoint, ToolTipText: "e.g. https://s3.eu-west-1.amazonaws.com or your provider's S3 endpoint"},
							lbl("Region:"),
							LineEdit{AssignTo: &a.s3Region, Text: cfg.S3Region, ToolTipText: "e.g. eu-west-1 (as given by your provider)"},
							lbl("Bucket:"),
							LineEdit{AssignTo: &a.s3Bucket, Text: cfg.S3Bucket},
							lbl("Prefix (folder):"),
							LineEdit{AssignTo: &a.s3Prefix, Text: cfg.S3Prefix, ToolTipText: "e.g. mail-archives/john — empty = bucket root"},
							lbl("Access key:"),
							LineEdit{AssignTo: &a.s3Access, Text: cfg.S3Access},
							lbl("Secret key:"),
							LineEdit{AssignTo: &a.s3Secret, PasswordMode: true, Text: unprotect(cfg.S3SecEnc)},
							CheckBox{AssignTo: &a.s3Path, Text: "Path-style addressing (required by most non-AWS providers)", Checked: cfg.S3Path, ColumnSpan: 2},
							PushButton{AssignTo: &btnS3Test, Text: "Test S3 connection", OnClicked: a.onS3Test},
							HSpacer{},
							Label{Text: "The .eml files are also kept in the local output folder (unless the option above is set). Secrets are encrypted by Windows (DPAPI).", ColumnSpan: 4},
						},
					},
					{
						Title:  "3. Copy / backup / restore",
						Layout: Grid{Columns: 4},
						Children: []Widget{
							CheckBox{AssignTo: &a.srcArchive, Text: "Source = ONLINE ARCHIVE (In-Place Archive) of the source mailbox — Graph beta API", Checked: cfg.SrcArchive, ColumnSpan: 4},
							lbl("Target mailbox (e.g. shared mailbox):"),
							LineEdit{AssignTo: &a.target, Text: cfg.Target, ColumnSpan: 3, ToolTipText: "Leave empty for a backup only (.fts)"},
							CheckBox{AssignTo: &a.tgtArchive, Text: "Target = ONLINE ARCHIVE of the target mailbox (enable it first: Enable-Mailbox -Archive)", Checked: cfg.TgtArchive, ColumnSpan: 4},
							CheckBox{AssignTo: &a.saveFTS, Text: "Full-fidelity backup: keep each exported item (.fts) locally (and on S3 if enabled) — target optional", Checked: cfg.SaveFTS, ColumnSpan: 4},
							CheckBox{AssignTo: &a.underRoot, Text: "Put everything under an \"Import - <source mailbox>\" folder (otherwise merge into existing folders)", Checked: cfg.UnderRoot, ColumnSpan: 4},
							Label{ColumnSpan: 4, Text: "Online archive: supported only by the Graph preview (beta) API — test on a small volume first.\r\n" +
								"Full-fidelity copy (Graph mailbox import/export API): dates, read/unread state, flags and attachments are preserved.\r\n" +
								"Requires \"Application + client secret\" mode with the permissions listed in the user guide.\r\n" +
								"Note: an unlicensed shared mailbox is limited to 50 GB — plan an Exchange Online Plan 2 licence or an online archive."},
						},
					},
				},
			},
			Composite{
				Layout: HBox{MarginsZero: true},
				Children: []Widget{
					PushButton{AssignTo: &btnScan, Text: "Scan folders", OnClicked: a.onScan},
					PushButton{AssignTo: &btnExtract, Text: "Extract (.eml)", OnClicked: a.onExtract},
					PushButton{AssignTo: &btnVerify, Text: "Verify / report", OnClicked: a.onVerify},
					PushButton{AssignTo: &btnMigrate, Text: "Copy / back up", OnClicked: a.onMigrate},
					PushButton{AssignTo: &btnCheck, Text: "Check target", OnClicked: a.onCheckTarget},
					PushButton{AssignTo: &btnRestore, Text: "Restore .fts → target", OnClicked: a.onRestore},
					PushButton{AssignTo: &a.btnStop, Text: "Stop", Enabled: false, OnClicked: a.onStop},
					HSpacer{},
					PushButton{Text: "Select all", OnClicked: func() { a.checkAll(true) }},
					PushButton{Text: "Select none", OnClicked: func() { a.checkAll(false) }},
					PushButton{AssignTo: &btnOpen, Text: "Open folder", OnClicked: a.onOpen},
				},
			},
			Composite{
				Layout: HBox{MarginsZero: true},
				Children: []Widget{
					ProgressBar{AssignTo: &a.progress, MinValue: 0, MaxValue: 1000, StretchFactor: 2},
					Label{AssignTo: &a.progressLbl, Text: "", StretchFactor: 3},
				},
			},
			VSplitter{
				StretchFactor: 1,
				Children: []Widget{
					TableView{
						AssignTo:         &a.table,
						CheckBoxes:       true,
						AlternatingRowBG: true,
						Columns: []TableViewColumn{
							{Title: "Folder", Width: 480},
							{Title: "Items", Width: 80, Alignment: AlignFar},
							{Title: "Size (MB)", Width: 90, Alignment: AlignFar},
							{Title: "Done / listed", Width: 120, Alignment: AlignFar},
							{Title: "Errors", Width: 70, Alignment: AlignFar},
							{Title: "Date anomalies", Width: 110, Alignment: AlignFar},
						},
					},
					TextEdit{AssignTo: &a.logView, ReadOnly: true, VScroll: true, Font: Font{Family: "Consolas", PointSize: 9}},
				},
			},
		},
	}.Create()
	if err != nil {
		walk.MsgBox(nil, appTitle, "Initialisation error: "+err.Error(), walk.MsgBoxIconError)
		return
	}
	a.btns = []*walk.PushButton{btnConnect, btnScan, btnExtract, btnVerify, btnMigrate, btnCheck, btnS3Test, btnRestore}
	a.table.SetModel(a.model)
	a.mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if a.running.Load() {
			if walk.MsgBox(a.mw, appTitle, "An operation is running. Quit anyway? (it can be resumed later)", walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
				*canceled = true
				return
			}
			a.onStop()
		}
		a.saveConfig()
	})
	a.logf("Ready. 1) Sign in  2) Scan folders  3) Extract  4) Verify / report  — then optionally Copy and Check target.")
	a.mw.Run()
}

func (a *App) loadConfig() Config {
	c := Config{Tenant: "organizations", ClientID: defaultClientID, Workers: 4, Tolerance: 24, Hidden: true,
		S3Path: true, UnderRoot: true}
	if home, err := os.UserHomeDir(); err == nil {
		c.OutDir = filepath.Join(home, "Documents", "Office 365 Extract")
	}
	if b, err := os.ReadFile(configPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Workers < 1 {
		c.Workers = 4
	}
	if c.Tolerance < 1 {
		c.Tolerance = 24
	}
	return c
}

func (a *App) saveConfig() {
	c := Config{
		AuthMode: a.authMode.CurrentIndex(), Tenant: a.tenant.Text(), ClientID: a.clientID.Text(), SecretEnc: protect(a.secret.Text()),
		Mailbox: a.mailbox.Text(), OutDir: a.outDir.Text(), Workers: int(a.workers.Value()), Tolerance: int(a.tolerance.Value()),
		Hidden: a.hidden.Checked(), Recover: a.recover.Checked(),
		S3On: a.s3On.Checked(), S3Endpoint: a.s3Endpoint.Text(), S3Region: a.s3Region.Text(), S3Bucket: a.s3Bucket.Text(),
		S3Prefix: a.s3Prefix.Text(), S3Access: a.s3Access.Text(), S3SecEnc: protect(a.s3Secret.Text()), S3Path: a.s3Path.Checked(),
		S3Only: a.s3Only.Checked(), Target: a.target.Text(), UnderRoot: a.underRoot.Checked(),
		SrcArchive: a.srcArchive.Checked(), SaveFTS: a.saveFTS.Checked(), TgtArchive: a.tgtArchive.Checked(),
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	_ = os.MkdirAll(filepath.Dir(configPath()), 0o700)
	_ = os.WriteFile(configPath(), b, 0o600)
}

// ---------- Log ----------

func (a *App) logf(format string, args ...any) {
	line := time.Now().Format("15:04:05") + "  " + fmt.Sprintf(format, args...)
	a.logMu.Lock()
	if a.logFile != nil {
		a.logFile.WriteString(time.Now().Format("2006-01-02 ") + line + "\r\n")
	}
	a.logMu.Unlock()
	a.mw.Synchronize(func() {
		if len(a.logView.Text()) > 400000 {
			t := a.logView.Text()
			a.logView.SetText(t[len(t)-200000:])
		}
		a.logView.AppendText(line + "\r\n")
	})
}

func (a *App) openLogFile() {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	if a.logFile != nil {
		a.logFile.Close()
		a.logFile = nil
	}
	if a.root == "" {
		return
	}
	_ = os.MkdirAll(metaDir(a.root), 0o755)
	a.logFile, _ = os.OpenFile(filepath.Join(metaDir(a.root), "run.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

func (a *App) msg(text string, icon walk.MsgBoxStyle) {
	a.mw.Synchronize(func() { walk.MsgBox(a.mw, appTitle, text, icon) })
}

// ---------- Long-running tasks ----------

func (a *App) setBusy(b bool) {
	for _, x := range a.btns {
		x.SetEnabled(!b)
	}
	a.btnStop.SetEnabled(b)
}

// run starts a background task with progress tracking.
func (a *App) run(name string, progress func() (done, total, bytes, errs int64, extra string), task func(ctx context.Context) error) {
	if !a.running.CompareAndSwap(false, true) {
		return
	}
	a.saveConfig()
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.setBusy(true)
	start := time.Now()
	stopTick := make(chan struct{})
	update := func() {
		if progress == nil {
			return
		}
		done, total, bytes, errs, extra := progress()
		el := time.Since(start)
		rate := float64(bytes) / el.Seconds() / 1e6
		eta := ""
		if done > 0 && total > done {
			rem := time.Duration(float64(el) / float64(done) * float64(total-done))
			eta = " — remaining ≈ " + rem.Round(time.Minute).String()
		}
		pct := 0
		if total > 0 {
			pct = int(done * 1000 / total)
			if pct > 1000 {
				pct = 1000
			}
		}
		txt := fmt.Sprintf("%s: %d / %d — %.2f GB — %.1f MB/s — errors: %d%s%s", name, done, total, float64(bytes)/1e9, rate, errs, extra, eta)
		a.mw.Synchronize(func() {
			a.progress.SetValue(pct)
			a.progressLbl.SetText(txt)
			if n := a.model.RowCount(); n > 0 {
				a.model.PublishRowsChanged(0, n-1)
			}
		})
	}
	go func() {
		t := time.NewTicker(800 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopTick:
				return
			case <-t.C:
				update()
			}
		}
	}()
	go func() {
		err := task(ctx)
		close(stopTick)
		update()
		a.running.Store(false)
		a.mw.Synchronize(func() { a.setBusy(false) })
		switch {
		case errors.Is(err, context.Canceled):
			a.logf("%s interrupted. Run it again to resume where it stopped.", name)
		case err != nil:
			a.logf("%s: ERROR — %v", name, err)
			a.msg(name+" : "+err.Error(), walk.MsgBoxIconError)
		default:
			a.logf("%s finished in %s.", name, time.Since(start).Round(time.Second))
		}
	}()
}

func (a *App) onStop() {
	if a.cancel != nil {
		a.logf("Stop requested…")
		a.cancel()
	}
}

// ---------- Actions ----------

func (a *App) onBrowse() {
	dlg := &walk.FileDialog{Title: "Output folder", FilePath: a.outDir.Text()}
	if ok, _ := dlg.ShowBrowseFolder(a.mw); ok {
		a.outDir.SetText(dlg.FilePath)
	}
}

func (a *App) onOpen() {
	p := a.root
	if p == "" {
		p = a.outDir.Text()
	}
	if p != "" {
		_ = os.MkdirAll(p, 0o755)
		openInExplorer(p)
	}
}

func (a *App) s3cfg() *S3 {
	if !a.s3On.Checked() {
		return nil
	}
	return &S3{Endpoint: a.s3Endpoint.Text(), Region: strings.TrimSpace(a.s3Region.Text()), Bucket: strings.TrimSpace(a.s3Bucket.Text()),
		Prefix: strings.TrimSpace(a.s3Prefix.Text()), AccessKey: strings.TrimSpace(a.s3Access.Text()), SecretKey: strings.TrimSpace(a.s3Secret.Text()),
		PathStyle: a.s3Path.Checked()}
}

func (a *App) onS3Test() {
	s := &S3{Endpoint: a.s3Endpoint.Text(), Region: strings.TrimSpace(a.s3Region.Text()), Bucket: strings.TrimSpace(a.s3Bucket.Text()),
		Prefix: strings.TrimSpace(a.s3Prefix.Text()), AccessKey: strings.TrimSpace(a.s3Access.Text()), SecretKey: strings.TrimSpace(a.s3Secret.Text()),
		PathStyle: a.s3Path.Checked()}
	if !s.Enabled() || s.SecretKey == "" || s.Region == "" {
		walk.MsgBox(a.mw, appTitle, "Please fill in endpoint, region, bucket, access key and secret key.", walk.MsgBoxIconWarning)
		return
	}
	a.run("S3 test", nil, func(ctx context.Context) error {
		if err := s.Test(ctx); err != nil {
			return err
		}
		a.logf("S3 connection OK: test object written to %s/%s", s.Bucket, s.Key("_extraction/connection-test.txt"))
		a.msg("S3 connection successful.", walk.MsgBoxIconInformation)
		return nil
	})
}

func (a *App) onConnect() {
	mode := a.authMode.CurrentIndex()
	mbx := strings.TrimSpace(a.mailbox.Text())
	if mode == AuthAppSecret && mbx == "" {
		walk.MsgBox(a.mw, appTitle, "In application mode, enter the address of the mailbox to extract.", walk.MsgBoxIconWarning)
		return
	}
	auth := &Auth{Mode: mode, Tenant: a.tenant.Text(), ClientID: strings.TrimSpace(a.clientID.Text()), Secret: a.secret.Text(),
		Shared: mbx != "", Logf: a.logf}
	auth.OnDeviceCode = func(message, code, uri string) {
		a.logf("%s", message)
		a.msg(fmt.Sprintf("Open %s and enter the code:\r\n\r\n%s\r\n\r\n(the code is also shown in the log)", uri, code), walk.MsgBoxIconInformation)
	}
	outDir := a.outDir.Text()
	a.run("Sign-in", nil, func(ctx context.Context) error {
		if err := auth.Login(ctx); err != nil {
			return err
		}
		g := NewGraph(auth, mbx)
		g.Logf = a.logf
		who, err := g.Me(ctx)
		if err != nil {
			return fmt.Errorf("signed in, but the mailbox cannot be read: %w", err)
		}
		a.auth, a.g, a.who = auth, g, who
		label := mbx
		if label == "" {
			if i := strings.Index(who, "<"); i >= 0 {
				label = strings.Trim(who[i:], "<>")
			}
		}
		if outDir != "" {
			if abs, err := filepath.Abs(outDir); err == nil {
				outDir = abs
			}
			a.root = filepath.Join(outDir, sanitizeName(label, 100))
			a.openLogFile()
		}
		a.logf("Signed in: %s — working folder: %s", who, a.root)
		a.mw.Synchronize(func() { a.status.SetText("Signed in: " + who) })
		return nil
	})
}

func (a *App) needConn() bool {
	if a.g == nil {
		walk.MsgBox(a.mw, appTitle, "Please sign in first.", walk.MsgBoxIconWarning)
		return false
	}
	if a.root == "" {
		walk.MsgBox(a.mw, appTitle, "Choose an output folder, then sign in again.", walk.MsgBoxIconWarning)
		return false
	}
	return true
}

func (a *App) onScan() {
	if !a.needConn() {
		return
	}
	hidden, rec := a.hidden.Checked(), a.recover.Checked()
	if a.srcArchive.Checked() {
		a.scanArchive(hidden)
		return
	}
	a.run("Scan", nil, func(ctx context.Context) error {
		fs, err := a.g.ListFolders(ctx, hidden, rec)
		if err != nil {
			return err
		}
		var total int64
		var size int64
		rows := make([]*folderRow, len(fs))
		for i, f := range fs {
			rows[i] = &folderRow{f: f, checked: true}
			total += int64(f.TotalItemCount)
			size += f.SizeByte
		}
		a.folders = fs
		a.mw.Synchronize(func() {
			a.tableArchive = false
			a.model.rows = rows
			a.model.stat = nil
			a.model.PublishRowsReset()
		})
		sz := ""
		if size > 0 {
			sz = fmt.Sprintf(", %.2f GB (Exchange size)", float64(size)/1e9)
		}
		a.logf("%d folders, %d items in total%s.", len(fs), total, sz)
		if m, _ := LoadManifest(a.root); len(m) > 0 {
			a.logf("A previous extraction exists (%d messages): \"Extract\" will resume without downloading again.", len(m))
		}
		return nil
	})
}

func (a *App) selected() []*MailFolder {
	var out []*MailFolder
	for _, r := range a.model.rows {
		if r.checked {
			out = append(out, r.f)
		}
	}
	return out
}

func (a *App) checkAll(v bool) {
	for _, r := range a.model.rows {
		r.checked = v
	}
	a.model.PublishRowsReset()
}

func (a *App) onExtract() {
	if !a.needConn() {
		return
	}
	if a.tableArchive {
		walk.MsgBox(a.mw, appTitle, "The table shows the online archive, which cannot be extracted as .eml.\r\n\r\n"+
			"To back it up: tab 3 → \"Full-fidelity backup (.fts)\" → \"Copy / back up\".\r\n"+
			"To extract the primary mailbox as .eml: untick \"Source = ONLINE ARCHIVE\" and run \"Scan folders\" again.", walk.MsgBoxIconInformation)
		return
	}
	sel := a.selected()
	if len(sel) == 0 {
		walk.MsgBox(a.mw, appTitle, "Run \"Scan folders\" and tick at least one folder.", walk.MsgBoxIconWarning)
		return
	}
	s3 := a.s3cfg()
	if s3 != nil && (!s3.Enabled() || s3.SecretKey == "" || s3.Region == "") {
		walk.MsgBox(a.mw, appTitle, "Incomplete S3 settings (tab 2).", walk.MsgBoxIconWarning)
		return
	}
	x := &Extractor{G: a.g, Root: a.root, Workers: int(a.workers.Value()), Tolerance: time.Duration(a.tolerance.Value()) * time.Hour,
		Logf: a.logf, S3: s3, S3Only: s3 != nil && a.s3Only.Checked()}
	a.model.stat = x.Stat
	all := a.folders
	a.run("Extraction", func() (int64, int64, int64, int64, string) {
		return x.Done.Load(), x.Expected.Load(), x.Bytes.Load(), x.Errors.Load(),
			fmt.Sprintf(" — already present: %d — anomalies: %d — throttling: %d", x.Skipped.Load(), x.Anomalies.Load(), a.g.Throttled.Load())
	}, func(ctx context.Context) error {
		if s3 != nil {
			a.logf("S3 upload enabled: %s / %s", s3.Bucket, s3.Key(""))
		}
		err := x.Run(ctx, all, sel)
		if err == nil {
			a.logf("Extraction: %d messages processed (%d already present), %d errors, %d with date anomalies. Run \"Verify / report\".",
				x.Done.Load(), x.Skipped.Load(), x.Errors.Load(), x.Anomalies.Load())
		}
		return err
	})
}

func (a *App) onVerify() {
	if a.root == "" {
		walk.MsgBox(a.mw, appTitle, "Please sign in (to set the working folder).", walk.MsgBoxIconWarning)
		return
	}
	tol := time.Duration(a.tolerance.Value()) * time.Hour
	s3 := a.s3cfg()
	a.run("Verification", nil, func(ctx context.Context) error {
		r, err := Verify(a.root, tol, a.logf)
		if err != nil {
			return err
		}
		a.logf("Verification: %d messages, %d missing files, %d with anomalies, %d duplicate Message-IDs.", r.Total, r.Missing, r.WithAnomalies, r.Duplicates)
		for _, b := range r.ImportBatches {
			a.logf("Probable import batch — %s", b)
		}
		a.logf("Reports: %s (summary.html, folders.csv, years.csv, anomalies.csv)", r.ReportDir)
		if s3 != nil && s3.Enabled() {
			UploadMeta(ctx, s3, a.root, a.logf)
		}
		openBrowser(r.HTML)
		return nil
	})
}

func (a *App) migrator() (*Migrator, bool) {
	if !a.needConn() {
		return nil, false
	}
	if a.auth.Mode != AuthAppSecret {
		walk.MsgBox(a.mw, appTitle, "Copying to another mailbox requires \"Application + client secret\" mode "+
			"(see the permissions in the user guide). Sign in again in that mode.", walk.MsgBoxIconWarning)
		return nil, false
	}
	tgt := strings.TrimSpace(a.target.Text())
	src := strings.TrimSpace(a.mailbox.Text())
	arch := a.srcArchive.Checked()
	if tgt == "" && !a.saveFTS.Checked() {
		walk.MsgBox(a.mw, appTitle, "Enter a target mailbox, or tick \"Full-fidelity backup\" for a backup only (tab 3).", walk.MsgBoxIconWarning)
		return nil, false
	}
	if tgt != "" && strings.EqualFold(tgt, src) && arch == a.tgtArchive.Checked() {
		walk.MsgBox(a.mw, appTitle, "The target mailbox must differ from the source mailbox.", walk.MsgBoxIconWarning)
		return nil, false
	}
	m := &Migrator{G: a.g, Source: src, Target: tgt, Root: a.root, Workers: int(a.workers.Value()), Hidden: a.hidden.Checked(), Logf: a.logf,
		SourceArchive: arch, SaveFTS: a.saveFTS.Checked(), S3: a.s3cfg(), S3Only: a.s3On.Checked() && a.s3Only.Checked(),
		TargetArchive: tgt != "" && a.tgtArchive.Checked()}
	if a.underRoot.Checked() {
		m.UnderRoot = "Import - " + sanitizeName(src, 80)
		if arch {
			m.UnderRoot = "Import archive - " + sanitizeName(src, 70)
		}
	}
	if len(a.model.rows) > 0 && a.tableArchive == arch { // the table selection matches the source
		m.Paths = map[string]bool{}
		m.Paths = map[string]bool{}
		for _, f := range a.selected() {
			m.Paths[f.Path] = true
		}
	}
	return m, true
}

func (a *App) onMigrate() {
	m, ok := a.migrator()
	if !ok {
		return
	}
	what := "the selected folders of " + m.Source
	if m.SourceArchive {
		what = "the WHOLE online archive of " + m.Source
	}
	dest := "to " + m.Target
	if m.Target == "" {
		dest = "as a full-fidelity backup (.fts) only"
	} else if m.SaveFTS {
		dest += " + full-fidelity backup (.fts)"
	}
	if walk.MsgBox(a.mw, appTitle, fmt.Sprintf("Copy %s %s?\r\n\r\nItems already processed (resume log) will not be duplicated.", what, dest),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	a.run("Copy", func() (int64, int64, int64, int64, string) {
		return m.Done.Load(), m.Expected.Load(), m.Bytes.Load(), m.Errors.Load(), fmt.Sprintf(" — already copied: %d", m.Skipped.Load())
	}, func(ctx context.Context) error {
		err := m.Run(ctx)
		if err == nil {
			a.logf("Copy: %d items copied (%d already present), %d errors. Run \"Check target\".", m.Done.Load()-m.Skipped.Load(), m.Skipped.Load(), m.Errors.Load())
		}
		return err
	})
}

func (a *App) onCheckTarget() {
	m, ok := a.migrator()
	if !ok {
		return
	}
	if m.SourceArchive || m.Target == "" {
		walk.MsgBox(a.mw, appTitle, "This check compares the target with the .eml extraction of the primary mailbox.\r\n\r\n"+
			"For the archive: once copied into the target mailbox, enter that mailbox address in \"Mailbox to extract\", "+
			"sign in again, then run Scan → Extract → Verify: you will get the .eml files and the date consistency report.", walk.MsgBoxIconInformation)
		return
	}
	tol := time.Duration(a.tolerance.Value()) * time.Hour
	a.run("Target check", nil, func(ctx context.Context) error {
		s, err := m.CheckTarget(ctx, tol)
		if err != nil {
			return err
		}
		a.logf("%s", s)
		a.msg(s, walk.MsgBoxIconInformation)
		return nil
	})
}

func (a *App) onRestore() {
	if !a.needConn() {
		return
	}
	if a.auth.Mode != AuthAppSecret {
		walk.MsgBox(a.mw, appTitle, "Restoring requires \"Application + client secret\" mode.", walk.MsgBoxIconWarning)
		return
	}
	tgt := strings.TrimSpace(a.target.Text())
	if tgt == "" {
		walk.MsgBox(a.mw, appTitle, "Enter in tab 3 the mailbox to restore into.", walk.MsgBoxIconWarning)
		return
	}
	// Choose the backup folder: allows restoring into ANOTHER tenant
	// (the backup was made under the original mailbox name).
	dlg := &walk.FileDialog{Title: "Backup folder to restore (the one containing \"_extraction\")", FilePath: a.root}
	if ok, _ := dlg.ShowBrowseFolder(a.mw); !ok {
		return
	}
	root := dlg.FilePath
	if files, _ := filepath.Glob(filepath.Join(metaDir(root), "reimport_*.jsonl")); len(files) == 0 {
		walk.MsgBox(a.mw, appTitle, "This folder contains no .fts backup (file _extraction\\reimport_*.jsonl not found).\r\n"+
			"Choose the folder named after the original mailbox, e.g. \"…\\user@example.com\".", walk.MsgBoxIconWarning)
		return
	}
	src := filepath.Base(root)
	arch := a.srcArchive.Checked()
	m := &Migrator{G: a.g, Source: src, Target: tgt, Root: root, Workers: int(a.workers.Value()), Logf: a.logf, SourceArchive: arch, S3: a.s3cfg(),
		TargetArchive: a.tgtArchive.Checked()}
	if a.underRoot.Checked() {
		m.UnderRoot = "Restore - " + sanitizeName(src, 70)
		if arch {
			m.UnderRoot = "Restore archive - " + sanitizeName(src, 60)
		}
	}
	kind := "of the mailbox"
	if arch {
		kind = "of the online archive"
	}
	if walk.MsgBox(a.mw, appTitle, fmt.Sprintf("Restore the .fts backup %s %s into %s?\r\n(working folder: %s)", kind, src, tgt, root),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	a.run("Restore", func() (int64, int64, int64, int64, string) {
		return m.Done.Load(), m.Expected.Load(), m.Bytes.Load(), m.Errors.Load(), fmt.Sprintf(" — already restored: %d", m.Skipped.Load())
	}, func(ctx context.Context) error {
		err := m.Restore(ctx)
		if err == nil {
			a.logf("Restore: %d items restored (%d already present), %d errors.", m.Done.Load()-m.Skipped.Load(), m.Skipped.Load(), m.Errors.Load())
		}
		return err
	})
}

// scanArchive shows the online archive folder tree in the table.
func (a *App) scanArchive(hidden bool) {
	if a.auth.Mode != AuthAppSecret {
		walk.MsgBox(a.mw, appTitle, "Accessing the online archive requires \"Application + client secret\" mode (see permissions in the user guide).", walk.MsgBoxIconWarning)
		return
	}
	src := strings.TrimSpace(a.mailbox.Text())
	m := &Migrator{G: a.g, Source: src, SourceArchive: true, Hidden: hidden, Logf: a.logf}
	a.run("Archive scan", nil, func(ctx context.Context) error {
		fs, err := m.ListSourceFolders(ctx)
		if err != nil {
			return err
		}
		rows := make([]*folderRow, len(fs))
		var total int64
		for i, f := range fs {
			rows[i] = &folderRow{f: &MailFolder{ID: f.ID, DisplayName: f.DisplayName, Path: f.Path, TotalItemCount: f.TotalItemCount, IsHidden: f.IsHidden}, checked: true}
			total += int64(f.TotalItemCount)
		}
		a.mw.Synchronize(func() {
			a.tableArchive = true
			a.model.rows = rows
			a.model.stat = nil
			a.model.PublishRowsReset()
		})
		a.logf("ONLINE ARCHIVE of %s: %d folders, %d items (folders of an auto-expanding archive may be partially counted).", src, len(fs), total)
		a.logf("Tick the folders you want, then tab 3 → \"Copy / back up\" (local/S3 .fts backup and/or copy to a target).")
		return nil
	})
}
