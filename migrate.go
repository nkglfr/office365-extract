package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Mailbox-to-mailbox copy through the Graph mailbox import/export APIs
// (exportItems + createImportSession/importItem). "Full-fidelity" copy:
// dates, read/unread state, flags and attachments are preserved.

type MbxFolder struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	ParentFolderID   string `json:"parentFolderId"`
	ChildFolderCount int    `json:"childFolderCount"`
	TotalItemCount   int    `json:"totalItemCount"`
	IsHidden         bool   `json:"isHidden"`
	Type             string `json:"type"`
	WellKnownName    string `json:"wellKnownName"`
	Path             string `json:"-"`
	depth            int
}

type MbxItem struct {
	ID      string     `json:"id"`
	Size    int64      `json:"size"`
	Type    string     `json:"type"`
	Created *time.Time `json:"createdDateTime"`
}

type MigRecord struct {
	SrcID      string    `json:"srcId"`
	SrcFolder  string    `json:"srcFolder"`
	TgtFolder  string    `json:"tgtFolderId"`
	TgtPath    string    `json:"tgtFolder"`
	TgtID      string    `json:"tgtId"`
	FtsFile    string    `json:"ftsFile,omitempty"`
	FtsS3      string    `json:"ftsS3,omitempty"`
	Size       int64     `json:"size"`
	ImportedAt time.Time `json:"importedAt"`
}

type Migrator struct {
	G         *Graph
	Source    string // UPN of the source mailbox
	Target    string // UPN of the target mailbox (e.g. shared mailbox)
	Root      string // local working folder (manifests, reports)
	Workers   int
	UnderRoot string          // if not empty: everything is imported under this folder
	Paths     map[string]bool // selected folder paths (nil = all)
	Hidden    bool
	Logf      func(string, ...any)

	SourceArchive bool // source = online archive (In-Place Archive) of the source mailbox (beta API)
	SaveFTS       bool // keep a full-fidelity copy (.fts) of each item
	S3            *S3  // upload the .fts files to S3 (optional)
	S3Only        bool // keep the .fts files on S3 only
	TargetArchive bool // target = online archive of the target mailbox (beta API)

	Expected, Done, Skipped, Errors, Bytes atomic.Int64

	srcMbx, tgtMbx string
	sessMu         sync.Mutex
	sessions       map[string]*importSession
}

// api: v1.0 for primary/shared mailboxes, beta for the online archive
// (the archive is supported by the beta API only).
func (m *Migrator) api() string {
	if m.SourceArchive || m.TargetArchive {
		return strings.Replace(graphBase, "/v1.0", "/beta", 1)
	}
	return graphBase
}

func (m *Migrator) adm(mbx string) string {
	return m.api() + "/admin/exchange/mailboxes/" + url.PathEscape(mbx)
}

// mailboxIDs returns the primary mailbox ID and, if any, the archive ID.
// The beta response schema is not fixed, so it is walked generically.
func (m *Migrator) mailboxIDs(ctx context.Context, upn string) (primary, archive string, err error) {
	var raw any
	if err := m.G.GetJSON(ctx, m.api()+"/users/"+url.PathEscape(upn)+"/settings/exchange", &raw); err != nil {
		return "", "", fmt.Errorf("mailbox ID for %s: %w", upn, err)
	}
	type cand struct{ key, val, ctx string }
	var cands []cand
	var walk func(v any, key, ctxs string)
	walk = func(v any, key, ctxs string) {
		switch t := v.(type) {
		case map[string]any:
			// context: text values of the object (e.g. type = "archive")
			c := ctxs
			for k, x := range t {
				if sv, ok := x.(string); ok && !strings.HasPrefix(sv, "MBX:") {
					c += " " + k + "=" + sv
				}
			}
			for k, x := range t {
				walk(x, k, c)
			}
		case []any:
			for _, x := range t {
				walk(x, key, ctxs)
			}
		case string:
			if strings.HasPrefix(t, "MBX:") {
				cands = append(cands, cand{key, t, ctxs})
			}
		}
	}
	walk(raw, "", "")
	for _, c := range cands {
		low := strings.ToLower(c.key + " " + c.ctx)
		switch {
		case strings.Contains(low, "archive") && archive == "":
			archive = c.val
		case strings.EqualFold(c.key, "primaryMailboxId") || (primary == "" && strings.Contains(low, "primary")):
			primary = c.val
		}
	}
	if primary == "" && len(cands) > 0 {
		primary = cands[0].val
	}
	if archive == "" {
		for _, c := range cands {
			if c.val != primary {
				archive = c.val
				break
			}
		}
	}
	if primary == "" {
		return "", "", fmt.Errorf("no Exchange Online mailbox found for %s", upn)
	}
	return primary, archive, nil
}

