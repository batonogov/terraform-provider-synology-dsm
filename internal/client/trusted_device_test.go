package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

const (
	testDeviceName = "terraform"
	testDeviceID   = "device-id-that-replaces-the-second-factor"
)

// twoFactorDSM is a DSM account with two-factor authentication: a login is
// refused with 403 unless it names a device DSM trusts. The first list call of
// each server answers 119, so a test also covers the re-login.
type twoFactorDSM struct {
	*httptest.Server

	mu       sync.Mutex
	logins   int
	problems []string
	expired  bool
}

func newTwoFactorDSM(t *testing.T) *twoFactorDSM {
	t.Helper()
	d := &twoFactorDSM{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		_ = r.ParseForm()

		if r.Form.Get("method") != "login" {
			if !d.expired {
				d.expired = true
				_ = json.NewEncoder(w).Encode(APIResponse{Error: &APIError{Code: 119}})
				return
			}
			_ = json.NewEncoder(w).Encode(APIResponse{Success: true, Data: json.RawMessage(`{"users":[]}`)})
			return
		}

		d.logins++
		if r.Method != http.MethodPost {
			d.problems = append(d.problems, "login sent as "+r.Method)
		}
		if r.URL.RawQuery != "" {
			d.problems = append(d.problems, "login has a query string: "+r.URL.RawQuery)
		}
		if r.PostForm.Get("device_name") != testDeviceName || r.PostForm.Get("device_id") != testDeviceID {
			_ = json.NewEncoder(w).Encode(APIResponse{Error: &APIError{Code: 403}})
			return
		}
		_ = json.NewEncoder(w).Encode(APIResponse{
			Success: true,
			Data:    json.RawMessage(`{"sid":"secret-sid","synotoken":"secret-token","device_id":"` + testDeviceID + `"}`),
		})
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *twoFactorDSM) check(t *testing.T, wantLogins int) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.logins != wantLogins {
		t.Errorf("got %d logins, want %d", d.logins, wantLogins)
	}
	for _, p := range d.problems {
		t.Error(p)
	}
}

// TestClient_Login_TrustedDevice covers both sign-ins a run can make: the first
// one, and the re-login after DSM drops the session, which is where a one-time
// code would already be spent.
func TestClient_Login_TrustedDevice(t *testing.T) {
	d := newTwoFactorDSM(t)
	c := NewClient(d.URL, "admin", "password", false)
	c.SetTrustedDevice(testDeviceName, testDeviceID)

	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("login as a trusted device: %v", err)
	}
	if _, err := c.DoAPI(context.Background(), "SYNO.Core.User", "1", "list", nil); err != nil {
		t.Fatalf("call after the session expired: %v", err)
	}
	d.check(t, 2)
}

func TestClient_Login_TwoFactorWithoutTrustedDevice(t *testing.T) {
	d := newTwoFactorDSM(t)
	c := NewClient(d.URL, "admin", "password", false)

	if err := c.Login(context.Background()); !IsAPIError(err, 403) {
		t.Fatalf("want error 403, got: %v", err)
	}
	d.check(t, 1)
}

// TestClient_Login_SendsNoDeviceByDefault keeps the request of everyone without
// two-factor authentication as it was.
func TestClient_Login_SendsNoDeviceByDefault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		for _, param := range []string{"device_name", "device_id", "enable_device_token", "otp_code"} {
			if r.Form.Has(param) {
				t.Errorf("login sends %s although no trusted device is configured", param)
			}
		}
		_ = json.NewEncoder(w).Encode(APIResponse{Success: true, Data: json.RawMessage(`{"sid":"s"}`)})
	}))
	defer server.Close()

	if err := NewClient(server.URL, "admin", "password", false).Login(context.Background()); err != nil {
		t.Fatalf("login: %v", err)
	}
}

// TestClient_Login_LogsNoCredentials reads the debug log of a login. The answer
// carries a session and the device id, and people paste these logs into issues.
func TestClient_Login_LogsNoCredentials(t *testing.T) {
	d := newTwoFactorDSM(t)
	c := NewClient(d.URL, "admin", "correct horse battery staple", false)
	c.SetTrustedDevice(testDeviceName, testDeviceID)

	var log bytes.Buffer
	if err := c.Login(tflogtest.RootLogger(context.Background(), &log)); err != nil {
		t.Fatalf("login: %v", err)
	}
	if !strings.Contains(log.String(), "DSM response") {
		t.Fatalf("the login was not logged at all:\n%s", log.String())
	}
	for _, secret := range []string{"correct horse battery staple", testDeviceID, "secret-sid", "secret-token"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("the debug log carries %q:\n%s", secret, log.String())
		}
	}
}
