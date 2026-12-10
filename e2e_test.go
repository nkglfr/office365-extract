//go:build !windows

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMsg struct {
	id, folder, subject, recv, sent, hdrDate, msgid string
}

var msgs = []fakeMsg{
	{"m1", "f1", "Hello", "2024-03-01T10:00:05Z", "2024-03-01T10:00:00Z", "Fri, 1 Mar 2024 11:00:00 +0100", "<a1@x>"},
	{"m2", "f1", "Invoice: #12/2024 <urgent>", "2024-03-02T08:00:00Z", "2024-03-02T07:59:00Z", "Sat, 2 Mar 2024 08:59:00 +0100 (CET)", "<a2@x>"},
	{"m3", "f1", "Old migrated mail", "2024-06-15T12:00:00Z", "2009-05-10T09:00:00Z", "Sun, 10 May 2009 11:00:00 +0200", "<a3@x>"},
	{"m4", "f2", "Subfolder", "2015-01-01T00:00:00Z", "2015-01-01T00:00:00Z", "Thu, 1 Jan 2015 01:00:00 +0100", "<a4@x>"},
	{"m5", "f2", "No date", "2016-01-01T00:00:00Z", "2016-01-01T00:00:00Z", "", "<a5@x>"},
	{"m6", "f3", "Archive", "2012-07-07T07:07:07Z", "2012-07-07T07:07:00Z", "Sat, 07 Jul 2012 09:07:00 +0200", "<a6@x>"},
}