func (m *Migrator) listAll(ctx context.Context, first string) ([]MbxFolder, error) {
	var out []MbxFolder
	next := first
	for next != "" {
		var p page[MbxFolder]
		if err := m.G.GetJSON(ctx, next, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Value...)
		next = p.NextLink
	}
	return out, nil
}

// folderTree returns the folders under the IPM root (the one holding
// the Inbox), with their path, and the ID of that root.
func (m *Migrator) folderTree(ctx context.Context, mbx string, archive bool) (map[string]*MbxFolder, string, error) {
	base := m.adm(mbx)
	ipmRoot := ""
	if !archive { // well-known names (inbox…) are not supported on the archive
		var inbox MbxFolder
		if err := m.G.GetJSON(ctx, base+"/folders/inbox", &inbox); err != nil {
			return nil, "", fmt.Errorf("reading the Inbox: %w", err)
		}
		ipmRoot = inbox.ParentFolderID
	}
	byID := map[string]*MbxFolder{}
	q := "?includeHiddenFolders=true&$top=250"
	fs, err := m.listAll(ctx, base+"/folders"+q)
	if err != nil {
		return nil, "", err
	}
	queue := []*MbxFolder{}
	for i := range fs {
		f := fs[i]
		if byID[f.ID] == nil {
			byID[f.ID] = &f
			queue = append(queue, &f)
		}
	}
	// Walk down into sub-folders not yet known
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if f.ChildFolderCount == 0 {
			continue
		}
		known := 0
		for _, o := range byID {
			if o.ParentFolderID == f.ID {
				known++
			}
		}
		if known >= f.ChildFolderCount {
			continue
		}
		cs, err := m.listAll(ctx, base+"/folders/"+url.PathEscape(f.ID)+"/childFolders"+q)
		if err != nil {
			return nil, "", err
		}
		for i := range cs {
			c := cs[i]
			if byID[c.ID] == nil {
				byID[c.ID] = &c
				queue = append(queue, &c)
			}
		}
	}
	if ipmRoot == "" {
		// Archive: the root is the most frequent parent missing from the list
		freq := map[string]int{}
		for _, f := range byID {
			if byID[f.ParentFolderID] == nil && f.ParentFolderID != "" {
				freq[f.ParentFolderID]++
			}
		}
		best := 0
		for id, n := range freq {
			if n > best {
				ipmRoot, best = id, n
			}
		}
		if ipmRoot == "" {
			if len(byID) == 0 {
				return map[string]*MbxFolder{}, "", nil // empty archive: folders are created at the root
			}
			return nil, "", errors.New("cannot determine the archive folder root")
		}
	}
	// Paths relative to the IPM root
	out := map[string]*MbxFolder{}
	for id, f := range byID {
		var parts []string
		cur := f
		ok := false
		for i := 0; i < 64 && cur != nil; i++ {
			if cur.ID == ipmRoot {
				ok = true
				break
			}
			parts = append([]string{cur.DisplayName}, parts...)
			if cur.ParentFolderID == ipmRoot {
				ok = true
				break
			}
			cur = byID[cur.ParentFolderID]
		}
		if !ok || id == ipmRoot {
			continue
		}
		f.Path = strings.Join(parts, "/")
		f.depth = len(parts)
		out[id] = f
	}
	return out, ipmRoot, nil
}

func isMailFolder(f *MbxFolder) bool {
	return f.Type == "" || strings.HasPrefix(f.Type, "IPF.Note")
}

func (m *Migrator) createFolder(ctx context.Context, parentID, name, typ string, hidden bool) (*MbxFolder, error) {
	if typ == "" {
		typ = "IPF.Note"
	}
	var f MbxFolder
	u := m.adm(m.tgtMbx) + "/folders/" + url.PathEscape(parentID) + "/childFolders"
	if parentID == "" { // mailbox root (empty archive)
		u = m.adm(m.tgtMbx) + "/folders"
	}
	err := m.G.PostJSON(ctx, u, map[string]any{"displayName": name, "type": typ, "isHidden": hidden}, &f)
	if err != nil {
		return nil, fmt.Errorf("creating folder \"%s\": %w", name, err)
	}
	return &f, nil
}

