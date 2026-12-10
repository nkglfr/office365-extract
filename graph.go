package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var graphBase = "https://graph.microsoft.com/v1.0"

type Graph struct {
	auth      *Auth
	http      *http.Client
	userPath  string // "/me" or "/users/{upn}"
	Logf      func(format string, a ...any)
	Throttled atomic.Int64
	// Exchange accepts only 4 concurrent requests per application and per mailbox
	// ("MailboxConcurrency" limit): a global semaphore guarantees it is never exceeded.
	sem chan struct{}
}

// releaseBody frees the concurrency slot when the response body is closed
// (a MIME download stays "in flight" until it has been fully read).
type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (r *releaseBody) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.release)
	return err
}

func NewGraph(a *Auth, mailbox string) *Graph {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	up := "/me"
	if m := strings.TrimSpace(mailbox); m != "" {
		up = "/users/" + url.PathEscape(m)
	}
	return &Graph{auth: a, http: &http.Client{Transport: tr}, userPath: up, sem: make(chan struct{}, 4)}
}

type GraphError struct {
	Status  int
	Code    string
	Message string
}

func (e *GraphError) Error() string {
	return fmt.Sprintf("HTTP %d %s %s", e.Status, e.Code, e.Message)
}

func retryable(status int) bool {
	return status == 429 || status == 500 || status == 502 || status == 503 || status == 504
}

// Do runs a GET request with handling of throttling, transient errors
// and token renewal. The caller closes the Body.
func (g *Graph) Do(ctx context.Context, rawURL string) (*http.Response, error) {
	return g.DoReq(ctx, "GET", rawURL, nil, true)
}

// DoReq: generic request (GET/POST), with or without a Graph token.
func (g *Graph) DoReq(ctx context.Context, method, rawURL string, body []byte, withAuth bool) (*http.Response, error) {
	if !strings.HasPrefix(rawURL, "http") {
		rawURL = graphBase + rawURL
	}
	var lastErr error
	forceToken := false
	for attempt := 0; attempt < 10; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
		if err != nil {
			return nil, err
		}
		if withAuth {
			tok, err := g.auth.Token(ctx, forceToken)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		forceToken = false
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if strings.Contains(rawURL, "/users/") || strings.Contains(rawURL, "/me/") || strings.HasSuffix(rawURL, "/me") {
			// Immutable IDs: stable even if a message moves to another folder
			req.Header.Set("Prefer", `IdType="ImmutableId"`)
		}
		// concurrency slot (except the pre-authenticated import URL, which targets the destination mailbox)
		release := func() {}
		if withAuth && g.sem != nil {
			select {
			case g.sem <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			var once sync.Once
			release = func() { once.Do(func() { <-g.sem }) }
		}
		resp, err := g.http.Do(req)
		if err != nil || resp.StatusCode >= 300 {
			release()
		} else {
			resp.Body = &releaseBody{ReadCloser: resp.Body, release: release}
		}
		var wait time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			wait = backoff(attempt)
		} else if resp.StatusCode == 401 && withAuth && attempt < 2 {
			resp.Body.Close()
			forceToken = true
			continue
		} else if retryable(resp.StatusCode) {
			ge := readGraphError(resp)
			lastErr = ge
			wait = backoff(attempt)
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if s, e := strconv.Atoi(ra); e == nil {
					wait = time.Duration(s)*time.Second + time.Duration(rand.Intn(1000))*time.Millisecond
				}
			}
			if resp.StatusCode == 429 {
				g.Throttled.Add(1)
			}
		} else if resp.StatusCode >= 400 {
			return nil, readGraphError(resp)
		} else {
			return resp, nil
		}
		if g.Logf != nil && attempt >= 2 {
			g.Logf("Retrying in %s (%v)", wait.Round(time.Second), lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, fmt.Errorf("failed after several attempts: %w", lastErr)
}

func backoff(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt)) * 2 * time.Second
	if d > 2*time.Minute {
		d = 2 * time.Minute
	}
	return d + time.Duration(rand.Intn(1000))*time.Millisecond
}

func readGraphError(resp *http.Response) *GraphError {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	ge := &GraphError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	if ge.Message == "" {
		ge.Message = strings.TrimSpace(string(b))
	}
	return ge
}

