package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/logging"
	"github.com/fgjcarlos/mcm/internal/storage"
	"github.com/pquerna/otp/totp"
)

func TestStatusEndpointReportsBrokerSnapshotAndTarget(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	observedAt := time.Date(2026, 5, 20, 10, 30, 0, 0, time.UTC)
	app.brokerEvents.Publish(BrokerEvent{Type: "broker_status", Status: "connected", ObservedAt: observedAt})
	app.brokerEvents.Publish(BrokerEvent{Type: "topic_message", Topic: "factory/line1", ObservedAt: observedAt.Add(time.Second)})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status endpoint status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp statusResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	if resp.Broker.Status != "connected" {
		t.Fatalf("broker status = %q, want connected", resp.Broker.Status)
	}
	if resp.Broker.Target.Address != "127.0.0.1:1883" {
		t.Fatalf("broker target address = %q, want 127.0.0.1:1883", resp.Broker.Target.Address)
	}
	if resp.Broker.Metrics.StatusEvents != 1 || resp.Broker.Metrics.TopicMessages != 1 {
		t.Fatalf("broker metrics = %+v, want one status event and one topic message", resp.Broker.Metrics)
	}
	if resp.Broker.Metrics.LastMessageAt == nil || !resp.Broker.Metrics.LastMessageAt.Equal(observedAt.Add(time.Second)) {
		t.Fatalf("last_message_at = %v, want %s", resp.Broker.Metrics.LastMessageAt, observedAt.Add(time.Second))
	}
}

func TestLoginSuccessAndCurrentUser(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	user := seedAdminUser(t, store, "admin", "secret-password", false)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	req.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var loginResp loginResponse
	if err := json.NewDecoder(rec.Body).Decode(&loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if loginResp.Token == "" {
		t.Fatal("login response missing token")
	}
	if loginResp.User.ID != user.ID {
		t.Fatalf("login response user id = %d, want %d", loginResp.User.ID, user.ID)
	}
	if !loginResp.ExpiresAt.After(app.now()) {
		t.Fatalf("login response expires_at = %s, want future time", loginResp.ExpiresAt)
	}

	meRec := httptest.NewRecorder()
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	app.Handler().ServeHTTP(meRec, meReq)

	if meRec.Code != http.StatusOK {
		t.Fatalf("current user status = %d, want %d, body = %s", meRec.Code, http.StatusOK, meRec.Body.String())
	}

	var meResp adminUserResponse
	if err := json.NewDecoder(meRec.Body).Decode(&meResp); err != nil {
		t.Fatalf("decode current user response: %v", err)
	}
	if meResp.Username != "admin" {
		t.Fatalf("current user username = %q, want %q", meResp.Username, "admin")
	}
}

func TestCurrentUserResponseIncludesMFAEnabled(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a user and confirm mfa_enabled starts as false.
	seedAdminUser(t, store, "admin", "secret-password", false)
	token := loginAs(t, app, "admin", "secret-password")

	getMe := func(tok string) adminUserResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /me status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp adminUserResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode /me response: %v", err)
		}
		return resp
	}

	if resp := getMe(token); resp.MFAEnabled {
		t.Fatal("/me mfa_enabled = true before enrollment, want false")
	}

	// Verify the raw JSON contains the "mfa_enabled" key.
	rawRec := httptest.NewRecorder()
	rawReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	rawReq.Header.Set("Authorization", "Bearer "+token)
	app.Handler().ServeHTTP(rawRec, rawReq)
	rawBody := rawRec.Body.String()
	if !strings.Contains(rawBody, `"mfa_enabled"`) {
		t.Fatalf("/me JSON does not contain mfa_enabled key; body = %s", rawBody)
	}

	// Enroll MFA and confirm mfa_enabled flips to true.
	secret, _ := enrollAndEnableMFA(t, app, "secret-password", "admin")

	// Re-login to get a fresh token (MFA is now required after enrollment).
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(loginRec, loginReq)
	var firstStep loginResponse
	if err := json.NewDecoder(loginRec.Body).Decode(&firstStep); err != nil {
		t.Fatalf("decode first-step login: %v", err)
	}

	code, err := totp.GenerateCode(secret, app.now().UTC())
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	stepBody, _ := json.Marshal(loginMFARequest{Challenge: firstStep.MFAChallenge, Code: code})
	mfaRec := httptest.NewRecorder()
	mfaReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login/mfa", strings.NewReader(string(stepBody)))
	mfaReq.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(mfaRec, mfaReq)
	var finalResp loginResponse
	if err := json.NewDecoder(mfaRec.Body).Decode(&finalResp); err != nil {
		t.Fatalf("decode mfa login: %v", err)
	}

	if resp := getMe(finalResp.Token); !resp.MFAEnabled {
		t.Fatal("/me mfa_enabled = false after enrollment, want true")
	}
}