func (m *Migrator) jobName() string {
	n := m.Target
	if n == "" {
		n = "backup"
	}
	if m.SourceArchive {
		n += "_from-archive"
	}
	return sanitizeName(n, 90)
}

func migManifest(root, name string) string {
	return filepath.Join(metaDir(root), "reimport_"+name+".jsonl")
}

func loadMig(path string) map[string]*MigRecord {
	out := map[string]*MigRecord{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	for sc.Scan() {
		var r MigRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.SrcID != "" {
			out[r.SrcID] = &r
		}
	}
	return out
}

type folderPair struct {
	src *MbxFolder
	tgt *MbxFolder
}

type migJob struct {
	pair  *folderPair
	items []MbxItem
}

// Run copies the selected folders from the source mailbox to the target mailbox.
func (m *Migrator) Run(ctx context.Context) error {
	if m.Workers < 1 {
		m.Workers = 4
	}
	if err := os.MkdirAll(metaDir(m.Root), 0o755); err != nil {
		return err
	}
	if m.Target == "" && !m.SaveFTS {
		return errors.New("enter a target mailbox or enable the full-fidelity backup (.fts)")
	}
	prim, arch, err := m.mailboxIDs(ctx, m.Source)
	if err != nil {
		return err
	}
	m.srcMbx = prim
	if m.SourceArchive {
		if arch == "" {
			return fmt.Errorf("no online archive found for %s (archive not enabled, or beta API unavailable on this tenant)", m.Source)
		}
		m.srcMbx = arch
		m.Logf("Source: online archive of %s → %s (Graph beta API)", m.Source, arch)
	} else {
		m.Logf("Source: %s → %s", m.Source, prim)
	}
	if m.Target != "" {
		if err := m.resolveTarget(ctx); err != nil {
			return err
		}
	}
	if m.SaveFTS {
		m.Logf("Full-fidelity backup enabled: %s", filepath.Join(m.Root, "Backup_FTS"))
	}
	pairs, err := m.mapFolders(ctx)
	if err != nil {
		return err
	}
	var exp int64
	for _, p := range pairs {
		exp += int64(p.src.TotalItemCount)
	}
	m.Expected.Store(exp)

	mpath := migManifest(m.Root, m.jobName())
	done := loadMig(mpath)
	if len(done) > 0 {
		m.Logf("Resuming: %d items already processed.", len(done))
	}
	mf, err := os.OpenFile(mpath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer mf.Close()
	var mfMu sync.Mutex
	write := func(r *MigRecord) {
		b, _ := json.Marshal(r)
		mfMu.Lock()
		mf.Write(append(b, '\n'))
		mfMu.Unlock()
	}

	jobs := make(chan migJob, 64)
	var wg sync.WaitGroup
	for i := 0; i < m.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					continue
				}
				m.processBatch(ctx, j, write)
			}
		}()
	}

	counts := map[string]int64{}
	var listErr error
	for _, p := range pairs {
		if ctx.Err() != nil {
			break
		}
		m.Logf("Copying \"%s\" → \"%s\" (%d items)", p.src.Path, p.tgt.Path, p.src.TotalItemCount)
		var batch []MbxItem
		var batchSize int64
		flush := func() bool {
			if len(batch) == 0 {
				return true
			}
			select {
			case jobs <- migJob{p, batch}:
			case <-ctx.Done():
				return false
			}
			batch, batchSize = nil, 0
			return true
		}
		next := m.adm(m.srcMbx) + "/folders/" + url.PathEscape(p.src.ID) + "/items?$select=id,size,type,createdDateTime&$top=250"
		for next != "" && ctx.Err() == nil {
			var pg page[MbxItem]
			if err := m.G.GetJSON(ctx, next, &pg); err != nil {
				m.Logf("ERROR listing \"%s\": %v", p.src.Path, err)
				m.Errors.Add(1)
				listErr = err
				break
			}
			for _, it := range pg.Value {
				counts[p.src.ID]++
				if _, ok := done[it.ID]; ok {
					m.Skipped.Add(1)
					m.Done.Add(1)
					continue
				}
				// Batches of max 20 items and ~15 MB (the stream comes back base64-encoded)
				if len(batch) >= 20 || (len(batch) > 0 && batchSize+it.Size > 15<<20) {
					if !flush() {
						break
					}
				}
				batch = append(batch, it)
				batchSize += it.Size
			}
			next = pg.NextLink
		}
		flush()
	}
	close(jobs)
	wg.Wait()

	// Store the folder mapping for the check
	type pairOut struct {
		SrcPath, TgtPath, SrcID, TgtID string
		SrcCount                       int
		Listed                         int64
	}
	var po []pairOut
	for _, p := range pairs {
		po = append(po, pairOut{p.src.Path, p.tgt.Path, p.src.ID, p.tgt.ID, p.src.TotalItemCount, counts[p.src.ID]})
	}
	b, _ := json.MarshalIndent(map[string]any{"source": m.Source, "target": m.Target, "srcMailbox": m.srcMbx, "tgtMailbox": m.tgtMbx, "folders": po, "at": time.Now()}, "", "  ")
	_ = os.WriteFile(filepath.Join(metaDir(m.Root), "reimport_"+m.jobName()+"_folders.json"), b, 0o644)
	if m.SaveFTS {
		UploadMeta(context.WithoutCancel(ctx), m.S3, m.Root, m.Logf)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if listErr != nil {
		return errors.New("some folders could not be listed (see log)")
	}
	return nil
}

