package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"nhooyr.io/websocket"

	"github.com/fgjcarlos/mcm/internal/auth"
)

func requestStatus(app *App, method, path, body, token string) int {
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, authedRequest(method, path, body, token))
	return rec.Code
}

func TestLogoutEndsOnlyItsOwnSession(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "vera", "vera-password", auth.RoleViewer)
	first, second := loginAs(t, app, "vera", "vera-password"), loginAs(t, app, "vera", "vera-password")

	if got := requestStatus(app, http.MethodPost, "/api/v1/auth/logout", "", first); got != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", got)
	}
	if got := requestStatus(app, http.MethodGet, "/api/v1/auth/me", "", first); got != http.StatusUnauthorized {
		t.Errorf("the token still works after logout: status %d", got)
	}
	if got := requestStatus(app, http.MethodGet, "/api/v1/auth/me", "", second); got != http.StatusOK {
		t.Errorf("logout ended another session: status %d", got)
	}
}

func TestNewPasswordEndsTheOtherSessions(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	admin := seedAdminUserWithRole(t, store, "root", "secret", auth.RoleAdmin)
	bob := seedAdminUserWithRole(t, store, "bob", "bob-password", auth.RoleOperator)
	acting, other := loginAs(t, app, "root", "secret"), loginAs(t, app, "root", "secret")
	bobs := loginAs(t, app, "bob", "bob-password")

	do := func(method, path, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(method, path, body, acting)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, path, rec.Code, rec.Body.String())
		}
	}
	do(http.MethodPost, fmt.Sprintf("/api/v1/admin-users/%d/reset-password", bob.ID), "")
	if got := requestStatus(app, http.MethodGet, "/api/v1/auth/me", "", bobs); got != http.StatusUnauthorized {
		t.Errorf("the session outlived the password reset: status %d", got)
	}

	do(http.MethodPut, fmt.Sprintf("/api/v1/admin-users/%d", admin.ID), `{"username":"root","password":"new-root-password","role":"admin"}`)
	if got := requestStatus(app, http.MethodGet, "/api/v1/auth/me", "", acting); got != http.StatusOK {
		t.Errorf("changing your own password signed you out: status %d", got)
	}
	if got := requestStatus(app, http.MethodGet, "/api/v1/auth/me", "", other); got != http.StatusUnauthorized {
		t.Errorf("another session outlived the password change: status %d", got)
	}

	// A sign-in that was waiting for its MFA code started with the old
	// password; one started with the new password works.
	stored, err := store.GetAdminUserByID(context.Background(), admin.ID)
	if err != nil {
		t.Fatalf("GetAdminUserByID: %v", err)
	}
	now := app.now().Add(30 * time.Second)
	app.now = func() time.Time { return now }
	code, err := totp.GenerateCode(stored.MFASecret, now)
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	for version, want := range map[int64]int{0: http.StatusUnauthorized, stored.SessionVersion: http.StatusOK} {
		challenge, err := app.tokens.IssueMFAChallenge(admin.ID, "root", version, time.Minute, now)
		if err != nil {
			t.Fatalf("IssueMFAChallenge: %v", err)
		}
		if got := requestStatus(app, http.MethodPost, "/api/v1/auth/login/mfa", fmt.Sprintf(`{"mfa_challenge":%q,"code":%q}`, challenge, code), ""); got != want {
			t.Errorf("MFA step of a sign-in with version %d = %d, want %d", version, got, want)
		}
	}
}

func TestAdminPasswordsFollowTheSetupRules(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "root", "secret", auth.RoleAdmin)
	bob := seedAdminUserWithRole(t, store, "bob-the-operator", "bob-password", auth.RoleOperator)
	token := loginAs(t, app, "root", "secret")
	for _, password := range []string{"x", "changeme", "bob-the-operator"} {
		body := fmt.Sprintf(`{"username":"bob-the-operator","password":%q,"role":"operator"}`, password)
		for method, path := range map[string]string{http.MethodPost: "/api/v1/admin-users", http.MethodPut: fmt.Sprintf("/api/v1/admin-users/%d", bob.ID)} {
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(method, path, body, token)))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s with password %q = %d, want 400", method, password, rec.Code)
			}
		}
	}
	loginAs(t, app, "bob-the-operator", "bob-password")
}

// readUntilClosed drains the stream and returns the status it was closed with.
func readUntilClosed(conn *websocket.Conn) websocket.StatusCode {
	ctx, cancel := context.WithTimeout(context.Background(), streamTestTimeout)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// streamTestTimeout bounds each wait on its own. The logins between them take
// seconds under the race detector and must not use it up.
const streamTestTimeout = 30 * time.Second

func TestEventStreamClosesWhenTheSessionEnds(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)
	seedAdminUserWithRole(t, store, "root", "secret", auth.RoleAdmin)
	bob := seedAdminUserWithRole(t, store, "bob", "bob-password", auth.RoleOperator)
	root := loginAs(t, app, "root", "secret")

	open := func(token string) *websocket.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), streamTestTimeout)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, server.URL+"/api/v1/broker/events", &websocket.DialOptions{Subprotocols: []string{webSocketSubprotocol, webSocketBearerPrefix + token}})
		if err != nil {
			t.Fatalf("open the stream: %v", err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("read the first event: %v", err)
		}
		return conn
	}
	wantClosed := func(name string, conn *websocket.Conn) {
		t.Helper()
		if got := readUntilClosed(conn); got != websocket.StatusPolicyViolation {
			t.Errorf("%s: close status = %d, want %d", name, got, websocket.StatusPolicyViolation)
		}
	}

	conn := open(loginAs(t, app, "bob", "bob-password"))
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPut, fmt.Sprintf("/api/v1/admin-users/%d", bob.ID), `{"username":"bob","role":"viewer"}`, root)))
	if rec.Code != http.StatusOK {
		t.Fatalf("change the role: %d %s", rec.Code, rec.Body.String())
	}
	wantClosed("role change", conn)

	token := loginAs(t, app, "bob", "bob-password")
	conn = open(token)
	if got := requestStatus(app, http.MethodPost, "/api/v1/auth/logout", "", token); got != http.StatusNoContent {
		t.Fatalf("logout status = %d", got)
	}
	wantClosed("logout", conn)

	// The token of an hour was issued almost an hour ago.
	short, _, err := app.tokens.Issue(bob.ID, "bob", auth.RoleViewer, 0, app.now().UTC().Add(-time.Hour+2*time.Second))
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	wantClosed("expiry", open(short))
}