func TestLoginRejectsUnknownDisabledAndWrongPasswordUsers(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "disabled-user", "secret-password", true)
	seedAdminUser(t, store, "good-user", "secret-password", false)

	tests := []struct {
		name           string
		body           string
		wantStatusCode int
		wantBody       string
	}{
		{
			name:           "unknown user",
			body:           `{"username":"missing","password":"secret-password"}`,
			wantStatusCode: http.StatusUnauthorized,
			wantBody:       "invalid credentials",
		},
		{
			name:           "disabled user",
			body:           `{"username":"disabled-user","password":"secret-password"}`,
			wantStatusCode: http.StatusUnauthorized,
			wantBody:       "user is disabled",
		},
		{
			name:           "wrong password",
			body:           `{"username":"good-user","password":"wrong-password"}`,
			wantStatusCode: http.StatusUnauthorized,
			wantBody:       "invalid credentials",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			app.Handler().ServeHTTP(rec, req)

			if rec.Code != tc.wantStatusCode {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatusCode, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("response body missing %q: %s", tc.wantBody, rec.Body.String())
			}
		})
	}
}

func TestFailedLoginCreatesSecurityEvent(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login status = %d, want %d, body = %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "admin_login_failed",
		Reason:   "invalid_credentials",
		Username: "admin",
		SourceIP: "203.0.113.9",
		Method:   http.MethodPost,
		Path:     "/api/v1/auth/login",
	})
}

func TestDisabledUserLoginCreatesSecurityEvent(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "disabled-user", "secret-password", true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"disabled-user","password":"secret-password"}`))
	req.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login status = %d, want %d, body = %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "admin_login_failed",
		Reason:   "disabled_user",
		Username: "disabled-user",
		Method:   http.MethodPost,
		Path:     "/api/v1/auth/login",
	})
}

func TestProtectedEndpointFailuresCreateSecurityEvents(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	tests := []struct {
		name       string
		authHeader string
	}{
		{name: "missing bearer"},
		{name: "invalid bearer", authHeader: "Bearer not-a-valid-token"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			app.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
			}
		})
	}

	events, err := store.ListSecurityEvents(context.Background(), storage.SecurityEventQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListSecurityEvents returned error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("security event count = %d, want 2", len(events))
	}
	if events[0].Reason != "invalid_bearer_token" || events[1].Reason != "missing_bearer_token" {
		t.Fatalf("event reasons = %q, %q; want invalid_bearer_token, missing_bearer_token", events[0].Reason, events[1].Reason)
	}
	for _, event := range events {
		if event.Category != "protected_api_access_failed" || event.Path != "/api/v1/auth/me" || event.Username != "" {
			t.Fatalf("unexpected protected failure event: %+v", event)
		}
	}
}

func TestSecurityEventsEndpointReturnsRecentEvents(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)
	failedRec := httptest.NewRecorder()
	failedReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
	failedReq.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(failedRec, failedReq)
	if failedRec.Code != http.StatusUnauthorized {
		t.Fatalf("failed login status = %d, want %d", failedRec.Code, http.StatusUnauthorized)
	}

	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want %d, body = %s", loginRec.Code, http.StatusOK, loginRec.Body.String())
	}
	var loginResp loginResponse
	if err := json.NewDecoder(loginRec.Body).Decode(&loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/security/events?limit=10", nil)
	req.Header.Set("Authorization", "Bearer "+loginResp.Token)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("security events status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Events []storage.SecurityEvent `json:"events"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode security events response: %v", err)
	}
	if len(resp.Events) != 1 || resp.Events[0].Reason != "invalid_credentials" || resp.Events[0].Username != "admin" {
		t.Fatalf("security events response = %+v, want failed admin login event", resp.Events)
	}
}

func TestProtectedEndpointsRejectUnauthenticatedRequests(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "authentication required") {
		t.Fatalf("response body missing authentication error: %s", rec.Body.String())
	}
}

func TestProtectedEndpointsRejectDisabledUserWithExistingToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	user := seedAdminUser(t, store, "admin", "secret-password", false)
	seedAdminUser(t, store, "admin-2", "secret-password", false)
	token := loginAs(t, app, "admin", "secret-password")

	_, err := store.UpdateAdminUser(context.Background(), user.ID, storage.UpdateAdminUserParams{
		Username: user.Username,
		Disabled: true,
		Role:     user.Role,
	})
	if err != nil {
		t.Fatalf("UpdateAdminUser returned error: %v", err)
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, authedRequest(http.MethodGet, "/api/v1/auth/me", "", token))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "protected_api_access_failed",
		Reason:   "inactive_user",
		Username: "admin",
		Method:   http.MethodGet,
		Path:     "/api/v1/auth/me",
	})
}