func fakeServer(t *testing.T) (*httptest.Server, *sync.Map) {
	imported := &sync.Map{} // tgtId -> msgid
	var mu sync.Mutex
	throttled := false
	created := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/beta/") {
			p = "/v1.0/" + strings.TrimPrefix(p, "/beta/")
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		js := func(v any) { json.NewEncoder(w).Encode(v) }
		if !strings.HasPrefix(p, "/import") && r.Header.Get("Authorization") != "Bearer TOKEN" {
			w.WriteHeader(401)
			return
		}
		switch {
		case p == "/v1.0/me":
			js(map[string]any{"displayName": "Test", "mail": "test@x.fr"})
		case p == "/v1.0/me/mailFolders":
			f1 := map[string]any{"id": "f1", "displayName": "Inbox", "childFolderCount": 1, "totalItemCount": 3}
			f3 := map[string]any{"id": "f3", "displayName": "Archives: 2012", "childFolderCount": 0, "totalItemCount": 2}
			if strings.Contains(q.Get("$expand"), "0x0E08") {
				f1["singleValueExtendedProperties"] = []any{map[string]any{"id": "Long 0xe08", "value": "123456"}}
			}
			js(map[string]any{"value": []any{f1, f3}})
		case p == "/v1.0/me/mailFolders/f1/childFolders":
			js(map[string]any{"value": []any{map[string]any{"id": "f2", "displayName": "Sub/folder", "parentFolderId": "f1", "totalItemCount": 2}}})
		case strings.HasPrefix(p, "/v1.0/me/mailFolders/") && strings.HasSuffix(p, "/messages"):
			fid := strings.Split(p, "/")[4]
			var vals []any
			for _, m := range msgs {
				if m.folder == fid {
					vals = append(vals, map[string]any{"id": m.id, "subject": m.subject, "receivedDateTime": m.recv, "sentDateTime": m.sent,
						"createdDateTime": m.recv, "internetMessageId": m.msgid,
						"singleValueExtendedProperties": []any{map[string]any{"id": "Integer 0xe08", "value": "999"}}})
				}
			}
			// pagination: 2 per page
			skip := 0
			fmt.Sscan(q.Get("skip"), &skip)
			end := skip + 2
			if end > len(vals) {
				end = len(vals)
			}
			out := map[string]any{"value": vals[skip:end]}
			if end < len(vals) {
				out["@odata.nextLink"] = srv.URL + p + "?skip=" + fmt.Sprint(end)
			}
			js(out)
		case strings.HasPrefix(p, "/v1.0/me/messages/") && strings.HasSuffix(p, "/$value"):
			id := strings.Split(p, "/")[4]
			mu.Lock()
			if id == "m2" && !throttled {
				throttled = true
				mu.Unlock()
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(429)
				return
			}
			mu.Unlock()
			for _, m := range msgs {
				if m.id == id {
					w.Header().Set("Content-Type", "message/rfc822")
					h := "Received: from mx by exch; " + "Fri, 1 Mar 2024 11:00:04 +0100\r\n"
					if m.id != "m1" {
						h = ""
					}
					if m.hdrDate != "" {
						h += "Date: " + m.hdrDate + "\r\n"
					}
					fmt.Fprintf(w, "%sMessage-ID: %s\r\nSubject: %s\r\nFrom: a@b.c\r\n\r\nCorps du message %s\r\n%s", h, m.msgid, m.subject, m.id, strings.Repeat("x", 300))
				}
			}
		// ----- API import/export -----
		// ----- online archive (beta) -----
		case p == "/v1.0/users/arch/settings/exchange":
			if !strings.HasPrefix(r.URL.Path, "/beta/") {
				t.Error("the archive must go through the beta API")
			}
			js(map[string]any{"value": []any{
				map[string]any{"type": "primary", "id": "MBX:archp"},
				map[string]any{"type": "archive", "id": "MBX:archa"},
			}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders/inbox":
			t.Error("well-known names are not allowed on the archive")
			w.WriteHeader(400)
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders":
			js(map[string]any{"value": []any{
				map[string]any{"id": "a1", "displayName": "2015", "parentFolderId": "a-root", "childFolderCount": 1, "totalItemCount": 2, "type": "IPF.Note"},
				map[string]any{"id": "a3", "displayName": "Clients", "parentFolderId": "a-root", "totalItemCount": 1, "type": "IPF.Note"},
			}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders/a1/childFolders":
			js(map[string]any{"value": []any{map[string]any{"id": "a2", "displayName": "Invoices", "parentFolderId": "a1", "totalItemCount": 1, "type": "IPF.Note"}}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders/a1/items":
			js(map[string]any{"value": []any{map[string]any{"id": "ar1", "size": 10}, map[string]any{"id": "ar2", "size": 10}}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders/a2/items":
			// expanded folder: redirect to the auxiliary archive
			w.Header().Set("Location", srv.URL+"/beta/admin/exchange/mailboxes/MBX:aux/folders/a2/items")
			w.WriteHeader(308)
		case p == "/v1.0/admin/exchange/mailboxes/MBX:aux/folders/a2/items":
			js(map[string]any{"value": []any{map[string]any{"id": "ar3", "size": 10}}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/folders/a3/items":
			js(map[string]any{"value": []any{map[string]any{"id": "ar4", "size": 10}}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:archa/exportItems" || p == "/v1.0/admin/exchange/mailboxes/MBX:aux/exportItems":
			var in struct{ ItemIds []string }
			json.NewDecoder(r.Body).Decode(&in)
			var vals []any
			for _, id := range in.ItemIds {
				if id == "ar3" && strings.Contains(p, "archa") {
					vals = append(vals, map[string]any{"itemId": id, "Error": map[string]any{"code": "ErrorArchiveFolderMovedPermanently",
						"message": srv.URL + "/beta/admin/exchange/mailboxes/MBX:aux/exportItems"}})
					continue
				}
				vals = append(vals, map[string]any{"itemId": id, "data": base64.StdEncoding.EncodeToString([]byte("FTS-" + id))})
			}
			js(map[string]any{"value": vals})
		// ----- target archive -----
		case p == "/v1.0/users/tgtarc/settings/exchange":
			js(map[string]any{"primaryMailboxId": "MBX:tgtp", "archiveMailboxId": "MBX:tgta"})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:tgta/folders" && r.Method == "GET":
			js(map[string]any{"value": []any{}})
		case strings.HasPrefix(p, "/v1.0/admin/exchange/mailboxes/MBX:tgta/folders") && r.Method == "POST":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			created++
			id := fmt.Sprintf("ta-%d", created)
			mu.Unlock()
			t.Logf("target archive: creating %v (%s)", in["displayName"], p)
			w.WriteHeader(201)
			js(map[string]any{"id": id, "displayName": in["displayName"]})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:tgta/createImportSession" || p == "/v1.0/admin/exchange/mailboxes/MBX:tgtaux/createImportSession":
			js(map[string]any{"importUrl": srv.URL + "/importarc?mbx=" + strings.Split(p, "/")[5], "expirationDateTime": time.Now().Add(time.Hour)})
		case p == "/importarc":
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			d, _ := base64.StdEncoding.DecodeString(in["Data"])
			if strings.HasSuffix(string(d), "ar3") && q.Get("mbx") != "MBX:tgtaux" {
				w.WriteHeader(409)
				io.WriteString(w, `{"Message": "Invalid import session. The target session is expected in mailbox MBX:tgtaux."}`)
				return
			}
			imported.Store("A-"+string(d)+"@"+q.Get("mbx"), in["FolderId"])
			js(map[string]any{"itemId": "A-" + string(d)})
		case strings.HasSuffix(p, "/settings/exchange"):
			u := strings.Split(p, "/")[3]
			js(map[string]any{"primaryMailboxId": "MBX:" + u})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:src/folders/inbox":
			js(map[string]any{"id": "s-inbox", "parentFolderId": "s-root", "wellKnownName": "inbox"})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:tgt/folders/inbox":
			js(map[string]any{"id": "t-inbox", "parentFolderId": "t-root", "wellKnownName": "inbox"})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:src/folders":
			js(map[string]any{"value": []any{
				map[string]any{"id": "s-inbox", "displayName": "Inbox", "parentFolderId": "s-root", "childFolderCount": 1, "totalItemCount": 3, "type": "IPF.Note", "wellKnownName": "inbox"},
				map[string]any{"id": "s-arch", "displayName": "Archives: 2012", "parentFolderId": "s-root", "totalItemCount": 1, "type": "IPF.Note"},
				map[string]any{"id": "s-cal", "displayName": "Calendar", "parentFolderId": "s-root", "totalItemCount": 9, "type": "IPF.Appointment"},
			}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:src/folders/s-inbox/childFolders":
			js(map[string]any{"value": []any{map[string]any{"id": "s-sub", "displayName": "Sub/folder", "parentFolderId": "s-inbox", "totalItemCount": 2, "type": "IPF.Note"}}})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:tgt/folders":
			js(map[string]any{"value": []any{map[string]any{"id": "t-inbox", "displayName": "Inbox", "parentFolderId": "t-root", "type": "IPF.Note", "wellKnownName": "inbox"}}})
		case strings.HasPrefix(p, "/v1.0/admin/exchange/mailboxes/MBX:src/folders/") && strings.HasSuffix(p, "/items"):
			fid := strings.Split(p, "/")[7]
			m := map[string]string{"s-inbox": "f1", "s-sub": "f2", "s-arch": "f3"}[fid]
			var vals []any
			for _, x := range msgs {
				if x.folder == m {
					vals = append(vals, map[string]any{"id": "x" + x.id, "size": 1000, "type": "IPM.Note"})
				}
			}
			js(map[string]any{"value": vals})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:src/exportItems":
			var in struct{ ItemIds []string }
			json.NewDecoder(r.Body).Decode(&in)
			var vals []any
			for _, id := range in.ItemIds {
				vals = append(vals, map[string]any{"itemId": id, "data": base64.StdEncoding.EncodeToString([]byte(id))})
			}
			js(map[string]any{"value": vals})
		case strings.HasPrefix(p, "/v1.0/admin/exchange/mailboxes/MBX:tgt/folders/") && strings.HasSuffix(p, "/childFolders") && r.Method == "POST":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			created++
			id := fmt.Sprintf("t-new%d", created)
			mu.Unlock()
			t.Logf("creating folder %v under %s", in["displayName"], strings.Split(p, "/")[7])
			w.WriteHeader(201)
			js(map[string]any{"id": id, "displayName": in["displayName"]})
		case p == "/v1.0/admin/exchange/mailboxes/MBX:tgt/createImportSession":
			js(map[string]any{"importUrl": srv.URL + "/import?authtoken=abc", "expirationDateTime": time.Now().Add(time.Hour)})
		case p == "/import":
			if r.Header.Get("Authorization") != "" {
				t.Error("importUrl must not receive an Authorization header")
			}
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			d, _ := base64.StdEncoding.DecodeString(in["Data"])
			src := strings.TrimPrefix(strings.TrimPrefix(string(d), "x"), "FTS-")
			imported.Store("T-"+src, in["FolderId"])
			js(map[string]any{"itemId": "T-" + src})
		case p == "/v1.0/users/tgt/messages":
			var vals []any
			imported.Range(func(k, v any) bool {
				id := strings.TrimPrefix(k.(string), "T-")
				for _, m := range msgs {
					if m.id == id {
						rv := m.recv
						if id == "m4" {
							rv = "2020-01-01T00:00:00Z" // date altered in the target
						}
						vals = append(vals, map[string]any{"internetMessageId": m.msgid, "receivedDateTime": rv})
					}
				}
				return true
			})
			js(map[string]any{"value": vals})
		default:
			t.Logf("not handled: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"code":"NotFound","message":"x"}}`)
		}
	}))
	return srv, imported
}

func TestEndToEnd(t *testing.T) {
	srv, imported := fakeServer(t)
	defer srv.Close()
	graphBase = srv.URL + "/v1.0"
	auth := &Auth{Mode: AuthAppSecret, access: "TOKEN", expiry: time.Now().Add(time.Hour)}
	g := NewGraph(auth, "")
	logf := func(f string, a ...any) { t.Logf(f, a...) }
	g.Logf = logf
	ctx := context.Background()
	who, err := g.Me(ctx)
	if err != nil || !strings.Contains(who, "test@x.fr") {
		t.Fatal(who, err)
	}
	fs, err := g.ListFolders(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		t.Logf("folder %q total=%d size=%d", f.Path, f.TotalItemCount, f.SizeByte)
	}
	if len(fs) != 3 || fs[1].Path != "Inbox/Sub/folder" {
		t.Fatalf("unexpected folder tree")
	}
	root := t.TempDir()

	var s3 *S3
	if ep := os.Getenv("S3TEST"); ep != "" {
		s3 = &S3{Endpoint: ep, Region: "us-east-1", Bucket: "mails", Prefix: "archives/test", AccessKey: "AK", SecretKey: "SK", PathStyle: true}
	}
	x := &Extractor{G: g, Root: root, Workers: 3, Tolerance: 24 * time.Hour, Logf: logf, S3: s3}
	if err := x.Run(ctx, fs, fs); err != nil {
		t.Fatal(err)
	}
	t.Logf("done=%d err=%d anomalies=%d bytes=%d throttled=%d", x.Done.Load(), x.Errors.Load(), x.Anomalies.Load(), x.Bytes.Load(), g.Throttled.Load())
	if x.Done.Load() != 6 || x.Errors.Load() != 0 {
		t.Fatal("incomplete extraction")
	}
	// resume: nothing must be downloaded again
	x2 := &Extractor{G: g, Root: root, Workers: 2, Tolerance: 24 * time.Hour, Logf: logf, S3: s3}
	if err := x2.Run(ctx, fs, fs); err != nil || x2.Skipped.Load() != 6 {
		t.Fatalf("resume: skipped=%d err=%v", x2.Skipped.Load(), err)
	}
	filepath.Walk(root, func(p string, i os.FileInfo, e error) error {
		if !i.IsDir() {
			rel, _ := filepath.Rel(root, p)
			t.Logf("  %s  (%d B, %s)", rel, i.Size(), i.ModTime().UTC().Format(time.RFC3339))
		}
		return nil
	})
	res, err := Verify(root, 24*time.Hour, logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("verify: %+v", res)
	b, _ := os.ReadFile(filepath.Join(root, "_reports", "anomalies.csv"))
	t.Logf("anomalies.csv:\n%s", b)
	if !strings.Contains(string(b), "LATE_RECEIPT_vs_HEADER") || !strings.Contains(string(b), "MISSING_HEADER_DATE") {
		t.Fatal("expected anomalies missing")
	}
	b, _ = os.ReadFile(filepath.Join(root, "_reports", "folders.csv"))
	t.Logf("folders.csv:\n%s", b)

	// ----- copy -----
	m := &Migrator{G: g, Source: "src", Target: "tgt", Root: root, Workers: 2, Logf: logf, Hidden: true}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	n := 0
	imported.Range(func(k, v any) bool { n++; t.Logf("imported %v → folder %v", k, v); return true })
	if n != 6 || m.Done.Load() != 6 {
		t.Fatalf("copy: %d imported", n)
	}
	m2 := &Migrator{G: g, Source: "src", Target: "tgt", Root: root, Workers: 2, Logf: logf, Hidden: true}
	if err := m2.Run(ctx); err != nil || m2.Skipped.Load() != 6 {
		t.Fatalf("copy resume: %d", m2.Skipped.Load())
	}
	sum, err := m.CheckTarget(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(sum)
	if !strings.Contains(sum, "1 with a different date") || !strings.Contains(sum, "0 missing") {
		t.Fatal("unexpected target check")
	}
}

func TestParseDates(t *testing.T) {
	for _, s := range []string{"Mon, 3 Feb 2003 10:00:00 +0100 (CET)", "3 Feb 2003 10:00:00 GMT", "Mon,  3 Feb 2003 10:00:00 +0100", "Mon Feb  3 10:00:00 2003", "Mon, 3 Feb 03 10:00:00 +0100"} {
		if _, ok := parseDateLoose(s); !ok {
			t.Errorf("not parsed: %q", s)
		}
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{`a/b:c*?"<>|`: "a_b_c______", "  CON ": "_CON", "fin. ": "fin", "x\ty": "x_y"} {
		if got := sanitizeName(in, 60); got != want {
			t.Errorf("%q → %q, expected %q", in, got, want)
		}
	}
}

func TestArchive(t *testing.T) {
	srv, imported := fakeServer(t)
	defer srv.Close()
	graphBase = srv.URL + "/v1.0"
	auth := &Auth{Mode: AuthAppSecret, access: "TOKEN", expiry: time.Now().Add(time.Hour)}
	g := NewGraph(auth, "")
	logf := func(f string, a ...any) { t.Logf(f, a...) }
	root := t.TempDir()
	ctx := context.Background()
	// 1) archive backup only
	m := &Migrator{G: g, Source: "arch", Root: root, Workers: 2, Logf: logf, SourceArchive: true, SaveFTS: true, UnderRoot: "Import archive - arch"}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if m.Done.Load() != 4 || m.Errors.Load() != 0 {
		t.Fatalf("archive backup: done=%d err=%d", m.Done.Load(), m.Errors.Load())
	}
	n := 0
	filepath.Walk(filepath.Join(root, "Backup_Archive_FTS"), func(p string, i os.FileInfo, e error) error {
		if e == nil && !i.IsDir() {
			n++
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			t.Logf("  %s : %s", rel, b)
		}
		return nil
	})
	if n != 4 {
		t.Fatalf("%d .fts files", n)
	}
	// 2) archive → target mailbox
	m2 := &Migrator{G: g, Source: "arch", Target: "tgt", Root: root, Workers: 2, Logf: logf, SourceArchive: true, UnderRoot: "Import archive - arch"}
	if err := m2.Run(ctx); err != nil {
		t.Fatal(err)
	}
	c := 0
	imported.Range(func(k, v any) bool { c++; t.Logf("imported %v → %v", k, v); return true })
	if c != 4 || m2.Done.Load() != 4 {
		t.Fatalf("archive import: %d", c)
	}
}

func TestArchiveRestore(t *testing.T) {
	srv, imported := fakeServer(t)
	defer srv.Close()
	graphBase = srv.URL + "/v1.0"
	auth := &Auth{Mode: AuthAppSecret, access: "TOKEN", expiry: time.Now().Add(time.Hour)}
	g := NewGraph(auth, "")
	logf := func(f string, a ...any) { t.Logf(f, a...) }
	root := t.TempDir()
	ctx := context.Background()
	var s3 *S3
	if ep := os.Getenv("S3TEST"); ep != "" {
		s3 = &S3{Endpoint: ep, Region: "us-east-1", Bucket: "mails", Prefix: "backup", AccessKey: "AK", SecretKey: "SK", PathStyle: true}
	}
	m := &Migrator{G: g, Source: "arch", Root: root, Workers: 2, Logf: logf, SourceArchive: true, SaveFTS: true, S3: s3, S3Only: s3 != nil}
	if err := m.Run(ctx); err != nil || m.Done.Load() != 4 {
		t.Fatalf("backup: %v %d", err, m.Done.Load())
	}
	if s3 != nil {
		if _, err := os.Stat(filepath.Join(root, "Backup_Archive_FTS")); err == nil {
			t.Fatal("S3-only mode: no local copy expected")
		}
	}
	r := &Migrator{G: g, Source: "arch", Target: "tgt", Root: root, Workers: 2, Logf: logf, SourceArchive: true, S3: s3, UnderRoot: "Restore archive - arch"}
	if err := r.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	c := 0
	imported.Range(func(k, v any) bool { c++; t.Logf("restored %v → %v", k, v); return true })
	if c != 4 || r.Done.Load() != 4 || r.Errors.Load() != 0 {
		t.Fatalf("restore: %d imported, %d errors", c, r.Errors.Load())
	}
	r2 := &Migrator{G: g, Source: "arch", Target: "tgt", Root: root, Workers: 2, Logf: logf, SourceArchive: true, S3: s3}
	if err := r2.Restore(ctx); err != nil || r2.Skipped.Load() != 4 {
		t.Fatalf("restore resume: %d", r2.Skipped.Load())
	}
}

func TestArchiveToArchive(t *testing.T) {
	srv, imported := fakeServer(t)
	defer srv.Close()
	graphBase = srv.URL + "/v1.0"
	auth := &Auth{Mode: AuthAppSecret, access: "TOKEN", expiry: time.Now().Add(time.Hour)}
	g := NewGraph(auth, "")
	logf := func(f string, a ...any) { t.Logf(f, a...) }
	ctx := context.Background()
	lm := &Migrator{G: g, Source: "arch", SourceArchive: true, Logf: logf}
	fs, err := lm.ListSourceFolders(ctx)
	if err != nil || len(fs) != 3 {
		t.Fatalf("archive listing: %v %d", err, len(fs))
	}
	for _, f := range fs {
		t.Logf("archive: %s (%d)", f.Path, f.TotalItemCount)
	}
	m := &Migrator{G: g, Source: "arch", Target: "tgtarc", Root: t.TempDir(), Workers: 2, Logf: logf,
		SourceArchive: true, TargetArchive: true, Paths: map[string]bool{"2015": true, "2015/Invoices": true}}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	n := 0
	imported.Range(func(k, v any) bool { n++; t.Logf("imported %v → %v", k, v); return true })
	if n != 3 || m.Errors.Load() != 0 {
		t.Fatalf("archive → archive: %d imported, %d errors", n, m.Errors.Load())
	}
	if _, ok := imported.Load("A-FTS-ar3@MBX:tgtaux"); !ok {
		t.Fatal("the 409 redirect to the auxiliary archive was not followed")
	}
}
