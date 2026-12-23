package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/storage"
	"github.com/pquerna/otp/totp"
)

func serve(app *App, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func loginRequestFor(username, password string) *http.Request {
	body, _ := json.Marshal(loginRequest{Username: username, Password: password})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// TestMFASetupRequiresTheAccountPassword pins that a bearer token alone
// cannot enroll a second factor: whoever holds a stolen token would
// otherwise own the recent-MFA proof every apply asks for.
func TestMFASetupRequiresTheAccountPassword(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	token := loginAsSeededUser(t, app, store, "admin", "secret-password")

	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"no body":        {"", http.StatusBadRequest},
		"empty password": {`{"password":""}`, http.StatusBadRequest},
		"wrong password": {`{"password":"nope"}`, http.StatusUnauthorized},
	} {
		rec := serve(app, authedRequest(http.MethodPost, "/api/v1/auth/mfa/setup", tc.body, token))
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d, body = %s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
	user, err := store.GetAdminUserByUsername(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if user.MFASecret != "" {
		t.Fatal("a rejected setup stored a pending secret")
	}
}

// TestMFASetupDoesNotReplaceAnActiveEnrollment pins that setup leaves an
// active second factor untouched, even with the right password.
func TestMFASetupDoesNotReplaceAnActiveEnrollment(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	token := loginAsSeededUser(t, app, store, "admin", "secret-password")
	secret, _ := enrollAndEnableMFA(t, app, "secret-password", "admin")

	rec := serve(app, authedRequest(http.MethodPost, "/api/v1/auth/mfa/setup", `{"password":"secret-password"}`, token))
	if rec.Code != http.StatusConflict {
		t.Errorf("setup status = %d, want 409, body = %s", rec.Code, rec.Body.String())
	}
	user, err := store.GetAdminUserByUsername(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if !user.MFAEnabled || user.MFASecret != secret {
		t.Fatalf("the active enrollment changed: enabled=%v same secret=%v", user.MFAEnabled, user.MFASecret == secret)
	}
	codes, err := store.UnusedRecoveryCodeHashes(t.Context(), user.ID)
	if err != nil || len(codes) != recoveryCodeCount {
		t.Fatalf("recovery codes = %d (%v), want %d", len(codes), err, recoveryCodeCount)
	}
}

// TestMFAPasswordChecksShareTheLoginLockout pins that the password prompts of
// the MFA endpoints are not an unlimited password oracle for a stolen token.
func TestMFAPasswordChecksShareTheLoginLockout(t *testing.T) {
	for name, endpoint := range map[string]struct{ method, path string }{
		"setup":   {http.MethodPost, "/api/v1/auth/mfa/setup"},
		"disable": {http.MethodDelete, "/api/v1/auth/mfa"},
	} {
		t.Run(name, func(t *testing.T) {
			app, store := newTestApp(t)
			t.Cleanup(func() { _ = store.Close() })
			token := loginAsSeededUser(t, app, store, "admin", "secret-password")
			for i := 0; i < app.loginMaxAttempts; i++ {
				if rec := serve(app, authedRequest(endpoint.method, endpoint.path, `{"password":"nope"}`, token)); rec.Code != http.StatusUnauthorized {
					t.Fatalf("attempt %d status = %d, want 401", i+1, rec.Code)
				}
			}
			if rec := serve(app, authedRequest(endpoint.method, endpoint.path, `{"password":"secret-password"}`, token)); rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status after the limit = %d, want 429", rec.Code)
			}
		})
	}
}

// TestLoginOfAnotherUserKeepsTheFailureCount pins that signing in with one
// account does not clear the failures of another account behind the same IP.
func TestLoginOfAnotherUserKeepsTheFailureCount(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUser(t, store, "admin", "secret-password", false)
	seedAdminUserWithRole(t, store, "viewer", "viewer-password", auth.RoleViewer)

	for i := 0; i < app.loginMaxAttempts-1; i++ {
		if rec := serve(app, loginRequestFor("admin", "wrong")); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, rec.Code)
		}
	}
	if rec := serve(app, loginRequestFor("viewer", "viewer-password")); rec.Code != http.StatusOK {
		t.Fatalf("viewer login = %d, want 200", rec.Code)
	}
	if rec := serve(app, loginRequestFor("admin", "wrong")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("last allowed attempt = %d, want 401", rec.Code)
	}
	if rec := serve(app, loginRequestFor("admin", "secret-password")); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: the viewer login reset the failures of admin", rec.Code)
	}
}