func TestCreateAdminUserStoresPasswordHash(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	loginToken := loginAsSeededUser(t, app, store, "admin", "secret-password")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin-users", strings.NewReader(`{"username":"operator","password":"new-password","disabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+loginToken)
	req.Header.Set("X-MCM-MFA", recentMFATestProof(t, app, loginToken, "secret-password"))
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create admin user status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	storedUser, err := store.GetAdminUserByUsername(context.Background(), "operator")
	if err != nil {
		t.Fatalf("GetAdminUserByUsername returned error: %v", err)
	}
	if storedUser.PasswordHash == "new-password" {
		t.Fatal("password stored in plaintext")
	}
	match, err := auth.VerifyPassword(storedUser.PasswordHash, "new-password")
	if err != nil {
		t.Fatalf("VerifyPassword returned error: %v", err)
	}
	if !match {
		t.Fatal("stored password hash does not match original password")
	}

	// The newest event is the creation; the older ones enrolled MFA.
	events, err := store.ListAuditEvents(context.Background(), storage.AuditEventQuery{Limit: 1})
	if err != nil {
		t.Fatalf("ListAuditEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d audit events, want 1", len(events))
	}
	if events[0].Actor != "admin" || events[0].Action != "admin_user.create" || events[0].ResourceType != "admin_user" || events[0].ResourceID != strconv.FormatInt(storedUser.ID, 10) || events[0].Result != "success" {
		t.Fatalf("unexpected audit event: %#v", events[0])
	}
	if strings.Contains(string(events[0].Metadata), "new-password") || strings.Contains(strings.ToLower(string(events[0].Metadata)), "password") {
		t.Fatalf("audit metadata includes password material: %s", string(events[0].Metadata))
	}
}

func TestCreateACLRuleWritesAuditEvent(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	loginToken := loginAsSeededUser(t, app, store, "admin", "secret-password")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/acls", strings.NewReader(`{"principal":"sensor-writer","topic_filter":"sensors/+/temperature","permission":"write","description":"allow test writer"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+loginToken)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create acl status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	events, err := store.ListAuditEvents(context.Background(), storage.AuditEventQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListAuditEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d audit events, want 1", len(events))
	}
	if events[0].Actor != "admin" || events[0].Action != "acl.create" || events[0].ResourceType != "acl_rule" || events[0].Result != "success" {
		t.Fatalf("unexpected acl audit event: %#v", events[0])
	}
	if !strings.Contains(string(events[0].Metadata), "sensor-writer") {
		t.Fatalf("audit metadata missing safe principal: %s", string(events[0].Metadata))
	}
}

func TestACLPrincipalPrecondition(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	token := loginAsSeededUser(t, app, store, "admin", "secret-password")
	handler := app.Handler()
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body)
		}
		return rec
	}
	const endpoint = "/api/v1/acls"
	const aliceRule = `{"principal":"alice","topic_filter":"telemetry/#","permission":"write"}`
	const bobRule = `{"principal":"bob","topic_filter":"telemetry/#","permission":"write"}`
	created := request(http.MethodPost, endpoint, aliceRule, http.StatusCreated)
	var rule acl.Rule
	if err := json.Unmarshal(created.Body.Bytes(), &rule); err != nil || rule.ID == "" {
		t.Fatalf("invalid created rule: %s (%v)", created.Body, err)
	}
	path := endpoint + "/" + rule.ID
	// The global editor can still reassign a rule without a precondition.
	request(http.MethodPut, path, bobRule, http.StatusOK)
	before := request(http.MethodGet, endpoint, "", http.StatusOK).Body.String()
	if !strings.Contains(before, `"principal":"bob"`) {
		t.Fatalf("unconditional reassignment not persisted: %s", before)
	}
	stale := `{"principal":"alice","topic_filter":"telemetry/#","permission":"read","expected_principal":"alice"}`
	updated := request(http.MethodPut, path, stale, http.StatusConflict)
	deleted := request(http.MethodDelete, path+"?expected_principal=BOB", "", http.StatusConflict)
	for _, rec := range []*httptest.ResponseRecorder{updated, deleted} {
		if got := rec.Body.String(); got != "{\"error\":\"acl principal precondition failed\"}\n" {
			t.Fatalf("unexpected conflict response: %q", got)
		}
	}
	if after := request(http.MethodGet, endpoint, "", http.StatusOK).Body.String(); after != before {
		t.Fatalf("conflict changed rule: before %s; after %s", before, after)
	}

	audit := request(http.MethodGet, "/api/v1/audit-events?limit=10", "", http.StatusOK)
	var payload struct{ Events []storage.AuditEvent }
	if err := json.Unmarshal(audit.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	failed := map[string]int{}
	for _, event := range payload.Events {
		if event.Actor == "admin" && event.ResourceType == "acl_rule" && event.ResourceID == rule.ID && event.Result == "failure" && strings.Contains(string(event.Metadata), `"reason":"acl principal precondition failed"`) {
			failed[event.Action]++
		}
	}
	if len(failed) != 2 || failed["acl.update"] != 1 || failed["acl.delete"] != 1 {
		t.Fatalf("expected one failed audit event for each mutation: %s", audit.Body)
	}

	matched := `{"principal":"alice","topic_filter":"telemetry/#","permission":"read","expected_principal":"bob"}`
	request(http.MethodPut, path, matched, http.StatusOK)
	request(http.MethodDelete, path+"?expected_principal=alice", "", http.StatusNoContent)
	request(http.MethodDelete, path+"?expected_principal=alice", "", http.StatusNotFound)
}