func (m *Migrator) mapFolders(ctx context.Context) ([]*folderPair, error) {
	src, _, err := m.folderTree(ctx, m.srcMbx, m.SourceArchive)
	if err != nil {
		return nil, fmt.Errorf("source folder tree: %w", err)
	}
	if m.Target == "" { // sauvegarde seule : pas de dossiers cibles
		var pairs []*folderPair
		for _, f := range src {
			if isMailFolder(f) && (!f.IsHidden || m.Hidden) && (m.Paths == nil || m.Paths[f.Path]) {
				pairs = append(pairs, &folderPair{f, &MbxFolder{Path: f.Path}})
			}
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].src.Path < pairs[j].src.Path })
		if len(pairs) == 0 {
			return nil, errors.New("no folder to back up")
		}
		return pairs, nil
	}
	tgt, tgtRoot, err := m.folderTree(ctx, m.tgtMbx, m.TargetArchive)
	if err != nil {
		return nil, fmt.Errorf("target folder tree: %w", err)
	}
	byWK := map[string]*MbxFolder{}
	child := map[string]*MbxFolder{} // parentID|name → folder
	for _, f := range tgt {
		if f.WellKnownName != "" {
			byWK[strings.ToLower(f.WellKnownName)] = f
		}
		child[f.ParentFolderID+"|"+strings.ToLower(f.DisplayName)] = f
	}
	ensure := func(parentID, parentPath, name, typ string, hidden bool) (*MbxFolder, error) {
		if f := child[parentID+"|"+strings.ToLower(name)]; f != nil {
			return f, nil
		}
		f, err := m.createFolder(ctx, parentID, name, typ, hidden)
		if err != nil {
			return nil, err
		}
		f.Path = joinPath(parentPath, name)
		f.ParentFolderID = parentID
		child[parentID+"|"+strings.ToLower(name)] = f
		m.Logf("Folder created in target: %s", f.Path)
		return f, nil
	}

	rootID, rootPath := tgtRoot, ""
	if m.UnderRoot != "" {
		f, err := ensure(tgtRoot, "", m.UnderRoot, "IPF.Note", false)
		if err != nil {
			return nil, err
		}
		rootID, rootPath = f.ID, f.Path
	}

	var list []*MbxFolder
	for _, f := range src {
		if !isMailFolder(f) || (f.IsHidden && !m.Hidden) {
			continue
		}
		list = append(list, f)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].depth != list[j].depth {
			return list[i].depth < list[j].depth
		}
		return list[i].Path < list[j].Path
	})
	mapped := map[string]*MbxFolder{} // srcID → tgt
	var pairs []*folderPair
	// needed folders: selected ones + their parents (no useless empty folders)
	needed := map[string]bool{}
	for p := range m.Paths {
		for cur := p; cur != ""; {
			needed[cur] = true
			i := strings.LastIndex(cur, "/")
			if i < 0 {
				break
			}
			cur = cur[:i]
		}
	}
	for _, s := range list {
		if m.Paths != nil && !needed[s.Path] {
			continue
		}
		var t *MbxFolder
		parentT := rootID
		parentPath := rootPath
		if pt := mapped[s.ParentFolderID]; pt != nil {
			parentT, parentPath = pt.ID, pt.Path
		} else if s.depth > 1 {
			// non-mail parent (e.g. calendar folder): skipped
			continue
		}
		if m.UnderRoot == "" && s.WellKnownName != "" && byWK[strings.ToLower(s.WellKnownName)] != nil {
			t = byWK[strings.ToLower(s.WellKnownName)]
		} else {
			var err error
			t, err = ensure(parentT, parentPath, s.DisplayName, s.Type, s.IsHidden)
			if err != nil {
				return nil, err
			}
		}
		mapped[s.ID] = t
		if m.Paths == nil || m.Paths[s.Path] {
			pairs = append(pairs, &folderPair{s, t})
		}
	}
	if len(pairs) == 0 {
		return nil, errors.New("no selected source folder matches (run \"Scan folders\" again)")
	}
	return pairs, nil
}

