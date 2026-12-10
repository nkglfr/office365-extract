package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Public client ID of the "Microsoft Graph Command Line Tools" application
// (Microsoft Graph PowerShell). Usable without registering an application,
// with an http://localhost redirect. Can be replaced by your own App ID.
const defaultClientID = "14d82eec-204b-4c2f-b7e8-296a70dab67e"

const (
	AuthInteractive = 0
	AuthDeviceCode  = 1
	AuthAppSecret   = 2
)

type Auth struct {
	Mode     int
	Tenant   string
	ClientID string
	Secret   string
	Shared   bool // access to a mailbox other than the signed-in user's

	// Callback that displays the device code
	OnDeviceCode func(message, userCode, uri string)
	Logf         func(format string, a ...any)

	mu      sync.Mutex
	access  string
	refresh string
	expiry  time.Time
	http    *http.Client
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func (a *Auth) tenant() string {
	t := strings.TrimSpace(a.Tenant)
	if t == "" {
		if a.Mode == AuthAppSecret {
			return ""
		}
		return "organizations"
	}
	return t
}

func (a *Auth) endpoint(p string) string {
	return "https://login.microsoftonline.com/" + url.PathEscape(a.tenant()) + "/oauth2/v2.0/" + p
}

func (a *Auth) scopes() string {
	s := "offline_access https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Read"
	if a.Shared {
		s += " https://graph.microsoft.com/Mail.Read.Shared"
	}
	return s
}

func (a *Auth) client() *http.Client {
	if a.http == nil {
		a.http = &http.Client{Timeout: 60 * time.Second}
	}
	return a.http
}

func (a *Auth) postToken(ctx context.Context, form url.Values) (*tokenResp, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", a.endpoint("token"), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var tr tokenResp
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return nil, fmt.Errorf("unreadable authentication response (HTTP %d): %v", resp.StatusCode, err)
	}
	return &tr, nil
}

func (a *Auth) store(tr *tokenResp) {
	a.access = tr.AccessToken
	if tr.RefreshToken != "" {
		a.refresh = tr.RefreshToken
	}
	a.expiry = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
}

// Login performs the initial sign-in for the selected mode.
func (a *Auth) Login(ctx context.Context) error {
	if strings.TrimSpace(a.ClientID) == "" {
		a.ClientID = defaultClientID
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.access, a.refresh = "", ""
	switch a.Mode {
	case AuthAppSecret:
		return a.loginApp(ctx)
	case AuthDeviceCode:
		return a.loginDevice(ctx)
	default:
		return a.loginInteractive(ctx)
	}
}

func (a *Auth) loginApp(ctx context.Context) error {
	if a.tenant() == "" || a.Secret == "" {
		return errors.New("application mode requires the tenant ID and a client secret")
	}
	tr, err := a.postToken(ctx, url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {a.ClientID},
		"client_secret": {a.Secret},
		"scope":         {"https://graph.microsoft.com/.default"},
	})
	if err != nil {
		return err
	}
	if tr.Error != "" {
		return fmt.Errorf("%s : %s", tr.Error, tr.ErrorDesc)
	}
	a.store(tr)
	return nil
}

func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func openBrowser(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
}

func (a *Auth) loginInteractive(ctx context.Context) error {
	// Local listener that receives the authorization code (PKCE)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	listeners := []net.Listener{ln}
	if ln6, err := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port)); err == nil {
		listeners = append(listeners, ln6)
	}
	redirect := fmt.Sprintf("http://localhost:%d", port)
	verifier := randomURLSafe(48)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomURLSafe(16)

	type result struct {
		code string
		err  error
	}
	ch := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("code") == "" && q.Get("error") == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var res result
		switch {
		case q.Get("error") != "":
			res.err = fmt.Errorf("%s : %s", q.Get("error"), q.Get("error_description"))
			fmt.Fprint(w, "<html><body style='font-family:Segoe UI'><h2>Authentication failed</h2><p>Please return to the application.</p></body></html>")
		case q.Get("state") != state:
			res.err = errors.New("invalid state parameter")
			fmt.Fprint(w, "<html><body>Invalid state.</body></html>")
		default:
			res.code = q.Get("code")
			fmt.Fprint(w, "<html><body style='font-family:Segoe UI'><h2>Signed in successfully</h2><p>You can close this tab and return to the application.</p></body></html>")
		}
		select {
		case ch <- res:
		default:
		}
	})
	srv := &http.Server{Handler: mux}
	for _, l := range listeners {
		go srv.Serve(l)
	}
	defer srv.Close()

	authURL := a.endpoint("authorize") + "?" + url.Values{
		"client_id":             {a.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirect},
		"response_mode":         {"query"},
		"scope":                 {a.scopes()},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"prompt":                {"select_account"},
	}.Encode()
	if a.Logf != nil {
		a.Logf("Opening the browser for sign-in…")
	}
	if err := openBrowser(authURL); err != nil {
		return fmt.Errorf("cannot open the browser: %v", err)
	}

	ctx2, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var res result
	select {
	case res = <-ch:
	case <-ctx2.Done():
		return errors.New("sign-in timed out (5 min)")
	}
	if res.err != nil {
		return res.err
	}
	tr, err := a.postToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {a.ClientID},
		"code":          {res.code},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
		"scope":         {a.scopes()},
	})
	if err != nil {
		return err
	}
	if tr.Error != "" {
		return fmt.Errorf("%s : %s", tr.Error, tr.ErrorDesc)
	}
	a.store(tr)
	return nil
}

func (a *Auth) loginDevice(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, "POST", a.endpoint("devicecode"),
		strings.NewReader(url.Values{"client_id": {a.ClientID}, "scope": {a.scopes()}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Message         string `json:"message"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	err = json.NewDecoder(resp.Body).Decode(&dc)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if dc.Error != "" {
		return fmt.Errorf("%s : %s", dc.Error, dc.ErrorDesc)
	}
	if a.OnDeviceCode != nil {
		a.OnDeviceCode(dc.Message, dc.UserCode, dc.VerificationURI)
	}
	_ = openBrowser(dc.VerificationURI)
	interval := time.Duration(dc.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		tr, err := a.postToken(ctx, url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"client_id":   {a.ClientID},
			"device_code": {dc.DeviceCode},
		})
		if err != nil {
			continue
		}
		switch tr.Error {
		case "":
			a.store(tr)
			return nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		default:
			return fmt.Errorf("%s : %s", tr.Error, tr.ErrorDesc)
		}
	}
	return errors.New("device code expired")
}

// Token returns a valid access token, renewing it when needed.
func (a *Auth) Token(ctx context.Context, force bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !force && a.access != "" && time.Until(a.expiry) > 5*time.Minute {
		return a.access, nil
	}
	if a.Mode == AuthAppSecret {
		if err := a.loginApp(ctx); err != nil {
			return "", err
		}
		return a.access, nil
	}
	if a.refresh == "" {
		return "", errors.New("session expired: please sign in again")
	}
	var lastErr error
	for i := 0; i < 5; i++ {
		tr, err := a.postToken(ctx, url.Values{
			"grant_type":    {"refresh_token"},
			"client_id":     {a.ClientID},
			"refresh_token": {a.refresh},
			"scope":         {a.scopes()},
		})
		if err == nil && tr.Error == "" {
			a.store(tr)
			return a.access, nil
		}
		if err == nil {
			lastErr = fmt.Errorf("%s : %s", tr.Error, tr.ErrorDesc)
			if tr.Error == "invalid_grant" {
				break
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(i+1) * 5 * time.Second):
		}
	}
	return "", fmt.Errorf("cannot renew the access token: %v", lastErr)
}
