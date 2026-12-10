package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Record: one manifest line (one extracted message).
type Record struct {
	ID            string     `json:"id"`
	FolderID      string     `json:"folderId"`
	FolderPath    string     `json:"folderPath"`
	File          string     `json:"file"` // relative to the mailbox root folder
	Subject       string     `json:"subject"`
	From          string     `json:"from"`
	MessageID     string     `json:"internetMessageId"`
	Received      *time.Time `json:"receivedDateTime"`
	Sent          *time.Time `json:"sentDateTime"`
	Created       *time.Time `json:"createdDateTime"`
	Modified      *time.Time `json:"lastModifiedDateTime"`
	HeaderDateRaw string     `json:"headerDateRaw"`
	HeaderDate    *time.Time `json:"headerDate"`
	ReceivedHdr   *time.Time `json:"receivedHeaderDate"`
	SizeGraph     int64      `json:"sizeGraph"`
	SizeFile      int64      `json:"sizeFile"`
	Attachments   bool       `json:"hasAttachments"`
	Anomalies     []string   `json:"anomalies,omitempty"`
	S3Key         string     `json:"s3Key,omitempty"`
	ExtractedAt   time.Time  `json:"extractedAt"`
}

type FolderStat struct {
	Listed    atomic.Int64
	Done      atomic.Int64 // extracted + already present
	Errors    atomic.Int64
	Anomalies atomic.Int64
}

type Extractor struct {
	G         *Graph
	Root      string // root folder of the extracted mailbox
	Workers   int
	Tolerance time.Duration
	Logf      func(format string, a ...any)
	S3        *S3  // optional S3 export
	S3Only    bool // delete the local copy after a verified upload

	Expected  atomic.Int64
	Done      atomic.Int64
	Skipped   atomic.Int64
	Errors    atomic.Int64
	Anomalies atomic.Int64
	Bytes     atomic.Int64

	statsMu sync.Mutex
	Stats   map[string]*FolderStat
}

func (x *Extractor) Stat(folderID string) *FolderStat {
	x.statsMu.Lock()
	defer x.statsMu.Unlock()
	if x.Stats == nil {
		x.Stats = map[string]*FolderStat{}
	}
	s := x.Stats[folderID]
	if s == nil {
		s = &FolderStat{}
		x.Stats[folderID] = s
	}
	return s
}

func metaDir(root string) string      { return filepath.Join(root, "_extraction") }
func manifestPath(root string) string { return filepath.Join(metaDir(root), "manifest.jsonl") }
func errorsPath(root string) string   { return filepath.Join(metaDir(root), "errors.jsonl") }
func foldersPath(root string) string  { return filepath.Join(metaDir(root), "folders.json") }

// LoadManifest reads the existing manifest (resume after interruption).
func LoadManifest(root string) (map[string]*Record, error) {
	m := map[string]*Record{}
	f, err := os.Open(manifestPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.ID != "" {
			m[r.ID] = &r
		}
	}
	return m, sc.Err()
}

type folderListing struct {
	Folders   []*MailFolder    `json:"folders"`
	Listed    map[string]int64 `json:"listed"`
	Selected  []string         `json:"selected"`
	UpdatedAt time.Time        `json:"updatedAt"`
}

func saveFolders(root string, fl *folderListing) error {
	b, err := json.MarshalIndent(fl, "", "  ")
	if err != nil {
		return err
	}
	tmp := foldersPath(root) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, foldersPath(root))
}

func loadFolders(root string) (*folderListing, error) {
	b, err := os.ReadFile(foldersPath(root))
	if err != nil {
		return nil, err
	}
	var fl folderListing
	return &fl, json.Unmarshal(b, &fl)
}

type job struct {
	f *MailFolder
	m Message
}