func (m *Migrator) resolveTarget(ctx context.Context) error {
	prim, arch, err := m.mailboxIDs(ctx, m.Target)
	if err != nil {
		return err
	}
	m.tgtMbx = prim
	if m.TargetArchive {
		if arch == "" {
			return fmt.Errorf("mailbox %s has no online archive: enable it first (Enable-Mailbox -Archive)", m.Target)
		}
		m.tgtMbx = arch
		m.Logf("Target: online archive of %s → %s (Graph beta API)", m.Target, arch)
	} else {
		m.Logf("Target: %s → %s", m.Target, prim)
	}
	return nil
}

type importSession struct {
	url string
	exp time.Time
}

// session returns the import URL for a mailbox (the target by default). For an
// auto-expanding archive, Exchange may require a session on an auxiliary archive.
func (m *Migrator) session(ctx context.Context, mbx string, renew bool) (string, error) {
	if mbx == "" {
		mbx = m.tgtMbx
	}
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if m.sessions == nil {
		m.sessions = map[string]*importSession{}
	}
	if s := m.sessions[mbx]; s != nil && !renew && time.Until(s.exp) > 5*time.Minute {
		return s.url, nil
	}
	var s struct {
		ImportURL          string    `json:"importUrl"`
		ExpirationDateTime time.Time `json:"expirationDateTime"`
	}
	if err := m.G.PostJSON(ctx, m.adm(mbx)+"/createImportSession", map[string]any{}, &s); err != nil {
		return "", fmt.Errorf("import session: %w", err)
	}
	if s.ExpirationDateTime.IsZero() {
		s.ExpirationDateTime = time.Now().Add(30 * time.Minute)
	}
	m.sessions[mbx] = &importSession{s.ImportURL, s.ExpirationDateTime}
	return s.ImportURL, nil
}

var reExpectedMbx = regexp.MustCompile(`MBX:[^\s"'.,]+(?:\.[^\s"',]+)*`)

