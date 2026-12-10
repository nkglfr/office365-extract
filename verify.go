package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"fmt"
	"html"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---------- Reading MIME headers ----------

type Headers struct {
	DateRaw  string
	Date     *time.Time
	Received *time.Time // timestamp of the most recent Received header (last hop)
}

func ReadHeaders(path string) (*Headers, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 512*1024)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	end := bytes.Index(buf, []byte("\r\n\r\n"))
	if e2 := bytes.Index(buf, []byte("\n\n")); e2 >= 0 && (end < 0 || e2 < end) {
		end = e2
	}
	if end >= 0 {
		buf = buf[:end]
	}
	msg, err := mail.ReadMessage(bytes.NewReader(append(buf, []byte("\r\n\r\n")...)))
	if err != nil {
		return nil, err
	}
	h := &Headers{DateRaw: strings.TrimSpace(msg.Header.Get("Date"))}
	if h.DateRaw != "" {
		if t, ok := parseDateLoose(h.DateRaw); ok {
			h.Date = &t
		}
	}
	if rs := msg.Header["Received"]; len(rs) > 0 {
		r := rs[0]
		if i := strings.LastIndex(r, ";"); i >= 0 {
			if t, ok := parseDateLoose(r[i+1:]); ok {
				h.Received = &t
			}
		}
	}
	return h, nil
}

var reComment = regexp.MustCompile(`\([^)]*\)`)
var dateLayouts = []string{
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"Mon, 2 Jan 2006 15:04 -0700",
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 MST",
	"Mon, 2 Jan 06 15:04:05 -0700",
	"Mon, 2 Jan 06 15:04:05 MST",
	"Mon, 2 Jan 2006 15:04:05",
	"Mon Jan 2 15:04:05 2006",
	"Mon Jan 2 15:04:05 MST 2006",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02T15:04:05Z07:00",
	"02 Jan 2006 15:04:05 -0700",
	"Mon, 02 Jan 2006 15:04:05 -0700",
}