// Run extracts every message of the given folders.
func (x *Extractor) Run(ctx context.Context, all []*MailFolder, selected []*MailFolder) error {
	if x.Workers < 1 {
		x.Workers = 4
	}
	if err := os.MkdirAll(metaDir(x.Root), 0o755); err != nil {
		return err
	}
	existing, err := LoadManifest(x.Root)
	if err != nil {
		return fmt.Errorf("reading the manifest: %w", err)
	}
	if len(existing) > 0 {
		x.Logf("Resuming: %d messages already in the manifest.", len(existing))
	}

	var exp int64
	for _, f := range selected {
		exp += int64(f.TotalItemCount)
	}
	x.Expected.Store(exp)

	mf, err := os.OpenFile(manifestPath(x.Root), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer mf.Close()
	ef, err := os.OpenFile(errorsPath(x.Root), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer ef.Close()

	recCh := make(chan any, 256)
	var wwg sync.WaitGroup
	wwg.Add(1)
	go func() { // single writer for the manifest and the error log
		defer wwg.Done()
		mw := bufio.NewWriter(mf)
		ew := bufio.NewWriter(ef)
		n := 0
		for v := range recCh {
			b, _ := json.Marshal(v)
			if _, ok := v.(*Record); ok {
				mw.Write(b)
				mw.WriteByte('\n')
				n++
				if n%50 == 0 {
					mw.Flush()
				}
			} else {
				ew.Write(b)
				ew.WriteByte('\n')
				ew.Flush()
			}
		}
		mw.Flush()
		ew.Flush()
	}()

	jobs := make(chan job, 2000)
	var wg sync.WaitGroup
	for i := 0; i < x.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					continue // drain the queue
				}
				x.process(ctx, j, existing, recCh)
			}
		}()
	}

	listed := map[string]int64{}
	var listErr error
	for _, f := range selected {
		if ctx.Err() != nil {
			break
		}
		st := x.Stat(f.ID)
		x.Logf("Folder \"%s\": %d items reported by Exchange", f.Path, f.TotalItemCount)
		var count int64
		err := x.G.ListMessages(ctx, f.ID, func(ms []Message) error {
			for _, m := range ms {
				count++
				st.Listed.Add(1)
				select {
				case jobs <- job{f, m}:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			x.Logf("ERROR listing \"%s\": %v", f.Path, err)
			recCh <- map[string]any{"time": time.Now(), "folder": f.Path, "stage": "listing", "error": err.Error()}
			st.Errors.Add(1)
			x.Errors.Add(1)
			listErr = err
			continue
		}
		listed[f.ID] = count
	}
	close(jobs)
	wg.Wait()
	close(recCh)
	wwg.Wait()

	// Store the folder tree and counts for verification
	prev, _ := loadFolders(x.Root)
	fl := &folderListing{Folders: all, Listed: map[string]int64{}, UpdatedAt: time.Now()}
	if prev != nil && prev.Listed != nil {
		for k, v := range prev.Listed {
			fl.Listed[k] = v
		}
	}
	for k, v := range listed {
		fl.Listed[k] = v
	}
	for _, f := range selected {
		fl.Selected = append(fl.Selected, f.ID)
	}
	if err := saveFolders(x.Root, fl); err != nil {
		x.Logf("Cannot write folders.json: %v", err)
	}
	UploadMeta(context.WithoutCancel(ctx), x.S3, x.Root, x.Logf)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if listErr != nil {
		return fmt.Errorf("some folders could not be listed (see log)")
	}
	return nil
}

func (x *Extractor) process(ctx context.Context, j job, existing map[string]*Record, out chan<- any) {
	st := x.Stat(j.f.ID)
	if r, ok := existing[j.m.ID]; ok {
		full := filepath.Join(x.Root, r.File)
		fi, err := os.Stat(full)
		local := err == nil && fi.Size() > 0
		onS3 := r.S3Key != ""
		if (local && (!x.S3.Enabled() || onS3)) || (onS3 && x.S3.Enabled()) || (onS3 && !local && x.S3Only) {
			x.Skipped.Add(1)
			x.Done.Add(1)
			st.Done.Add(1)
			return
		}
		if local && x.S3.Enabled() { // already downloaded, still needs uploading to S3
			cp := *r
			if err := x.upload(ctx, &cp, full); err != nil {
				if ctx.Err() == nil {
					x.Errors.Add(1)
					st.Errors.Add(1)
					x.Logf("S3 ERROR \"%s\": %v", truncate(r.Subject, 60), err)
				}
				return
			}
			x.Skipped.Add(1)
			x.Done.Add(1)
			st.Done.Add(1)
			out <- &cp
			return
		}
	}
	rec, err := x.download(ctx, j)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		x.Errors.Add(1)
		st.Errors.Add(1)
		x.Logf("ERROR \"%s\" [%s]: %v", truncate(j.m.Subject, 60), j.f.Path, err)
		out <- map[string]any{"time": time.Now(), "folder": j.f.Path, "id": j.m.ID, "subject": j.m.Subject, "stage": "download", "error": err.Error()}
		return
	}
	rec.Anomalies = Analyze(rec, x.Tolerance)
	if x.S3.Enabled() {
		if err := x.upload(ctx, rec, filepath.Join(x.Root, rec.File)); err != nil {
			if ctx.Err() == nil {
				x.Errors.Add(1)
				st.Errors.Add(1)
				x.Logf("S3 ERROR \"%s\": %v (local copy kept)", truncate(j.m.Subject, 60), err)
			}
			// the message is still recorded (local copy); the upload is retried on resume
		}
	}
	if len(rec.Anomalies) > 0 {
		x.Anomalies.Add(1)
		st.Anomalies.Add(1)
	}
	x.Done.Add(1)
	st.Done.Add(1)
	out <- rec
}

func (x *Extractor) download(ctx context.Context, j job) (*Record, error) {
	m := j.m
	dirRel := filepath.Join("Mails", sanitizePath(j.f.Path))
	stamp := "0000-00-00_000000"
	if m.ReceivedDateTime != nil {
		stamp = m.ReceivedDateTime.Local().Format("2006-01-02_150405")
	} else if m.SentDateTime != nil {
		stamp = m.SentDateTime.Local().Format("2006-01-02_150405")
	}
	subj := sanitizeName(m.Subject, 60)
	if subj == "" {
		subj = "no_subject"
	}
	nameRel := filepath.Join(dirRel, fmt.Sprintf("%s_%s_%s.eml", stamp, subj, shortHash(m.ID)))
	full := filepath.Join(x.Root, nameRel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, err
	}

	var size int64
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		size, lastErr = x.fetchTo(ctx, m.ID, full)
		if lastErr == nil || ctx.Err() != nil {
			break
		}
		var ge *GraphError
		if errors.As(lastErr, &ge) && ge.Status >= 400 && ge.Status < 500 {
			break // permanent error
		}
		time.Sleep(time.Duration(attempt+1) * 3 * time.Second)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	x.Bytes.Add(size)

	rec := &Record{
		ID: m.ID, FolderID: j.f.ID, FolderPath: j.f.Path, File: nameRel,
		Subject: m.Subject, MessageID: m.InternetMessageID,
		Received: m.ReceivedDateTime, Sent: m.SentDateTime, Created: m.CreatedDateTime, Modified: m.LastModified,
		SizeGraph: m.Size(), SizeFile: size, Attachments: m.HasAttachments, ExtractedAt: time.Now(),
	}
	if m.From != nil {
		rec.From = m.From.EmailAddress.Address
	}
	h, err := ReadHeaders(full)
	if err == nil {
		rec.HeaderDateRaw, rec.HeaderDate, rec.ReceivedHdr = h.DateRaw, h.Date, h.Received
	}
	// File timestamp = received date (chronological sort in Explorer)
	if t := firstTime(m.ReceivedDateTime, m.SentDateTime, rec.HeaderDate); t != nil {
		_ = setFileTimes(full, *t)
	}
	return rec, nil
}

// upload sends the .eml to S3 (with date metadata) then, in
// "S3 only" mode, deletes the local copy.
func (x *Extractor) upload(ctx context.Context, r *Record, full string) error {
	key := x.S3.Key(r.File)
	meta := map[string]string{"graph-folder": r.FolderPath, "message-id": r.MessageID}
	if r.Received != nil {
		meta["received"] = r.Received.UTC().Format(time.RFC3339)
	}
	if r.Sent != nil {
		meta["sent"] = r.Sent.UTC().Format(time.RFC3339)
	}
	if err := x.S3.PutFile(ctx, full, key, meta); err != nil {
		return err
	}
	r.S3Key = key
	if x.S3Only {
		os.Remove(full)
	}
	return nil
}

// UploadMeta uploads the tracking files (manifest, folders, errors, reports) to S3.
func UploadMeta(ctx context.Context, s *S3, root string, logf func(string, ...any)) {
	if !s.Enabled() {
		return
	}
	for _, dir := range []string{metaDir(root), reportDir(root)} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			full := filepath.Join(dir, e.Name())
			rel, _ := filepath.Rel(root, full)
			if err := s.PutFile(ctx, full, s.Key(rel), nil); err != nil {
				logf("S3 upload ERROR for %s: %v", rel, err)
			}
		}
	}
	logf("Tracking files uploaded to S3 (%s).", s.Key(""))
}