func TestListAuditEventsEndpointRequiresAuthAndPaginates(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.RecordAuditEvent(context.Background(), storage.CreateAuditEventParams{Actor: "admin", Action: "admin_user.create", ResourceType: "admin_user", ResourceID: "1", Result: "success"}); err != nil {
		t.Fatalf("RecordAuditEvent returned error: %v", err)
	}
	loginToken := loginAsSeededUser(t, app, store, "admin", "secret-password")

	unauthRec := httptest.NewRecorder()
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/audit-events", nil)
	app.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth audit events status = %d, want %d", unauthRec.Code, http.StatusUnauthorized)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-events?limit=1&offset=0", nil)
	req.Header.Set("Authorization", "Bearer "+loginToken)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit events status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "admin_user.create") {
		t.Fatalf("audit events response missing recorded event: %s", rec.Body.String())
	}
}

func TestJSONSchemaAPIRequiresAuthAndSupportsCRUD(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	unauthRec := httptest.NewRecorder()
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/json-schemas", nil)
	app.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth json schema status = %d, want %d", unauthRec.Code, http.StatusUnauthorized)
	}

	token := loginAsSeededUser(t, app, store, "admin", "secret-password")
	createBody := `{"name":"Temperature","topic_filter":"factory/+/temperature","schema":{"type":"object","required":["temperature"],"properties":{"temperature":{"type":"number"}}},"description":"temperature payload","enabled":true}`
	createRec := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/json-schemas", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+token)
	app.Handler().ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create json schema status = %d, want %d, body = %s", createRec.Code, http.StatusCreated, createRec.Body.String())
	}
	var created storage.JSONSchemaDefinition
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created schema: %v", err)
	}
	if created.ID == 0 || created.TopicFilter != "factory/+/temperature" {
		t.Fatalf("unexpected created schema: %#v", created)
	}

	listRec := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/json-schemas", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	app.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list json schemas status = %d, want %d, body = %s", listRec.Code, http.StatusOK, listRec.Body.String())
	}
	if !strings.Contains(listRec.Body.String(), "Temperature") {
		t.Fatalf("list response missing created schema: %s", listRec.Body.String())
	}

	updateBody := `{"name":"Temperature disabled","topic_filter":"factory/line1/temperature","schema":{"type":"object"},"enabled":false}`
	updateRec := httptest.NewRecorder()
	updateReq := httptest.NewRequest(http.MethodPut, "/api/v1/json-schemas/"+strconv.FormatInt(created.ID, 10), strings.NewReader(updateBody))
	updateReq.Header.Set("Content-Type", "application/json")
	updateReq.Header.Set("Authorization", "Bearer "+token)
	app.Handler().ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update json schema status = %d, want %d, body = %s", updateRec.Code, http.StatusOK, updateRec.Body.String())
	}

	deleteRec := httptest.NewRecorder()
	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/v1/json-schemas/"+strconv.FormatInt(created.ID, 10), nil)
	deleteReq.Header.Set("Authorization", "Bearer "+token)
	app.Handler().ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("delete json schema status = %d, want %d, body = %s", deleteRec.Code, http.StatusNoContent, deleteRec.Body.String())
	}
}

func TestTopicEventIncludesJSONSchemaValidationResult(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	_, err := store.CreateJSONSchema(context.Background(), storage.CreateJSONSchemaParams{
		Name:        "Temperature",
		TopicFilter: "factory/+/temperature",
		Schema:      json.RawMessage(`{"type":"object","required":["temperature","unit"],"properties":{"temperature":{"type":"number"},"unit":{"type":"string"}}}`),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateJSONSchema returned error: %v", err)
	}

	validEvent := app.TopicEvent("factory/line1/temperature", []byte(`{"temperature":21.5,"unit":"c"}`), 256)
	if validEvent.SchemaValidation == nil || !validEvent.SchemaValidation.Valid || validEvent.SchemaValidation.SchemaName != "Temperature" {
		t.Fatalf("valid event schema validation = %#v, want valid Temperature result", validEvent.SchemaValidation)
	}

	invalidEvent := app.TopicEvent("factory/line1/temperature", []byte(`{"temperature":"hot"}`), 256)
	if invalidEvent.SchemaValidation == nil || invalidEvent.SchemaValidation.Valid || len(invalidEvent.SchemaValidation.Errors) == 0 {
		t.Fatalf("invalid event schema validation = %#v, want bounded errors", invalidEvent.SchemaValidation)
	}

	unmatchedEvent := app.TopicEvent("factory/line1/humidity", []byte(`{"humidity":60}`), 256)
	if unmatchedEvent.SchemaValidation != nil {
		t.Fatalf("unmatched event schema validation = %#v, want nil", unmatchedEvent.SchemaValidation)
	}
}

func TestLoginRateLimitedAfterMaxFailuresFromSameIP(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)

	for i := 0; i < app.loginMaxAttempts; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, rec.Code, http.StatusUnauthorized)
		}
	}

	lockoutRec := httptest.NewRecorder()
	lockoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	lockoutReq.Header.Set("Content-Type", "application/json")
	lockoutReq.Header.Set("X-Forwarded-For", "203.0.113.10")
	app.Handler().ServeHTTP(lockoutRec, lockoutReq)

	if lockoutRec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d, body = %s", lockoutRec.Code, http.StatusTooManyRequests, lockoutRec.Body.String())
	}
	if retry := lockoutRec.Header().Get("Retry-After"); retry == "" {
		t.Fatal("Retry-After header missing on lockout response")
	}
	if got := lockoutRec.Body.String(); !strings.Contains(got, "too many login attempts") {
		t.Fatalf("response body = %s, want generic too-many-attempts message", got)
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "admin_login_rate_limited",
		Reason:   "ip_lockout",
		Username: "admin",
		SourceIP: "203.0.113.10",
		Method:   http.MethodPost,
		Path:     "/api/v1/auth/login",
	})
}