// TestLoginFailureIsRecordedAfterTheClientDisconnects pins that a client that
// drops the connection cannot keep its failed guess out of the counters.
func TestLoginFailureIsRecordedAfterTheClientDisconnects(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUser(t, store, "admin", "secret-password", false)

	ctx, cancel := context.WithCancel(t.Context())
	req := loginRequestFor("admin", "wrong").WithContext(ctx)
	cancel()
	app.recordLoginAttempt(req, "admin", false)
	app.recordSecurityFailure(req, "admin_login_failed", "invalid_credentials", "admin")
	app.recordAuditFromRequest(req, "login", "admin_user", "", "failure", nil)

	stats, err := store.CountFailedLoginAttemptsByUsername(t.Context(), "admin", app.now().Add(-time.Hour))
	if err != nil || stats.Count != 1 {
		t.Errorf("recorded failures = %d (%v), want 1", stats.Count, err)
	}
	events, err := store.ListSecurityEvents(t.Context(), storage.SecurityEventQuery{Limit: 10})
	if err != nil || len(events) != 1 {
		t.Errorf("security events = %d (%v), want 1", len(events), err)
	}

	for i := 1; i < app.loginMaxAttempts; i++ {
		app.recordLoginAttempt(req, "admin", false)
	}
	rec := httptest.NewRecorder()
	if !app.enforceLoginLockout(rec, req, "admin") || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the lockout is not enforced for a disconnected client: %d", rec.Code)
	}
}

// TestLoginLockoutFailsClosed pins that a storage error does not open the door.
func TestLoginLockoutFailsClosed(t *testing.T) {
	app, store := newTestApp(t)
	_ = store.Close()
	rec := httptest.NewRecorder()
	if !app.enforceLoginLockout(rec, loginRequestFor("admin", "x"), "admin") || rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the request stopped with 500", rec.Code)
	}
}

// TestLoginMFAIsRateLimited pins that the second login step shares the
// lockout budget, also for guesses that arrive at the same time.
func TestLoginMFAIsRateLimited(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUser(t, store, "admin", "secret-password", false)
	secret, _ := enrollAndEnableMFA(t, app, "secret-password", "admin")
	// Hashing every recovery code per wrong guess only slows the test down.
	user, err := store.GetAdminUserByUsername(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRecoveryCodes(t.Context(), user.ID); err != nil {
		t.Fatal(err)
	}

	var first loginResponse
	if err := json.NewDecoder(serve(app, loginRequestFor("admin", "secret-password")).Body).Decode(&first); err != nil || first.MFAChallenge == "" {
		t.Fatalf("no challenge: %v", err)
	}
	second := func(code string) *http.Request {
		body, _ := json.Marshal(loginMFARequest{Challenge: first.MFAChallenge, Code: code})
		return httptest.NewRequest(http.MethodPost, "/api/v1/auth/login/mfa", strings.NewReader(string(body)))
	}

	const guesses = 10
	codes := make(chan int, guesses)
	for i := 0; i < guesses; i++ {
		go func() { codes <- serve(app, second("not-a-code")).Code }()
	}
	seen := map[int]int{}
	for i := 0; i < guesses; i++ {
		seen[<-codes]++
	}
	if seen[http.StatusUnauthorized] != app.loginMaxAttempts || seen[http.StatusTooManyRequests] != guesses-app.loginMaxAttempts {
		t.Errorf("responses = %v, want %d evaluated guesses and the rest 429", seen, app.loginMaxAttempts)
	}

	code, err := totp.GenerateCode(secret, app.now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if rec := serve(app, second(code)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a valid code after the limit = %d, want 429", rec.Code)
	}
}

// TestAdoptACLSourceRefusesUnmanagedPaths pins that the adoption cannot be
// used to read other files of the host, such as the JWT secret.
func TestAdoptACLSourceRefusesUnmanagedPaths(t *testing.T) {
	app, store, aclPath := newScopedTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "op", "op-password", auth.RoleOperator)
	token := loginAs(t, app, "op", "op-password")

	dir := filepath.Dir(aclPath)
	if err := os.WriteFile(filepath.Join(dir, ".bootstrap.json"), []byte(`{"jwt_secret":"top-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]string{
		{"path": filepath.Join(dir, ".bootstrap.json")},
		{"path": aclPath + "/../.bootstrap.json"},
		{"path": "/proc/self/environ"},
		{"path": filepath.Join(dir, "acl.unknown"), "body": "topic read a\n"},
		{"path": "/etc/passwd", "body": "topic read a\n"},
	} {
		payload, _ := json.Marshal(body)
		rec := serve(app, authedRequest(http.MethodPost, "/api/v1/acls/source/adopt", string(payload), token))
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "top-secret") {
			t.Errorf("%s: status = %d, body = %s, want 400 without content", body["path"], rec.Code, rec.Body.String())
		}
	}
}

// TestAdoptACLSourceAcceptsManagedFiles pins that the broker-wide file and
// the file of a listener with scoped rules can still be adopted from disk.
func TestAdoptACLSourceAcceptsManagedFiles(t *testing.T) {
	app, store, aclPath := newScopedTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	token := loginAsSeededUser(t, app, store, "admin", "admin-password")
	if _, err := store.CreateRule(t.Context(), acl.Rule{
		Principal: "alice", TopicFilter: "a/#", Permission: acl.PermissionRead, Scope: acl.ScopeListener, ListenerID: "web",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{aclPath, aclPath + ".web"} {
		if err := os.WriteFile(path, []byte("topic read "+filepath.Base(path)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]string{"path": path})
		rec := serve(app, authedRequest(http.MethodPost, "/api/v1/acls/source/adopt", string(payload), token))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "topic read "+filepath.Base(path)) {
			t.Errorf("%s: status = %d, body = %s", path, rec.Code, rec.Body.String())
		}
	}
}