func (x *Extractor) fetchTo(ctx context.Context, id, full string) (int64, error) {
	resp, err := x.G.DownloadMIME(ctx, id)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	tmp := full + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err == nil && resp.ContentLength > 0 && n != resp.ContentLength {
		err = fmt.Errorf("incomplete download (%d/%d bytes)", n, resp.ContentLength)
	}
	if err == nil && n == 0 {
		err = errors.New("empty MIME content")
	}
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	os.Remove(full)
	if err := os.Rename(tmp, full); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return n, nil
}

func firstTime(ts ...*time.Time) *time.Time {
	for _, t := range ts {
		if t != nil && !t.IsZero() {
			return t
		}
	}
	return nil
}

// ---------- File names ----------

func shortHash(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])[:10]
}

var reservedNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true}

func sanitizeName(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case strings.ContainsRune(`<>:"/\|?*`, r), r < 32, unicode.IsControl(r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if rs := []rune(out); len(rs) > max {
		out = string(rs[:max])
	}
	out = strings.TrimRight(out, " .")
	out = strings.TrimLeft(out, " ")
	if reservedNames[strings.ToUpper(out)] {
		out = "_" + out
	}
	return out
}

func sanitizePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		s = sanitizeName(s, 80)
		if s == "" {
			s = "_"
		}
		parts[i] = s
	}
	return filepath.Join(parts...)
}

func truncate(s string, n int) string {
	if rs := []rune(s); len(rs) > n {
		return string(rs[:n]) + "…"
	}
	return s
}