func parseDateLoose(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if t, err := mail.ParseDate(s); err == nil {
		return t, true
	}
	s = strings.TrimSpace(reComment.ReplaceAllString(s, ""))
	s = strings.Join(strings.Fields(s), " ")
	if t, err := mail.ParseDate(s); err == nil {
		return t, true
	}
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ---------- Date consistency analysis ----------

func hours(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	if d > 72*time.Hour {
		return fmt.Sprintf("%.0f d", d.Hours()/24)
	}
	return fmt.Sprintf("%.1f h", d.Hours())
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Analyze returns the list of date/content anomalies of a message.
func Analyze(r *Record, tol time.Duration) []string {
	if tol <= 0 {
		tol = 24 * time.Hour
	}
	var out []string
	add := func(code, detail string) {
		if detail != "" {
			code += " (" + detail + ")"
		}
		out = append(out, code)
	}
	now := time.Now()
	min := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)

	if r.SizeFile > 0 && r.SizeFile < 200 {
		add("TRUNCATED_FILE", fmt.Sprintf("%d bytes", r.SizeFile))
	}
	if r.HeaderDateRaw == "" {
		add("MISSING_HEADER_DATE", "")
	} else if r.HeaderDate == nil {
		add("UNREADABLE_HEADER_DATE", truncate(r.HeaderDateRaw, 50))
	}
	if r.Received == nil {
		add("MISSING_RECEIVED_DATE", "")
	}
	for _, c := range []struct {
		n string
		t *time.Time
	}{{"received", r.Received}, {"sent", r.Sent}, {"Date header", r.HeaderDate}} {
		if c.t == nil {
			continue
		}
		if c.t.Before(min) {
			add("DATE_BEFORE_1990", c.n+" "+c.t.Format("2006-01-02"))
		} else if c.t.After(now.Add(48 * time.Hour)) {
			add("FUTURE_DATE", c.n+" "+c.t.Format("2006-01-02"))
		}
	}
	if r.HeaderDate != nil && r.Sent != nil {
		if d := r.Sent.Sub(*r.HeaderDate); absDur(d) > tol {
			add("SENT_vs_HEADER_GAP", hours(d))
		}
	}
	if r.Received != nil && r.Sent != nil && r.Received.Before(r.Sent.Add(-tol)) {
		add("RECEIVED_BEFORE_SENT", hours(r.Sent.Sub(*r.Received)))
	}
	if r.Received != nil && r.HeaderDate != nil {
		lim := 7 * 24 * time.Hour
		if tol > lim {
			lim = tol
		}
		if d := r.Received.Sub(*r.HeaderDate); d > lim {
			add("LATE_RECEIPT_vs_HEADER", hours(d)+" — date rewritten during a migration?")
		}
	}
	if r.Received != nil && r.ReceivedHdr != nil {
		if d := r.Received.Sub(*r.ReceivedHdr); absDur(d) > tol {
			add("RECEIVED_vs_RECEIVED_HEADER_GAP", hours(d))
		}
	}
	return out
}

// ---------- Full verification and reports ----------

type folderAgg struct {
	Path               string
	Expected           int64
	Listed             int64
	HasListed          bool
	Extracted, Missing int64
	Anomalies          int64
	MinRecv, MaxRecv   time.Time
	MinHdr, MaxHdr     time.Time
	Bytes              int64
	Selected           bool
}

type yearAgg struct{ Recv, Hdr int }

type VerifyResult struct {
	Total, Missing, WithAnomalies, Duplicates int
	ImportBatches                             []string
	ReportDir                                 string
	HTML                                      string
}

func reportDir(root string) string { return filepath.Join(root, "_reports") }

func Verify(root string, tol time.Duration, logf func(string, ...any)) (*VerifyResult, error) {
	recs, err := LoadManifest(root)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("no message in the manifest: run the extraction first")
	}
	fl, _ := loadFolders(root)
	folders := map[string]*folderAgg{}
	var order []string
	if fl != nil {
		sel := map[string]bool{}
		for _, id := range fl.Selected {
			sel[id] = true
		}
		for _, f := range fl.Folders {
			a := &folderAgg{Path: f.Path, Expected: int64(f.TotalItemCount), Selected: sel[f.ID]}
			if n, ok := fl.Listed[f.ID]; ok {
				a.Listed, a.HasListed = n, true
			}
			folders[f.ID] = a
			order = append(order, f.ID)
		}
	}
	if err := os.MkdirAll(reportDir(root), 0o755); err != nil {
		return nil, err
	}

	anFile, err := os.Create(filepath.Join(reportDir(root), "anomalies.csv"))
	if err != nil {
		return nil, err
	}
	defer anFile.Close()
	anFile.WriteString("\uFEFF")
	aw := csv.NewWriter(anFile)
	aw.Comma = ';'
	aw.Write([]string{"Folder", "File", "Subject", "Sender", "Message-ID", "Received (Graph)", "Sent (Graph)", "Date header", "Received header", "Created (Graph)", "Anomalies"})

	res := &VerifyResult{ReportDir: reportDir(root)}
	years := map[int]*yearAgg{}
	msgIDs := map[string]int{}
	createdDays := map[string][]time.Duration{}
	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Local().Format("2006-01-02 15:04:05")
	}

	ids := make([]string, 0, len(recs))
	for id := range recs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return recs[ids[i]].FolderPath+recs[ids[i]].File < recs[ids[j]].FolderPath+recs[ids[j]].File
	})
	for i, id := range ids {
		r := recs[id]
		res.Total++
		if i%5000 == 0 && i > 0 {
			logf("Verifying: %d / %d…", i, len(ids))
		}
		fa := folders[r.FolderID]
		if fa == nil {
			fa = &folderAgg{Path: r.FolderPath}
			folders[r.FolderID] = fa
			order = append(order, r.FolderID)
		}
		full := filepath.Join(root, r.File)
		fi, err := os.Stat(full)
		var an []string
		if err != nil && r.S3Key != "" {
			// local copy deleted after a verified S3 upload: rely on the manifest
			an = Analyze(r, tol)
			fa.Extracted++
			fa.Bytes += r.SizeFile
		} else if err != nil {
			res.Missing++
			fa.Missing++
			an = []string{"MISSING_FILE"}
		} else {
			r.SizeFile = fi.Size()
			if h, err := ReadHeaders(full); err == nil {
				r.HeaderDateRaw, r.HeaderDate, r.ReceivedHdr = h.DateRaw, h.Date, h.Received
			}
			an = Analyze(r, tol)
			fa.Extracted++
			fa.Bytes += r.SizeFile
		}
		if len(an) > 0 {
			res.WithAnomalies++
			fa.Anomalies++
			aw.Write([]string{r.FolderPath, r.File, r.Subject, r.From, r.MessageID, ts(r.Received), ts(r.Sent), ts(r.HeaderDate), ts(r.ReceivedHdr), ts(r.Created), strings.Join(an, " | ")})
		}
		if r.Received != nil {
			t := *r.Received
			if fa.MinRecv.IsZero() || t.Before(fa.MinRecv) {
				fa.MinRecv = t
			}
			if t.After(fa.MaxRecv) {
				fa.MaxRecv = t
			}
			y := years[t.Year()]
			if y == nil {
				y = &yearAgg{}
				years[t.Year()] = y
			}
			y.Recv++
		}
		if r.HeaderDate != nil {
			t := *r.HeaderDate
			if fa.MinHdr.IsZero() || t.Before(fa.MinHdr) {
				fa.MinHdr = t
			}
			if t.After(fa.MaxHdr) {
				fa.MaxHdr = t
			}
			y := years[t.Year()]
			if y == nil {
				y = &yearAgg{}
				years[t.Year()] = y
			}
			y.Hdr++
		}
		if r.MessageID != "" {
			msgIDs[r.MessageID]++
		}
		if r.Created != nil && r.Received != nil {
			day := r.Created.Local().Format("2006-01-02")
			createdDays[day] = append(createdDays[day], r.Created.Sub(*r.Received))
		}
	}
	aw.Flush()
	for _, n := range msgIDs {
		if n > 1 {
			res.Duplicates++
		}
	}
	// Import batches: many messages "created" on the same day although they
	// were received long before (PST import, migration…)
	var days []string
	for d := range createdDays {
		days = append(days, d)
	}
	sort.Strings(days)
	for _, d := range days {
		l := createdDays[d]
		if len(l) < 200 {
			continue
		}
		old := 0
		for _, x := range l {
			if x > 30*24*time.Hour {
				old++
			}
		}
		if old*100/len(l) >= 80 {
			res.ImportBatches = append(res.ImportBatches, fmt.Sprintf("%s: %d messages created that day, %d of them received more than 30 days earlier", d, len(l), old))
		}
	}

	// folders.csv
	ff, err := os.Create(filepath.Join(reportDir(root), "folders.csv"))
	if err != nil {
		return nil, err
	}
	ff.WriteString("\uFEFF")
	fw := csv.NewWriter(ff)
	fw.Comma = ';'
	fw.Write([]string{"Folder", "Selected", "Exchange items", "Listed via Graph", "Extracted", "Missing files", "Gap", "With anomalies", "Size (MB)", "Received min", "Received max", "Header min", "Header max"})
	d := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("2006-01-02")
	}
	sort.SliceStable(order, func(i, j int) bool { return folders[order[i]].Path < folders[order[j]].Path })
	var rows [][]string
	for _, id := range order {
		a := folders[id]
		listed := ""
		if a.HasListed {
			listed = fmt.Sprint(a.Listed)
		}
		gap := ""
		if a.Selected || a.Extracted > 0 {
			gap = fmt.Sprint(a.Expected - a.Extracted)
		}
		sel := "no"
		if a.Selected {
			sel = "yes"
		}
		row := []string{a.Path, sel, fmt.Sprint(a.Expected), listed, fmt.Sprint(a.Extracted), fmt.Sprint(a.Missing), gap, fmt.Sprint(a.Anomalies),
			fmt.Sprintf("%.1f", float64(a.Bytes)/1e6), d(a.MinRecv), d(a.MaxRecv), d(a.MinHdr), d(a.MaxHdr)}
		fw.Write(row)
		rows = append(rows, row)
	}
	fw.Flush()
	ff.Close()

	// years.csv
	yf, err := os.Create(filepath.Join(reportDir(root), "years.csv"))
	if err != nil {
		return nil, err
	}
	yf.WriteString("\uFEFF")
	yw := csv.NewWriter(yf)
	yw.Comma = ';'
	yw.Write([]string{"Year", "Messages (Exchange received date)", "Messages (Date header)", "Gap"})
	var ys []int
	for y := range years {
		ys = append(ys, y)
	}
	sort.Ints(ys)
	var yrows [][]string
	for _, y := range ys {
		row := []string{fmt.Sprint(y), fmt.Sprint(years[y].Recv), fmt.Sprint(years[y].Hdr), fmt.Sprint(years[y].Recv - years[y].Hdr)}
		yw.Write(row)
		yrows = append(yrows, row)
	}
	yw.Flush()
	yf.Close()

	// HTML summary
	res.HTML = filepath.Join(reportDir(root), "summary.html")
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Extraction report</title><style>
body{font-family:Segoe UI,Arial,sans-serif;margin:24px;color:#222}h1{font-size:22px}h2{font-size:17px;margin-top:28px}
table{border-collapse:collapse;font-size:12px}td,th{border:1px solid #ccc;padding:3px 7px;text-align:right}th{background:#f0f0f0}
td:first-child,th:first-child{text-align:left}.ko{background:#fde2e2}.warn{background:#fff4d6}.kpi{display:inline-block;margin:0 18px 10px 0;padding:10px 14px;background:#f5f7fa;border-radius:6px}
.kpi b{display:block;font-size:20px}</style></head><body>`)
	fmt.Fprintf(&b, "<h1>Extraction and date consistency report</h1><p>Generated on %s — tolerance: %s</p>", time.Now().Format("2006-01-02 15:04"), fmt.Sprintf("%.0f h", tol.Hours()))
	fmt.Fprintf(&b, `<div class="kpi">Messages in manifest<b>%d</b></div><div class="kpi">Missing files<b>%d</b></div><div class="kpi">Messages with anomalies<b>%d</b></div><div class="kpi">Message-IDs found in several folders<b>%d</b></div>`,
		res.Total, res.Missing, res.WithAnomalies, res.Duplicates)
	if len(res.ImportBatches) > 0 {
		b.WriteString("<h2>Detected import batches (grouped creation dates)</h2><ul>")
		for _, s := range res.ImportBatches {
			b.WriteString("<li>" + html.EscapeString(s) + "</li>")
		}
		b.WriteString("</ul>")
	}
	b.WriteString("<h2>Folders</h2><table><tr>")
	for _, h := range []string{"Folder", "Sel.", "Exchange", "Listed", "Extracted", "Missing", "Gap", "Anomalies", "MB", "Recv. min", "Recv. max", "Header min", "Header max"} {
		b.WriteString("<th>" + h + "</th>")
	}
	b.WriteString("</tr>")
	for _, r := range rows {
		cls := ""
		if r[6] != "" && r[6] != "0" {
			cls = " class=\"ko\""
		} else if r[7] != "0" {
			cls = " class=\"warn\""
		}
		b.WriteString("<tr" + cls + ">")
		for _, c := range r {
			b.WriteString("<td>" + html.EscapeString(c) + "</td>")
		}
		b.WriteString("</tr>")
	}
	b.WriteString("</table><h2>Breakdown by year</h2><table><tr><th>Year</th><th>Exchange received date</th><th>Date header</th><th>Gap</th></tr>")
	for _, r := range yrows {
		cls := ""
		if r[3] != "0" {
			cls = " class=\"warn\""
		}
		b.WriteString("<tr" + cls + ">")
		for _, c := range r {
			b.WriteString("<td>" + c + "</td>")
		}
		b.WriteString("</tr>")
	}
	b.WriteString(`</table><h2>Anomaly legend (anomalies.csv)</h2><ul>
<li><b>LATE_RECEIPT_vs_HEADER</b>: the Exchange received date is much later than the date the message was written — a typical sign of a date rewritten during a migration or import.</li>
<li><b>SENT_vs_HEADER_GAP</b>: the sent date stored by Exchange does not match the message Date header.</li>
<li><b>RECEIVED_vs_RECEIVED_HEADER_GAP</b>: the Exchange received date differs from the last server timestamp (Received header).</li>
<li><b>RECEIVED_BEFORE_SENT</b>, <b>FUTURE_DATE</b>, <b>DATE_BEFORE_1990</b>: inconsistent dates or default values.</li>
<li><b>MISSING_HEADER_DATE / UNREADABLE_HEADER_DATE</b>: common for drafts; review case by case.</li>
<li><b>MISSING_FILE / TRUNCATED_FILE</b>: incomplete extraction — run the extraction again (it resumes automatically).</li></ul></body></html>`)
	if err := os.WriteFile(res.HTML, []byte(b.String()), 0o644); err != nil {
		return nil, err
	}
	return res, nil
}

// small helper that counts the lines of a file
func countLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		n++
	}
	return n
}