type exportResult struct {
	ItemID string `json:"itemId"`
	Data   string `json:"data"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// exportItems exports a batch; for an auto-expanding archive, items located
// in an auxiliary archive are exported again at the URL given by Exchange.
func (m *Migrator) exportItems(ctx context.Context, ids []string) ([]exportResult, error) {
	var out []exportResult
	todo := map[string][]string{m.adm(m.srcMbx) + "/exportItems": ids}
	for round := 0; round < 3 && len(todo) > 0; round++ {
		next := map[string][]string{}
		for u, batch := range todo {
			var exp struct {
				Value []exportResult `json:"value"`
			}
			if err := m.G.PostJSON(ctx, u, map[string]any{"itemIds": batch}, &exp); err != nil {
				return out, err
			}
			for _, e := range exp.Value {
				if e.Error != nil && e.Error.Code == "ErrorArchiveFolderMovedPermanently" && strings.HasPrefix(e.Error.Message, "http") {
					next[e.Error.Message] = append(next[e.Error.Message], e.ItemID)
					continue
				}
				out = append(out, e)
			}
		}
		todo = next
	}
	return out, nil
}

func ftsDirName(archive bool) string {
	if archive {
		return "Backup_Archive_FTS"
	}
	return "Backup_FTS"
}

// saveFTS writes the export stream (full-fidelity copy) locally and/or to S3.
func (m *Migrator) saveFTS(ctx context.Context, folderPath, itemID, data string) (rel, key string, err error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", "", err
	}
	rel = filepath.Join(ftsDirName(m.SourceArchive), sanitizePath(folderPath), shortHash(itemID)+".fts")
	full := filepath.Join(m.Root, rel)
	if !(m.S3Only && m.S3.Enabled()) {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(full, raw, 0o644); err != nil {
			return "", "", err
		}
	}
	if m.S3.Enabled() {
		key = m.S3.Key(rel)
		if err := m.S3.PutBytes(ctx, raw, key, "application/octet-stream", map[string]string{"source-folder": folderPath}); err != nil {
			return "", "", fmt.Errorf("S3 upload: %w", err)
		}
	}
	if m.S3Only && m.S3.Enabled() {
		rel = ""
	}
	return rel, key, nil
}

func (m *Migrator) processBatch(ctx context.Context, j migJob, write func(*MigRecord)) {
	ids := make([]string, len(j.items))
	sizes := map[string]int64{}
	for i, it := range j.items {
		ids[i] = it.ID
		sizes[it.ID] = it.Size
	}
	res, err := m.exportItems(ctx, ids)
	if err != nil {
		if ctx.Err() == nil {
			m.Errors.Add(int64(len(ids) - len(res)))
			m.Logf("ERROR exporting a batch of %d items (\"%s\"): %v", len(ids), j.pair.src.Path, err)
		}
	}
	for _, e := range res {
		if ctx.Err() != nil {
			return
		}
		if e.Error != nil || e.Data == "" {
			m.Errors.Add(1)
			msg := "empty stream"
			if e.Error != nil {
				msg = e.Error.Code + " " + e.Error.Message
			}
			m.Logf("ERROR exporting item (\"%s\"): %s", j.pair.src.Path, msg)
			continue
		}
		var ftsRel, ftsKey string
		if m.SaveFTS {
			var err error
			if ftsRel, ftsKey, err = m.saveFTS(ctx, j.pair.src.Path, e.ItemID, e.Data); err != nil {
				m.Errors.Add(1)
				m.Logf("ERROR saving .fts (\"%s\"): %v", j.pair.src.Path, err)
				continue
			}
		}
		tgtID := ""
		if m.Target != "" {
			tgtID, err = m.importOne(ctx, j.pair.tgt.ID, e.Data)
			if err != nil {
				if ctx.Err() == nil {
					m.Errors.Add(1)
					m.Logf("ERROR importing (\"%s\"): %v", j.pair.src.Path, err)
				}
				continue
			}
		}
		m.Done.Add(1)
		m.Bytes.Add(sizes[e.ItemID])
		write(&MigRecord{SrcID: e.ItemID, SrcFolder: j.pair.src.Path, TgtFolder: j.pair.tgt.ID, TgtPath: j.pair.tgt.Path,
			TgtID: tgtID, Size: sizes[e.ItemID], ImportedAt: time.Now(), FtsFile: ftsRel, FtsS3: ftsKey})
	}
}

func (m *Migrator) importOne(ctx context.Context, folderID, data string) (string, error) {
	body, _ := json.Marshal(map[string]string{"FolderId": folderID, "Mode": "create", "Data": data})
	var lastErr error
	mbx := ""
	renew := false
	for attempt := 0; attempt < 4; attempt++ {
		u, err := m.session(ctx, mbx, renew)
		if err != nil {
			return "", err
		}
		renew = false
		resp, err := m.G.DoReq(ctx, "POST", u, body, false)
		if err != nil {
			lastErr = err
			var ge *GraphError
			if errors.As(err, &ge) {
				switch {
				case ge.Status == 409:
					// folder located in an auxiliary archive: session on the indicated mailbox
					if x := strings.TrimRight(reExpectedMbx.FindString(ge.Message), "."); x != "" && x != mbx {
						mbx = x
						continue
					}
				case ge.Status == 401 || ge.Status == 403 || ge.Status == 404:
					renew = true // session expired: renew it
					continue
				}
			}
			return "", err
		}
		var r struct {
			ItemID string `json:"itemId"`
		}
		err = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		return r.ItemID, nil
	}
	return "", lastErr
}

// ---------- Target check ----------

type tgtMsg struct {
	InternetMessageID string     `json:"internetMessageId"`
	ReceivedDateTime  *time.Time `json:"receivedDateTime"`
	Subject           string     `json:"subject"`
}

// CheckTarget compares the target mailbox with the local extraction (.eml manifest):
// presence of each Message-ID and matching received date,
// then item counts per folder.
func (m *Migrator) CheckTarget(ctx context.Context, tol time.Duration) (string, error) {
	recs, err := LoadManifest(m.Root)
	if err != nil {
		return "", err
	}
	m.Logf("Reading messages from target mailbox %s…", m.Target)
	tgt := map[string][]*time.Time{}
	n := 0
	next := "/users/" + url.PathEscape(m.Target) + "/messages?$select=internetMessageId,receivedDateTime&$top=1000"
	for next != "" {
		var p page[tgtMsg]
		if err := m.G.GetJSON(ctx, next, &p); err != nil {
			return "", err
		}
		for _, x := range p.Value {
			tgt[x.InternetMessageID] = append(tgt[x.InternetMessageID], x.ReceivedDateTime)
			n++
		}
		if n%20000 < len(p.Value) {
			m.Logf("… %d messages read from the target", n)
		}
		next = p.NextLink
	}
	if err := os.MkdirAll(reportDir(m.Root), 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(reportDir(m.Root), "target_check_"+sanitizeName(m.Target, 80)+".csv")
	f, err := os.Create(out)
	if err != nil {
		return "", err
	}
	defer f.Close()
	f.WriteString("\uFEFF")
	w := csv.NewWriter(f)
	w.Comma = ';'
	w.Write([]string{"Status", "Source folder", "Subject", "Message-ID", "Source received", "Target received"})
	var missing, dateKO, ok, noID int
	for _, r := range recs {
		if r.MessageID == "" {
			noID++
			continue
		}
		ts, found := tgt[r.MessageID]
		src := ""
		if r.Received != nil {
			src = r.Received.Local().Format("2006-01-02 15:04:05")
		}
		if !found {
			missing++
			w.Write([]string{"MISSING_IN_TARGET", r.FolderPath, r.Subject, r.MessageID, src, ""})
			continue
		}
		match := r.Received == nil
		var tl []string
		for _, t := range ts {
			if t == nil {
				continue
			}
			tl = append(tl, t.Local().Format("2006-01-02 15:04:05"))
			if r.Received != nil && absDur(t.Sub(*r.Received)) <= tol {
				match = true
			}
		}
		if !match {
			dateKO++
			w.Write([]string{"DATE_MISMATCH", r.FolderPath, r.Subject, r.MessageID, src, strings.Join(tl, ", ")})
		} else {
			ok++
		}
	}
	w.Flush()
	sum := fmt.Sprintf("Target check: %d messages read from %s. Source (local extraction): %d messages — %d found with the same date, %d missing, %d with a different date, %d without Message-ID (not checkable). Details: %s",
		n, m.Target, len(recs), ok, missing, dateKO, noID, out)
	return sum, nil
}

// ---------- Restoring a full-fidelity backup (.fts) ----------

// Restore imports into the target mailbox every item backed up as .fts
// (from disk, or from S3 when no local copy exists).
func (m *Migrator) Restore(ctx context.Context) error {
	if m.Target == "" {
		return errors.New("enter the mailbox to restore into")
	}
	if m.Workers < 1 {
		m.Workers = 4
	}
	// Backup inventory: every reimport_*.jsonl log that contains .fts entries
	files, _ := filepath.Glob(filepath.Join(metaDir(m.Root), "reimport_*.jsonl"))
	items := map[string]*MigRecord{}
	for _, f := range files {
		if strings.Contains(filepath.Base(f), "reimport_restore_") {
			continue
		}
		for id, r := range loadMig(f) {
			if r.FtsFile != "" || r.FtsS3 != "" {
				if m.SourceArchive != strings.Contains(r.FtsFile+r.FtsS3, ftsDirName(true)) {
					continue // restore only the requested backup (archive or primary mailbox)
				}
				items[id] = r
			}
		}
	}
	if len(items) == 0 {
		return errors.New("no .fts backup found in the working folder (_extraction/reimport_*.jsonl)")
	}
	m.Expected.Store(int64(len(items)))
	if err := m.resolveTarget(ctx); err != nil {
		return err
	}
	m.Logf("Restoring %d items to %s (%s)", len(items), m.Target, m.tgtMbx)

	tgt, tgtRoot, err := m.folderTree(ctx, m.tgtMbx, m.TargetArchive)
	if err != nil {
		return fmt.Errorf("target folder tree: %w", err)
	}
	child := map[string]*MbxFolder{}
	for _, f := range tgt {
		child[f.ParentFolderID+"|"+strings.ToLower(f.DisplayName)] = f
	}
	var fmu sync.Mutex
	byPath := map[string]string{}
	ensurePath := func(path string) (string, error) {
		fmu.Lock()
		defer fmu.Unlock()
		full := path
		if m.UnderRoot != "" {
			full = joinPath(m.UnderRoot, path)
		}
		if id, ok := byPath[full]; ok {
			return id, nil
		}
		parent, cur := tgtRoot, ""
		for _, name := range strings.Split(full, "/") {
			cur = joinPath(cur, name)
			if f := child[parent+"|"+strings.ToLower(name)]; f != nil {
				parent = f.ID
				continue
			}
			f, err := m.createFolder(ctx, parent, name, "IPF.Note", false)
			if err != nil {
				return "", err
			}
			f.ParentFolderID = parent
			child[parent+"|"+strings.ToLower(name)] = f
			m.Logf("Folder created in target: %s", cur)
			parent = f.ID
		}
		byPath[full] = parent
		return parent, nil
	}

	mpath := migManifest(m.Root, "restore_"+m.jobName())
	done := loadMig(mpath)
	mf, err := os.OpenFile(mpath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer mf.Close()
	var wmu sync.Mutex

	jobs := make(chan *MigRecord, 64)
	var wg sync.WaitGroup
	for i := 0; i < m.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				if ctx.Err() != nil {
					continue
				}
				var raw []byte
				var err error
				if r.FtsFile != "" {
					raw, err = os.ReadFile(filepath.Join(m.Root, r.FtsFile))
				}
				if (r.FtsFile == "" || err != nil) && r.FtsS3 != "" && m.S3.Enabled() {
					raw, err = m.S3.Get(ctx, r.FtsS3)
				}
				if err == nil && len(raw) == 0 {
					err = errors.New("backup not found (neither locally nor on S3)")
				}
				var fid, tid string
				if err == nil {
					fid, err = ensurePath(r.SrcFolder)
				}
				if err == nil {
					tid, err = m.importOne(ctx, fid, base64.StdEncoding.EncodeToString(raw))
				}
				if err != nil {
					if ctx.Err() == nil {
						m.Errors.Add(1)
						m.Logf("ERROR restoring (\"%s\"): %v", r.SrcFolder, err)
					}
					continue
				}
				m.Done.Add(1)
				m.Bytes.Add(int64(len(raw)))
				b, _ := json.Marshal(&MigRecord{SrcID: r.SrcID, SrcFolder: r.SrcFolder, TgtFolder: fid, TgtID: tid, Size: int64(len(raw)), ImportedAt: time.Now()})
				wmu.Lock()
				mf.Write(append(b, '\n'))
				wmu.Unlock()
			}
		}()
	}
	// stable order: by folder
	var list []*MigRecord
	for id, r := range items {
		if _, ok := done[id]; ok {
			m.Skipped.Add(1)
			m.Done.Add(1)
			continue
		}
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SrcFolder < list[j].SrcFolder })
	for _, r := range list {
		select {
		case jobs <- r:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	return ctx.Err()
}

// ListSourceFolders returns the source folder tree (mailbox or online archive)
// for display and selection in the UI.
func (m *Migrator) ListSourceFolders(ctx context.Context) ([]*MbxFolder, error) {
	prim, arch, err := m.mailboxIDs(ctx, m.Source)
	if err != nil {
		return nil, err
	}
	m.srcMbx = prim
	if m.SourceArchive {
		if arch == "" {
			return nil, fmt.Errorf("no online archive found for %s", m.Source)
		}
		m.srcMbx = arch
	}
	tree, _, err := m.folderTree(ctx, m.srcMbx, m.SourceArchive)
	if err != nil {
		return nil, err
	}
	var out []*MbxFolder
	for _, f := range tree {
		if isMailFolder(f) && (!f.IsHidden || m.Hidden) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