func TestLoginRateLimitedAcrossIPsForSameUsername(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)

	for i := 0; i < app.loginMaxAttempts; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.Header.Set("Content-Type", "application/json")
		// Vary the IP every attempt so per-IP counters never reach the threshold.
		req.Header.Set("X-Forwarded-For", "10.0.0."+strconv.Itoa(i+1))
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, rec.Code, http.StatusUnauthorized)
		}
	}

	lockoutRec := httptest.NewRecorder()
	lockoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	lockoutReq.Header.Set("Content-Type", "application/json")
	lockoutReq.Header.Set("X-Forwarded-For", "10.0.0.99")
	app.Handler().ServeHTTP(lockoutRec, lockoutReq)

	if lockoutRec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d, body = %s", lockoutRec.Code, http.StatusTooManyRequests, lockoutRec.Body.String())
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "admin_login_rate_limited",
		Reason:   "username_lockout",
		Username: "admin",
		SourceIP: "10.0.0.99",
		Method:   http.MethodPost,
		Path:     "/api/v1/auth/login",
	})
}

func TestLoginSucceedsUnderRateLimitThreshold(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)

	// Stay strictly below the per-IP threshold.
	for i := 0; i < app.loginMaxAttempts-1; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100.5")
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, rec.Code, http.StatusUnauthorized)
		}
	}

	successRec := httptest.NewRecorder()
	successReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	successReq.Header.Set("Content-Type", "application/json")
	successReq.Header.Set("X-Forwarded-For", "198.51.100.5")
	app.Handler().ServeHTTP(successRec, successReq)

	if successRec.Code != http.StatusOK {
		t.Fatalf("login status under threshold = %d, want %d, body = %s", successRec.Code, http.StatusOK, successRec.Body.String())
	}
}

func TestSuccessfulLoginResetsFailedAttempts(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "secret-password", false)

	for i := 0; i < app.loginMaxAttempts-1; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100.20")
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", i+1, rec.Code, http.StatusUnauthorized)
		}
	}

	successRec := httptest.NewRecorder()
	successReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`))
	successReq.Header.Set("Content-Type", "application/json")
	successReq.Header.Set("X-Forwarded-For", "198.51.100.20")
	app.Handler().ServeHTTP(successRec, successReq)
	if successRec.Code != http.StatusOK {
		t.Fatalf("success status = %d, want %d, body = %s", successRec.Code, http.StatusOK, successRec.Body.String())
	}

	statsByIP, err := store.CountFailedLoginAttemptsByIP(context.Background(), "198.51.100.20", app.now().Add(-app.loginLockoutWindow))
	if err != nil {
		t.Fatalf("CountFailedLoginAttemptsByIP: %v", err)
	}
	if statsByIP.Count != 0 {
		t.Fatalf("failed attempts by IP after success = %d, want 0", statsByIP.Count)
	}

	statsByUser, err := store.CountFailedLoginAttemptsByUsername(context.Background(), "admin", app.now().Add(-app.loginLockoutWindow))
	if err != nil {
		t.Fatalf("CountFailedLoginAttemptsByUsername: %v", err)
	}
	if statsByUser.Count != 0 {
		t.Fatalf("failed attempts by username after success = %d, want 0", statsByUser.Count)
	}
}

func TestAppReadyzChecksDatabase(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Mark the broker connected so the readiness gate focuses on the DB path.
	app.brokerEvents.Publish(BrokerEvent{Type: "broker_status", Status: "connected", ObservedAt: app.now().UTC()})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ready status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"ready"`)) {
		t.Fatalf("ready response missing status; body=%s", rec.Body.String())
	}

	if err := store.Close(); err != nil {
		t.Fatalf("store.Close returned error: %v", err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("not-ready status = %d, want %d; body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"not_ready"`)) {
		t.Fatalf("not-ready response missing status; body=%s", rec.Body.String())
	}
}

func TestAppReadyzReportsNotReadyWhenBrokerDisconnected(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Default broker status after NewBrokerEventHub is "disconnected", so no
	// Publish call is needed: the readiness gate must reject this state even
	// when the DB is healthy.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("not-ready status = %d, want %d; body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"not_ready"`)) {
		t.Fatalf("not-ready response missing status; body=%s", rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`broker unavailable`)) {
		t.Fatalf("not-ready response should report broker unavailable; body=%s", rec.Body.String())
	}
}

func TestAppLivezReturnsAlive(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/livez", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("livez status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"alive"`)) {
		t.Fatalf("livez response missing alive status; body=%s", rec.Body.String())
	}
}

func TestAppHealthzAliasReturnsOK(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"ok"`)) {
		t.Fatalf("healthz response missing ok status; body=%s", rec.Body.String())
	}
}