func (g *Graph) PostJSON(ctx context.Context, u string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := g.DoReq(ctx, "POST", u, b, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (g *Graph) GetJSON(ctx context.Context, u string, v any) error {
	resp, err := g.Do(ctx, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

// ---------- Models ----------

type extProp struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type MailFolder struct {
	ID               string    `json:"id"`
	DisplayName      string    `json:"displayName"`
	ParentFolderID   string    `json:"parentFolderId"`
	ChildFolderCount int       `json:"childFolderCount"`
	TotalItemCount   int       `json:"totalItemCount"`
	IsHidden         bool      `json:"isHidden"`
	ExtProps         []extProp `json:"singleValueExtendedProperties"`

	Path     string `json:"path"`
	SizeByte int64  `json:"sizeBytes"`
}

type EmailAddr struct {
	EmailAddress struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type Message struct {
	ID                string     `json:"id"`
	Subject           string     `json:"subject"`
	ReceivedDateTime  *time.Time `json:"receivedDateTime"`
	SentDateTime      *time.Time `json:"sentDateTime"`
	CreatedDateTime   *time.Time `json:"createdDateTime"`
	LastModified      *time.Time `json:"lastModifiedDateTime"`
	InternetMessageID string     `json:"internetMessageId"`
	HasAttachments    bool       `json:"hasAttachments"`
	From              *EmailAddr `json:"from"`
	ExtProps          []extProp  `json:"singleValueExtendedProperties"`
}

func (m *Message) Size() int64 {
	for _, p := range m.ExtProps {
		if strings.EqualFold(p.ID, "Integer 0x0E08") || strings.EqualFold(p.ID, "Integer 0xe08") {
			n, _ := strconv.ParseInt(p.Value, 10, 64)
			return n
		}
	}
	return 0
}

type page[T any] struct {
	Value    []T    `json:"value"`
	NextLink string `json:"@odata.nextLink"`
}

const folderSelect = "$select=id,displayName,parentFolderId,childFolderCount,totalItemCount,isHidden"
const folderSizeExpand = "&$expand=singleValueExtendedProperties($filter=id%20eq%20'Long%200x0E08')"

func (g *Graph) Me(ctx context.Context) (string, error) {
	var u struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
		DisplayName       string `json:"displayName"`
	}
	if err := g.GetJSON(ctx, g.userPath+"?$select=displayName,mail,userPrincipalName", &u); err != nil {
		return "", err
	}
	id := u.Mail
	if id == "" {
		id = u.UserPrincipalName
	}
	return fmt.Sprintf("%s <%s>", u.DisplayName, id), nil
}

func (g *Graph) listFolderPage(ctx context.Context, first string) ([]MailFolder, error) {
	var all []MailFolder
	next := first
	for next != "" {
		var p page[MailFolder]
		if err := g.GetJSON(ctx, next, &p); err != nil {
			return nil, err
		}
		all = append(all, p.Value...)
		next = p.NextLink
	}
	return all, nil
}

// ListFolders returns the complete mail folder tree.
func (g *Graph) ListFolders(ctx context.Context, hidden, recoverable bool) ([]*MailFolder, error) {
	h := ""
	if hidden {
		h = "includeHiddenFolders=true&"
	}
	withSize := true
	fetch := func(base string) ([]MailFolder, error) {
		q := base + "?" + h + "$top=250&" + folderSelect
		if withSize {
			fs, err := g.listFolderPage(ctx, q+folderSizeExpand)
			if err == nil {
				return fs, nil
			}
			var ge *GraphError
			if errors.As(err, &ge) && ge.Status == 400 {
				withSize = false
			} else {
				return nil, err
			}
		}
		return g.listFolderPage(ctx, q)
	}

	var out []*MailFolder
	var walkF func(base, parentPath string) error
	walkF = func(base, parentPath string) error {
		fs, err := fetch(base)
		if err != nil {
			return err
		}
		for i := range fs {
			f := fs[i]
			f.Path = joinPath(parentPath, f.DisplayName)
			for _, p := range f.ExtProps {
				if n, e := strconv.ParseInt(p.Value, 10, 64); e == nil {
					f.SizeByte = n
				}
			}
			out = append(out, &f)
			if f.ChildFolderCount > 0 {
				if err := walkF(g.userPath+"/mailFolders/"+url.PathEscape(f.ID)+"/childFolders", f.Path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walkF(g.userPath+"/mailFolders", ""); err != nil {
		return nil, err
	}
	if recoverable {
		var f MailFolder
		err := g.GetJSON(ctx, g.userPath+"/mailFolders/recoverableitemsdeletions?"+folderSelect, &f)
		if err == nil {
			f.Path = "_Recoverable Items"
			out = append(out, &f)
		} else if g.Logf != nil {
			g.Logf("Recoverable Items not accessible: %v", err)
		}
	}
	return out, nil
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

const msgSelect = "$select=id,subject,receivedDateTime,sentDateTime,createdDateTime,lastModifiedDateTime,internetMessageId,hasAttachments,from" +
	"&$expand=singleValueExtendedProperties($filter=id%20eq%20'Integer%200x0E08')"

// ListMessages walks the messages of a folder page by page.
func (g *Graph) ListMessages(ctx context.Context, folderID string, fn func([]Message) error) error {
	next := g.userPath + "/mailFolders/" + url.PathEscape(folderID) + "/messages?$top=250&" + msgSelect
	for next != "" {
		var p page[Message]
		if err := g.GetJSON(ctx, next, &p); err != nil {
			return err
		}
		if err := fn(p.Value); err != nil {
			return err
		}
		next = p.NextLink
	}
	return nil
}

// DownloadMIME opens the raw MIME (.eml) stream of a message.
func (g *Graph) DownloadMIME(ctx context.Context, id string) (*http.Response, error) {
	return g.Do(ctx, g.userPath+"/messages/"+url.PathEscape(id)+"/$value")
}
