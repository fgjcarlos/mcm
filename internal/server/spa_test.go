package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestUnknownAPIRouteIsNotAnsweredByTheSPA(t *testing.T) {
	for _, withFrontend := range []bool{true, false} {
		app, store := newTestApp(t)
		t.Cleanup(func() { _ = store.Close() })
		if withFrontend {
			app.frontendFS = fstest.MapFS{"index.html": {Data: []byte("<!doctype html><div id=\"root\"></div>")}}
		}
		handler := app.Handler()

		for _, request := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/no-existe"},
			{http.MethodPost, "/api/v1/no-existe"},
			{http.MethodGet, "/api/"},
			// A known route with a method it does not have.
			{http.MethodPatch, "/api/v1/acls"},
		} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(request.method, request.path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("frontend=%t %s %s: status = %d, want 404", withFrontend, request.method, request.path, rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("frontend=%t %s %s: Content-Type = %q, want application/json", withFrontend, request.method, request.path, got)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == "" {
				t.Errorf("frontend=%t %s %s: body = %q, want a JSON error", withFrontend, request.method, request.path, rec.Body.String())
			}
		}
	}
}

func TestSPAFallbackStillServesFrontendRoutes(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	app.frontendFS = fstest.MapFS{"index.html": {Data: []byte("<!doctype html><div id=\"root\"></div>")}}
	handler := app.Handler()

	// "/apiary" only shares a prefix with the API.
	for _, path := range []string{"/", "/dashboard", "/apiary"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="root"`) {
			t.Errorf("GET %s: status = %d body = %q, want the SPA", path, rec.Code, rec.Body.String())
		}
	}
}