func TestAppLivezIsProcessOnly(t *testing.T) {
	// /livez must NOT touch DB or broker: a process that can still serve HTTP
	// must report alive even when the broker has never connected and the DB
	// is closed. Use the lightweight NewHandler so no storage is required.
	handler := NewHandler(acl.NewMemoryStore())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/livez", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("livez status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"status":"alive"`)) {
		t.Fatalf("livez response missing alive status; body=%s", rec.Body.String())
	}
}

func newTestApp(t *testing.T, mutate ...func(*config.Config)) (*App, *storage.Store) {
	t.Helper()

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "mcm.db")
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef"
	cfg.Auth.TokenTTL = "1h"
	cfg.Auth.BootstrapAdmin = config.BootstrapAdminConfig{}
	cfg.Mosquitto.Host = "127.0.0.1"
	// Tests model MCM behind a reverse proxy: trust the default httptest peer
	// (192.0.2.1) so X-Forwarded-For client IPs are honored in test requests.
	cfg.HTTP.TrustedProxies = []string{"192.0.2.1"}
	for _, apply := range mutate {
		if apply != nil {
			apply(&cfg)
		}
	}

	store, err := storage.Open(cfg.Database.Path)
	if err != nil {
		t.Fatalf("storage.Open returned error: %v", err)
	}

	app, err := New(cfg, store, logging.Discard())
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	app.now = func() time.Time { return time.Date(2026, 5, 19, 12, 0, 0, 0, time.UTC) }
	return app, store
}

func seedAdminUser(t *testing.T, store *storage.Store, username string, password string, disabled bool) storage.AdminUser {
	t.Helper()

	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}

	user, err := store.CreateAdminUser(context.Background(), storage.CreateAdminUserParams{
		Username:     username,
		PasswordHash: hash,
		Disabled:     disabled,
	})
	if err != nil {
		t.Fatalf("CreateAdminUser returned error: %v", err)
	}
	return user
}

func assertLatestSecurityEvent(t *testing.T, store *storage.Store, want storage.SecurityEvent) {
	t.Helper()

	events, err := store.ListSecurityEvents(context.Background(), storage.SecurityEventQuery{Limit: 1})
	if err != nil {
		t.Fatalf("ListSecurityEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("security event count = %d, want 1", len(events))
	}
	got := events[0]
	if got.Category != want.Category || got.Reason != want.Reason || got.Username != want.Username || got.Method != want.Method || got.Path != want.Path {
		t.Fatalf("security event = %+v, want category=%q reason=%q username=%q method=%q path=%q", got, want.Category, want.Reason, want.Username, want.Method, want.Path)
	}
	if want.SourceIP != "" && got.SourceIP != want.SourceIP {
		t.Fatalf("security event source_ip = %q, want %q", got.SourceIP, want.SourceIP)
	}
	if got.ObservedAt.IsZero() || got.CreatedAt.IsZero() {
		t.Fatalf("security event timestamps must be set: %+v", got)
	}
}

func loginAsSeededUser(t *testing.T, app *App, store *storage.Store, username string, password string) string {
	t.Helper()

	seedAdminUser(t, store, username, password, false)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var loginResp loginResponse
	if err := json.NewDecoder(rec.Body).Decode(&loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	return loginResp.Token
}

func seedAdminUserWithRole(t *testing.T, store *storage.Store, username string, password string, role auth.Role) storage.AdminUser {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}
	user, err := store.CreateAdminUser(context.Background(), storage.CreateAdminUserParams{
		Username:     username,
		PasswordHash: hash,
		Role:         string(role),
	})
	if err != nil {
		t.Fatalf("CreateAdminUser returned error: %v", err)
	}
	return user
}

func loginAs(t *testing.T, app *App, username string, password string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var loginResp loginResponse
	if err := json.NewDecoder(rec.Body).Decode(&loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	return loginResp.Token
}

func authedRequest(method, path, body, token string) *http.Request {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestRBACBootstrapAdminGetsAdminRole(t *testing.T) {
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "mcm.db")
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef"
	cfg.Auth.TokenTTL = "1h"
	cfg.Auth.BootstrapAdmin = config.BootstrapAdminConfig{Username: "boot-admin", Password: "boot-secret"}

	store, err := storage.Open(cfg.Database.Path)
	if err != nil {
		t.Fatalf("storage.Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	app, err := New(cfg, store, logging.Discard())
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := app.BootstrapAdmin(context.Background(), cfg); err != nil {
		t.Fatalf("BootstrapAdmin returned error: %v", err)
	}
	created, err := store.GetAdminUserByUsername(context.Background(), "boot-admin")
	if err != nil {
		t.Fatalf("GetAdminUserByUsername returned error: %v", err)
	}
	if created.Role != string(auth.RoleAdmin) {
		t.Fatalf("bootstrap admin role = %q, want %q", created.Role, auth.RoleAdmin)
	}
}

func TestBootstrapAdminCreatesWhenOnlyDisabledAdminsExist(t *testing.T) {
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "mcm.db")
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef"
	cfg.Auth.TokenTTL = "1h"
	cfg.Auth.BootstrapAdmin = config.BootstrapAdminConfig{Username: "boot-admin", Password: "boot-secret"}

	store, err := storage.Open(cfg.Database.Path)
	if err != nil {
		t.Fatalf("storage.Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "disabled-admin", "secret-password", true)

	app, err := New(cfg, store, logging.Discard())
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := app.BootstrapAdmin(context.Background(), cfg); err != nil {
		t.Fatalf("BootstrapAdmin returned error: %v", err)
	}

	created, err := store.GetAdminUserByUsername(context.Background(), "boot-admin")
	if err != nil {
		t.Fatalf("GetAdminUserByUsername returned error: %v", err)
	}
	if created.Disabled {
		t.Fatal("bootstrap admin should be active")
	}
}

func TestAdminEndpointsRejectDisablingLastActiveAdmin(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	admin := seedAdminUser(t, store, "admin", "secret-password", false)
	token := loginAs(t, app, "admin", "secret-password")

	rec := httptest.NewRecorder()
	body := `{"username":"admin","disabled":true,"role":"admin"}`
	req := authedRequest(http.MethodPut, "/api/v1/admin-users/"+strconv.FormatInt(admin.ID, 10), body, token)
	req.Header.Set("X-MCM-MFA", recentMFATestProof(t, app, token, "secret-password"))
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), storage.ErrLastActiveAdmin.Error()) {
		t.Fatalf("response body = %s, want %q", rec.Body.String(), storage.ErrLastActiveAdmin.Error())
	}
}

func TestAdminEndpointsRejectDeletingLastActiveAdmin(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	admin := seedAdminUser(t, store, "admin", "secret-password", false)
	token := loginAs(t, app, "admin", "secret-password")

	rec := httptest.NewRecorder()
	req := authedRequest(http.MethodDelete, "/api/v1/admin-users/"+strconv.FormatInt(admin.ID, 10), "", token)
	req.Header.Set("X-MCM-MFA", recentMFATestProof(t, app, token, "secret-password"))
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), storage.ErrLastActiveAdmin.Error()) {
		t.Fatalf("response body = %s, want %q", rec.Body.String(), storage.ErrLastActiveAdmin.Error())
	}
}

func TestRBACLoginResponseIncludesRole(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUserWithRole(t, store, "ops", "secret-password", auth.RoleOperator)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"ops","password":"secret-password"}`))
	req.Header.Set("Content-Type", "application/json")
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp loginResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if resp.User.Role != string(auth.RoleOperator) {
		t.Fatalf("login response role = %q, want %q", resp.User.Role, auth.RoleOperator)
	}
}

