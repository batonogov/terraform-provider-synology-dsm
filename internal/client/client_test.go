package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestClient_Login(t *testing.T) {
	sid := "test-session-id-123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("method") == "login" {
			resp := APIResponse{
				Success: true,
				Data:    json.RawMessage(`{"sid":"` + sid + `"}`),
			}
			json.NewEncoder(w).Encode(resp)
			return
		}
		if r.URL.Query().Get("method") == "logout" {
			json.NewEncoder(w).Encode(APIResponse{Success: true})
			return
		}
		resp := APIResponse{Success: false, Error: &APIError{Code: 101}}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(server.URL, "admin", "password", false)

	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	if gotSid, _ := client.session(); gotSid != sid {
		t.Errorf("expected sessionID %q, got %q", sid, gotSid)
	}

	if err := client.Logout(context.Background()); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	if gotSid, _ := client.session(); gotSid != "" {
		t.Errorf("expected empty sessionID after logout, got %q", gotSid)
	}
}

func TestClient_LoginFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := APIResponse{Success: false, Error: &APIError{Code: 400}}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(server.URL, "admin", "wrong", false)

	if err := client.Login(context.Background()); err == nil {
		t.Fatal("expected login to fail, got nil error")
	}
}

func TestClient_DoAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api") == "SYNO.Core.User" && r.URL.Query().Get("method") == "list" {
			data := `{"users":[{"name":"admin","uid":1024}],"total":1}`
			resp := APIResponse{Success: true, Data: json.RawMessage(data)}
			json.NewEncoder(w).Encode(resp)
			return
		}
		resp := APIResponse{Success: false, Error: &APIError{Code: 102}}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(server.URL, "admin", "password", false)
	client.setSession("test-sid", "")

	data, err := client.DoAPI(context.Background(), "SYNO.Core.User", "1", "list", nil)
	if err != nil {
		t.Fatalf("DoAPI failed: %v", err)
	}

	var result struct {
		Users []struct {
			Name string `json:"name"`
		} `json:"users"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("parse response: %v", err)
	}

	if result.Total != 1 {
		t.Errorf("expected total 1, got %d", result.Total)
	}
	if len(result.Users) != 1 || result.Users[0].Name != "admin" {
		t.Errorf("unexpected users: %+v", result.Users)
	}
}

func TestNewClient_InsecureTLS(t *testing.T) {
	client := NewClient("https://diskstation:5001", "admin", "pass", true)
	if client.baseURL != "https://diskstation:5001" {
		t.Errorf("expected baseURL to be preserved, got %q", client.baseURL)
	}
}

func TestClient_DoAPIPost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("expected Content-Type application/x-www-form-urlencoded, got %s", ct)
		}

		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))

		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}

		if r.FormValue("api") != "SYNO.Core.Share" {
			t.Errorf("expected api SYNO.Core.Share, got %s", r.FormValue("api"))
		}
		if r.FormValue("method") != "create" {
			t.Errorf("expected method create, got %s", r.FormValue("method"))
		}
		if r.FormValue("name") != "test-folder" {
			t.Errorf("expected name test-folder, got %s", r.FormValue("name"))
		}

		data := `{"name":"test-folder"}`
		resp := APIResponse{Success: true, Data: json.RawMessage(data)}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(server.URL, "admin", "password", false)
	client.setSession("test-sid", "")

	params := url.Values{}
	params.Set("name", "test-folder")
	params.Set("shareinfo", `{"name":"test-folder","vol_path":"/volume1"}`)

	data, err := client.DoAPIPost(context.Background(), "SYNO.Core.Share", "1", "create", params)
	if err != nil {
		t.Fatalf("DoAPIPost failed: %v", err)
	}

	var result struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if result.Name != "test-folder" {
		t.Errorf("expected name test-folder, got %s", result.Name)
	}
}

func TestIsTransientError(t *testing.T) {
	tests := []struct {
		err  string
		want bool
	}{
		{"connection refused", true},
		{"timeout reading body", true},
		{"temporary failure", true},
		{"unexpected EOF", true},
		{"invalid credentials", false},
		{"api error 400", false},
	}
	for _, tt := range tests {
		got := isTransientError(fmt.Errorf("%s", tt.err))
		if got != tt.want {
			t.Errorf("isTransientError(%q) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// TestRequestErrorsCarryNoSessionCredentials is issue #154: a transport error
// arrives as a *url.Error quoting the full request URL, and on this client the
// query carries SynoToken and _sid — a working DSM session until the session
// ends. The error lands in terminal scrollback and CI logs, so it must name
// the API but never the credentials.
func TestRequestErrorsCarryNoSessionCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	c := NewClientWithTimeout(server.URL, "admin", "correct horse battery staple", false, 40*time.Millisecond)
	c.setSession("test-sid-123", "test-token-456")

	_, err := c.DoAPIPost(context.Background(), "SYNO.Docker.Project", "1", "build", nil)
	if !IsTimeoutError(err) {
		t.Fatalf("want a timeout error, got: %v", err)
	}
	msg := err.Error()
	for _, secret := range []string{"test-sid-123", "test-token-456", "correct horse battery staple"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("error message carries a credential: %s", msg)
		}
	}
	if !strings.Contains(msg, "_sid=REDACTED") || !strings.Contains(msg, "SynoToken=REDACTED") {
		t.Fatalf("the query should stay readable with values redacted: %s", msg)
	}
}

// A login carries the account password, so a failed one must not quote it. The
// credentials travel in the request body, which keeps them out of the URL that
// *url.Error prints.
func TestLoginErrorsCarryNoPassword(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	c := NewClientWithTimeout(server.URL, "admin", "correct horse battery staple", false, 40*time.Millisecond)

	err := c.Login(context.Background())
	if err == nil || !IsTimeoutError(err) {
		t.Fatalf("want a timeout error, got: %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "correct horse battery staple") {
		t.Fatalf("login error message carries the password: %s", msg)
	}
	if strings.Contains(msg, "passwd") {
		t.Fatalf("the login URL carries a password parameter: %s", msg)
	}
}

// The streaming action path builds its own request with the session in the
// query; a refused connection quotes the whole URL in the error.
func TestStreamingActionErrorsCarryNoSessionCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	server.Close() // nothing listens: the request fails fast with the URL quoted

	c := NewClient(server.URL, "admin", "password", false)
	c.setSession("test-sid-123", "test-token-456")

	_, err := c.streamContainerProjectAction(context.Background(), "project-uuid", "build_stream")
	if err == nil {
		t.Fatal("want an error from the dead endpoint")
	}
	msg := err.Error()
	if strings.Contains(msg, "test-sid-123") || strings.Contains(msg, "test-token-456") {
		t.Fatalf("streaming error message carries a session credential: %s", msg)
	}
	if !strings.Contains(msg, "_sid=REDACTED") {
		t.Fatalf("the streaming query should stay readable with values redacted: %s", msg)
	}
}
