package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// Minimal S3 client (AWS Signature V4), compatible with S3-compatible object storage.
// Example endpoint: https://s3.eu-west-1.amazonaws.com — region: eu-west-1.
type S3 struct {
	Endpoint  string // e.g. https://s3.eu-west-1.amazonaws.com
	Region    string // e.g. eu-west-1
	Bucket    string
	Prefix    string // e.g. backups/mailbox-1
	AccessKey string
	SecretKey string
	PathStyle bool
	http      *http.Client
}

func (s *S3) Enabled() bool { return s != nil && s.Bucket != "" && s.AccessKey != "" }

func (s *S3) client() *http.Client {
	if s.http == nil {
		s.http = &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
		}, Timeout: 30 * time.Minute}
	}
	return s.http
}

// Key builds the S3 key from a local relative path.
func (s *S3) Key(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	p := strings.Trim(s.Prefix, "/")
	if p == "" {
		return rel
	}
	return p + "/" + rel
}

// s3Escape encodes each segment per SigV4 rules (only A-Z a-z 0-9 - . _ ~ stay unencoded).
func s3Escape(key string) string {
	var b strings.Builder
	for _, c := range []byte(key) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~', c == '/':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (s *S3) objectURL(key string) (*url.URL, string, error) {
	ep := strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	if !strings.HasPrefix(ep, "http") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil {
		return nil, "", err
	}
	path := "/" + s3Escape(key)
	if s.PathStyle {
		path = "/" + s.Bucket + path
	} else {
		u.Host = s.Bucket + "." + u.Host
	}
	if key == "" {
		path = strings.TrimRight(path, "/") + "/"
	}
	u.Opaque = ""
	u.RawPath = path
	u.Path, _ = url.PathUnescape(path)
	return u, path, nil
}

func hmacSHA(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func (s *S3) sign(req *http.Request, canonPath, payloadHash string) {
	s.signAt(req, canonPath, payloadHash, time.Now().UTC())
}

func (s *S3) signAt(req *http.Request, canonPath, payloadHash string, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Host", req.URL.Host)

	var names []string
	hdr := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-type" || lk == "content-md5" || strings.HasPrefix(lk, "x-amz-") {
			hdr[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	for k := range hdr {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, k := range names {
		ch.WriteString(k + ":" + hdr[k] + "\n")
	}
	signed := strings.Join(names, ";")
	// canonical request (sorted query)
	q := req.URL.Query()
	var qk []string
	for k := range q {
		qk = append(qk, k)
	}
	sort.Strings(qk)
	var cq []string
	for _, k := range qk {
		for _, v := range q[k] {
			cq = append(cq, url.QueryEscape(k)+"="+strings.ReplaceAll(url.QueryEscape(v), "+", "%20"))
		}
	}
	canon := strings.Join([]string{req.Method, canonPath, strings.Join(cq, "&"), ch.String(), signed, payloadHash}, "\n")
	scope := date + "/" + s.Region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canon))
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA([]byte("AWS4"+s.SecretKey), date)
	k = hmacSHA(k, s.Region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, sts))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.AccessKey, scope, signed, sig))
}

// PutFile uploads a file and checks integrity (ETag = MD5 of the content).
func (s *S3) PutFile(ctx context.Context, path, key string, meta map[string]string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	ct := "message/rfc822"
	switch {
	case strings.HasSuffix(key, ".json"), strings.HasSuffix(key, ".jsonl"):
		ct = "application/json"
	case strings.HasSuffix(key, ".csv"):
		ct = "text/csv; charset=utf-8"
	case strings.HasSuffix(key, ".html"):
		ct = "text/html; charset=utf-8"
	}
	return s.PutBytes(ctx, data, key, ct, meta)
}

func asciiMeta(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r >= 32 && r < 127 {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (s *S3) PutBytes(ctx context.Context, data []byte, key, contentType string, meta map[string]string) error {
	sum := sha256.Sum256(data)
	md := md5.Sum(data)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		u, canon, err := s.objectURL(key)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, "PUT", u.String(), bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(data))
		req.Header.Set("Content-Type", contentType)
		for k, v := range meta {
			req.Header.Set("x-amz-meta-"+k, asciiMeta(v))
		}
		s.sign(req, canon, hex.EncodeToString(sum[:]))
		resp, err := s.client().Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == 200 {
				etag := strings.Trim(resp.Header.Get("ETag"), `"`)
				if etag != "" && !strings.Contains(etag, "-") && !strings.EqualFold(etag, hex.EncodeToString(md[:])) {
					lastErr = fmt.Errorf("S3 integrity check failed (ETag %s ≠ MD5 %x)", etag, md)
				} else {
					return nil
				}
			} else {
				lastErr = fmt.Errorf("S3 HTTP %d : %s", resp.StatusCode, strings.TrimSpace(string(body)))
				if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429 && resp.StatusCode != 408 {
					return lastErr
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 3 * time.Second):
		}
	}
	return lastErr
}

// Get downloads an object (used for restore).
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	var lastErr error
	empty := sha256.Sum256(nil)
	for attempt := 0; attempt < 5; attempt++ {
		u, canon, err := s.objectURL(key)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return nil, err
		}
		s.sign(req, canon, hex.EncodeToString(empty[:]))
		resp, err := s.client().Do(req)
		if err != nil {
			lastErr = err
		} else {
			b, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && rerr == nil {
				return b, nil
			}
			lastErr = fmt.Errorf("S3 HTTP %d : %s", resp.StatusCode, strings.TrimSpace(string(b[:min(len(b), 300)])))
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429 && resp.StatusCode != 408 {
				return nil, lastErr
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 3 * time.Second):
		}
	}
	return nil, lastErr
}

// Test writes a small test object to validate the settings.
func (s *S3) Test(ctx context.Context) error {
	return s.PutBytes(ctx, []byte("connection test "+time.Now().Format(time.RFC3339)), s.Key("_extraction/connection-test.txt"), "text/plain", nil)
}
