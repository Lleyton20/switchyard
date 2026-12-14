package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Lleyton20/switchyard/internal/flags"
)

func newTestServer(t *testing.T) http.Handler {
	t.Helper()
	return NewServer(flags.NewStore()).Handler()
}

func do(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const checkoutJSON = `{
	"key": "new-checkout",
	"description": "Redesigned checkout",
	"enabled": true,
	"percentage_rollout": 25,
	"targeting_rules": [{"attribute": "plan", "operator": "equals", "values": ["pro"]}]
}`

func TestFlagCRUDOverHTTP(t *testing.T) {
	h := newTestServer(t)

	rec := do(t, h, "POST", "/flags", checkoutJSON, map[string]string{"X-Actor": "lleyton"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: got %d, body %s", rec.Code, rec.Body)
	}
	var created flags.Flag
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Key != "new-checkout" || created.CreatedAt.IsZero() {
		t.Fatalf("bad created flag: %+v", created)
	}

	// Duplicate -> 409.
	rec = do(t, h, "POST", "/flags", checkoutJSON, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate create: got %d, want 409", rec.Code)
	}

	rec = do(t, h, "GET", "/flags/new-checkout", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: got %d", rec.Code)
	}

	rec = do(t, h, "GET", "/flags", "", nil)
	var list struct {
		Flags []flags.Flag `json:"flags"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Flags) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}

	// PUT replaces wholesale; body key may be omitted.
	rec = do(t, h, "PUT", "/flags/new-checkout",
		`{"enabled": true, "percentage_rollout": 60}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: got %d, body %s", rec.Code, rec.Body)
	}
	var updated flags.Flag
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Percentage != 60 || updated.Key != "new-checkout" {
		t.Fatalf("bad updated flag: %+v", updated)
	}

	// PUT with a mismatched body key -> 400.
	rec = do(t, h, "PUT", "/flags/new-checkout",
		`{"key": "other", "enabled": true, "percentage_rollout": 10}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched key: got %d, want 400", rec.Code)
	}

	rec = do(t, h, "DELETE", "/flags/new-checkout", "", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: got %d, want 204", rec.Code)
	}
	rec = do(t, h, "GET", "/flags/new-checkout", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete: got %d, want 404", rec.Code)
	}
	rec = do(t, h, "DELETE", "/flags/new-checkout", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: got %d, want 404", rec.Code)
	}
}

func TestValidationErrorsOverHTTP(t *testing.T) {
	h := newTestServer(t)
	cases := []struct{ name, body string }{
		{"percentage too high", `{"key":"f","enabled":true,"percentage_rollout":101}`},
		{"percentage negative", `{"key":"f","enabled":true,"percentage_rollout":-5}`},
		{"bad key", `{"key":"bad key!","enabled":true,"percentage_rollout":10}`},
		{"missing key", `{"enabled":true,"percentage_rollout":10}`},
		{"bad operator", `{"key":"f","enabled":true,"percentage_rollout":10,"targeting_rules":[{"attribute":"plan","operator":"contains","values":["pro"]}]}`},
		{"unknown field", `{"key":"f","enabled":true,"percentage_rollout":10,"percent":10}`},
		{"malformed json", `{"key":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, "POST", "/flags", tc.body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("got %d, want 400; body %s", rec.Code, rec.Body)
			}
			var errBody map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody["error"] == "" {
				t.Fatalf("error body should be JSON with an error field: %s", rec.Body)
			}
		})
	}
}

func TestEvaluateOverHTTP(t *testing.T) {
	h := newTestServer(t)
	if rec := do(t, h, "POST", "/flags", checkoutJSON, nil); rec.Code != http.StatusCreated {
		t.Fatalf("setup create: %d %s", rec.Code, rec.Body)
	}

	// Targeting match.
	rec := do(t, h, "POST", "/evaluate",
		`{"flag_key":"new-checkout","subject_id":"user-7","attributes":{"plan":"pro"}}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("evaluate: got %d, body %s", rec.Code, rec.Body)
	}
	var res flags.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Value || res.Reason != flags.ReasonTargetingMatch {
		t.Fatalf("want targeting_match on, got %+v", res)
	}

	// Unknown flag: 200, safe off, explicit reason.
	rec = do(t, h, "POST", "/evaluate", `{"flag_key":"nope","subject_id":"user-7"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("evaluate unknown: got %d, want 200", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Value || res.Reason != flags.ReasonFlagNotFound {
		t.Fatalf("want flag_not_found off, got %+v", res)
	}

	// Missing subject / flag key -> 400.
	for _, body := range []string{
		`{"flag_key":"new-checkout"}`,
		`{"subject_id":"user-7"}`,
		`{}`,
	} {
		if rec := do(t, h, "POST", "/evaluate", body, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("evaluate %s: got %d, want 400", body, rec.Code)
		}
	}
}

func TestAuditMetricsHealthOverHTTP(t *testing.T) {
	h := newTestServer(t)
	do(t, h, "POST", "/flags", checkoutJSON, map[string]string{"X-Actor": "lleyton"})
	do(t, h, "POST", "/evaluate", `{"flag_key":"new-checkout","subject_id":"user-1"}`, nil)
	do(t, h, "POST", "/evaluate", `{"flag_key":"new-checkout","subject_id":"user-2"}`, nil)

	rec := do(t, h, "GET", "/healthz", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body)
	}

	rec = do(t, h, "GET", "/audit", "", nil)
	var auditBody struct {
		Audit []flags.AuditEntry `json:"audit"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &auditBody); err != nil {
		t.Fatal(err)
	}
	if len(auditBody.Audit) != 1 || auditBody.Audit[0].Actor != "lleyton" ||
		auditBody.Audit[0].Action != "create" {
		t.Fatalf("bad audit response: %+v", auditBody.Audit)
	}

	rec = do(t, h, "GET", "/metrics", "", nil)
	var m flags.Metrics
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.EvaluationsTotal != 2 || m.ByFlag["new-checkout"] != 2 || m.FlagsTotal != 1 {
		t.Fatalf("bad metrics: %+v", m)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newTestServer(t)
	// The 1.22+ mux answers 405 for a known path with a wrong method.
	if rec := do(t, h, "PATCH", "/flags", `{}`, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH /flags: got %d, want 405", rec.Code)
	}
}