func TestRBACViewerCannotMutateResources(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUserWithRole(t, store, "view", "secret-password", auth.RoleViewer)
	token := loginAs(t, app, "view", "secret-password")

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"create acl", http.MethodPost, "/api/v1/acls", `{"principal":"p","topic_filter":"t","permission":"read"}`},
		{"create json schema", http.MethodPost, "/api/v1/json-schemas", `{"name":"x","topic_filter":"t","schema":{},"enabled":true}`},
		{"create admin user", http.MethodPost, "/api/v1/admin-users", `{"username":"x","password":"secret-password"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, authedRequest(tc.method, tc.path, tc.body, token))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusForbidden, rec.Body.String())
			}
		})
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "protected_api_access_denied",
		Reason:   "insufficient_role",
		Username: "view",
		Method:   http.MethodPost,
		Path:     "/api/v1/admin-users",
	})
}

func TestRBACAuditorCanReadAuditAndSecurity(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUserWithRole(t, store, "audit", "secret-password", auth.RoleAuditor)
	token := loginAs(t, app, "audit", "secret-password")

	for _, path := range []string{"/api/v1/audit-events", "/api/v1/security/events", "/api/v1/acls", "/api/v1/admin-users"} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, authedRequest(http.MethodGet, path, "", token))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want %d, body = %s", path, rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	// Auditor must still be denied for mutating endpoints.
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, authedRequest(http.MethodPost, "/api/v1/acls", `{"principal":"p","topic_filter":"t","permission":"read"}`, token))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("auditor POST /api/v1/acls status = %d, want %d, body = %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}

func TestRBACOperatorCanManageMQTTButNotAdminUsers(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUserWithRole(t, store, "ops", "secret-password", auth.RoleOperator)
	token := loginAs(t, app, "ops", "secret-password")

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, authedRequest(http.MethodPost, "/api/v1/acls", `{"principal":"sensor-writer","topic_filter":"sensors/+/temperature","permission":"write"}`, token))
	if rec.Code != http.StatusCreated {
		t.Fatalf("operator POST /api/v1/acls status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	denyRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(denyRec, authedRequest(http.MethodPost, "/api/v1/admin-users", `{"username":"extra","password":"secret-password"}`, token))
	if denyRec.Code != http.StatusForbidden {
		t.Fatalf("operator POST /api/v1/admin-users status = %d, want %d, body = %s", denyRec.Code, http.StatusForbidden, denyRec.Body.String())
	}
}

func TestHandleGetAdminUserWithValidID(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Seed admin user
	seedAdminUser(t, store, "admin", "admin-password", false)
	token := loginAs(t, app, "admin", "admin-password")

	// Create another user to test
	user := seedAdminUser(t, store, "testuser", "secret", false)

	// GET the user
	rec := httptest.NewRecorder()
	req := authedRequest(http.MethodGet, "/api/v1/admin-users/"+strconv.FormatInt(user.ID, 10), "", token)
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get admin user status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp adminUserResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Username != "testuser" {
		t.Fatalf("get admin user username = %q, want testuser", resp.Username)
	}
	if resp.ID != user.ID {
		t.Fatalf("get admin user id = %d, want %d", resp.ID, user.ID)
	}
}

func TestHandleGetAdminUserNonExistentID(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Seed admin user
	seedAdminUser(t, store, "admin", "admin-password", false)
	token := loginAs(t, app, "admin", "admin-password")

	// GET non-existent user
	rec := httptest.NewRecorder()
	req := authedRequest(http.MethodGet, "/api/v1/admin-users/99999", "", token)
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("get non-existent user status = %d, want %d, body = %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp errorResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error != "admin user not found" {
		t.Fatalf("get non-existent user error = %q, want admin user not found", resp.Error)
	}
}

func TestHandleGetAdminUserForbiddenForNonAdmin(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Seed admin user
	admin := seedAdminUser(t, store, "admin", "admin-password", false)

	// Seed non-auditor user (viewer - lowest role)
	seedAdminUserWithRole(t, store, "viewer-user", "secret", auth.RoleViewer)
	token := loginAs(t, app, "viewer-user", "secret")

	// Viewer should not be able to GET admin users (requires auditor role or higher)
	rec := httptest.NewRecorder()
	req := authedRequest(http.MethodGet, "/api/v1/admin-users/"+strconv.FormatInt(admin.ID, 10), "", token)
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("get admin user as viewer status = %d, want %d, body = %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}

// optionalAuthProbeHandler is a stub handler that records whether
// currentUserContextKey was present in the request context after the
// optionalAuth middleware ran. It is used by the TestOptionalAuth*
// tests to exercise the middleware directly (not through app.Handler(),
// which routes registered endpoints that may or may not call optionalAuth).
func optionalAuthProbeHandler() (http.Handler, *bool, *string) {
	var sawClaims bool
	var username string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := currentUserFromContext(r.Context())
		sawClaims = ok
		if ok {
			username = claims.Username
		}
		w.WriteHeader(http.StatusOK)
	})
	return h, &sawClaims, &username
}

func TestOptionalAuthWithValidToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "admin-password", false)
	token := loginAs(t, app, "admin", "admin-password")

	next, sawClaims, capturedUsername := optionalAuthProbeHandler()
	handler := app.optionalAuth(next)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("optionalAuth with valid token status = %d, want %d, body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !*sawClaims {
		t.Fatal("optionalAuth did not set claims on context with valid token")
	}
	if *capturedUsername != "admin" {
		t.Fatalf("claims username = %q, want admin", *capturedUsername)
	}
}

func TestOptionalAuthWithInvalidToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	next, sawClaims, _ := optionalAuthProbeHandler()
	handler := app.optionalAuth(next)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("Authorization", "Bearer invalid.token.here")
	handler.ServeHTTP(rec, req)

	// optionalAuth must not block; it should call the next handler regardless.
	if rec.Code != http.StatusOK {
		t.Fatalf("optionalAuth with invalid token status = %d, want %d (must not block)", rec.Code, http.StatusOK)
	}
	if *sawClaims {
		t.Fatal("optionalAuth set claims on context with invalid token — should not")
	}
}

func TestOptionalAuthWithNoToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	next, sawClaims, _ := optionalAuthProbeHandler()
	handler := app.optionalAuth(next)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("optionalAuth with no token status = %d, want %d", rec.Code, http.StatusOK)
	}
	if *sawClaims {
		t.Fatal("optionalAuth set claims on context with no token — should not")
	}
}

func TestOptionalAuthWithMalformedAuthHeader(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	next, sawClaims, _ := optionalAuthProbeHandler()
	handler := app.optionalAuth(next)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("Authorization", "InvalidFormat token")
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("optionalAuth with malformed header status = %d, want %d", rec.Code, http.StatusOK)
	}
	if *sawClaims {
		t.Fatal("optionalAuth set claims on context with malformed header — should not")
	}
}

func TestOptionalAuthWithWhitespaceInHeader(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	seedAdminUser(t, store, "admin", "admin-password", false)
	token := loginAs(t, app, "admin", "admin-password")

	next, sawClaims, capturedUsername := optionalAuthProbeHandler()
	handler := app.optionalAuth(next)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("Authorization", "  Bearer  "+token+"  ")
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("optionalAuth with whitespace header status = %d, want %d", rec.Code, http.StatusOK)
	}
	if !*sawClaims {
		t.Fatal("optionalAuth did not set claims on context with whitespace-padded Bearer")
	}
	if *capturedUsername != "admin" {
		t.Fatalf("claims username = %q, want admin", *capturedUsername)
	}
}
