package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/storage"
)

type adminUserPasswordTest struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Password string `json:"password"`
}

// TestCreateAdminUserGeneratesThePassword covers the request the admin panel
// sends: no password, because MCM generates one and shows it once.
func TestCreateAdminUserGeneratesThePassword(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
	token := loginAs(t, app, "admin", "secret")

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPost, "/api/v1/admin-users", `{"username":"bob","role":"operator"}`, token)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var created adminUserPasswordTest
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if len(created.Password) < 20 || created.Role != "operator" {
		t.Fatalf("created = %#v, want an operator with a generated password", created)
	}
	loginAs(t, app, "bob", created.Password)
}

func TestCreateAdminUserDoesNotEchoAChosenPassword(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPost, "/api/v1/admin-users", `{"username":"bob","password":"chosen-password","role":"operator"}`, loginAs(t, app, "admin", "secret"))))
	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["password"]; rec.Code != http.StatusCreated || ok {
		t.Fatalf("create = %d %v, want 201 without a password", rec.Code, body)
	}
}

func TestResetAdminUserPassword(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
	bob := seedAdminUserWithRole(t, store, "bob", "old-password", auth.RoleAuditor)
	token := loginAs(t, app, "admin", "secret")

	reset := func(id int64) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPost, "/api/v1/admin-users/"+strconv.FormatInt(id, 10)+"/reset-password", "", token)))
		return rec
	}
	rec := reset(bob.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var updated adminUserPasswordTest
	if err := json.NewDecoder(rec.Body).Decode(&updated); err != nil {
		t.Fatal(err)
	}
	if updated.Username != "bob" || updated.Role != "auditor" || len(updated.Password) < 20 {
		t.Fatalf("reset returned %#v", updated)
	}
	loginAs(t, app, "bob", updated.Password)

	stored, err := store.GetAdminUserByID(context.Background(), bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if match, _ := auth.VerifyPassword(stored.PasswordHash, "old-password"); match {
		t.Fatal("the old password still works")
	}
	if missing := reset(9999); missing.Code != http.StatusNotFound {
		t.Fatalf("reset of a missing user = %d, want 404", missing.Code)
	}
}

// TestRecentMFARequiredForAdminUserChanges pins that a bearer token alone
// cannot manage operators: whoever holds a stolen one could otherwise create
// an administrator, enroll MFA on it and mint proofs for every other gate.
func TestRecentMFARequiredForAdminUserChanges(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
	bob := seedAdminUserWithRole(t, store, "bob", "old-password", auth.RoleOperator)
	token := loginAs(t, app, "admin", "secret")
	bobPath := "/api/v1/admin-users/" + strconv.FormatInt(bob.ID, 10)

	for _, tt := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/admin-users", `{"username":"eve","password":"eve-password","role":"admin"}`},
		{http.MethodPut, bobPath, `{"username":"bob","password":"eve-password","role":"admin"}`},
		{http.MethodPost, bobPath + "/reset-password", ""},
		{http.MethodDelete, bobPath, ""},
	} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, authedRequest(tt.method, tt.path, tt.body, token))
		if rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"recent MFA verification required\",\"code\":\"mfa_required\"}\n" {
			t.Errorf("%s %s = %d %s, want the recent MFA refusal", tt.method, tt.path, rec.Code, rec.Body.String())
		}
	}

	users, err := store.ListAdminUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var unchanged *storage.AdminUser
	for i := range users {
		if users[i].Username == "bob" {
			unchanged = &users[i]
		}
	}
	if len(users) != 2 || unchanged == nil || unchanged.Role != "operator" || unchanged.PasswordHash != bob.PasswordHash {
		t.Fatalf("a refused request changed the operators: %#v", users)
	}
}
