package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/saezro/hodor/internal/config"
)

const altRemote = "127.0.0.1:1234"

// altCfg is newTestConfig plus an alternate entry on svc1 and on svcA
// (which is in group "grp"), and a service without one.
func altCfg(t *testing.T, mutate func(*config.Config)) *config.Config {
	return newTestConfig(t, func(c *config.Config) {
		c.Services[0].Alternate = &config.Alternate{Hosts: []string{"alt1.example.com"}, Label: "Plan B", Description: "otra puerta"}
		c.Services[1].Alternate = &config.Alternate{Hosts: []string{"alta.example.com"}}
		if mutate != nil {
			mutate(c)
		}
	})
}

func postJSON(srv *Server, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = altRemote
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// Point 3 and 6: the panel endpoints, their failures and their state.
func TestAlternateAPI_OpenClose(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		body     string
		wantCode int
		wantOpen bool // state of "alt/svc1" afterwards
	}{
		{"open for 1h", "/api/services/svc1/alternate/open", `{"for":"1h"}`, http.StatusNoContent, true},
		{"no body", "/api/services/svc1/alternate/open", ``, http.StatusBadRequest, false},
		{"empty duration (until closed)", "/api/services/svc1/alternate/open", `{"for":""}`, http.StatusBadRequest, false},
		{"empty object", "/api/services/svc1/alternate/open", `{}`, http.StatusBadRequest, false},
		{"zero duration", "/api/services/svc1/alternate/open", `{"for":"0s"}`, http.StatusBadRequest, false},
		{"negative duration", "/api/services/svc1/alternate/open", `{"for":"-1h"}`, http.StatusBadRequest, false},
		{"forever", "/api/services/svc1/alternate/open", `{"for":"forever"}`, http.StatusBadRequest, false},
		{"garbage", "/api/services/svc1/alternate/open", `{"for":"x"}`, http.StatusBadRequest, false},
		{"outside the configured list", "/api/services/svc1/alternate/open", `{"for":"90m"}`, http.StatusBadRequest, false},
		{"huge duration", "/api/services/svc1/alternate/open", `{"for":"8760h"}`, http.StatusBadRequest, false},
		{"24h, last of the list", "/api/services/svc1/alternate/open", `{"for":"24h"}`, http.StatusNoContent, true},
		{"same value, other spelling (60m = 1h)", "/api/services/svc1/alternate/open", `{"for":"60m"}`, http.StatusNoContent, true},
		{"service without alternate", "/api/services/svcB/alternate/open", `{"for":"1h"}`, http.StatusNotFound, false},
		{"unknown service", "/api/services/nope/alternate/open", `{"for":"1h"}`, http.StatusNotFound, false},
		{"group name is not a service", "/api/services/grp/alternate/open", `{"for":"1h"}`, http.StatusNotFound, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, _ := newTestServer(t, altCfg(t, nil))
			rec := postJSON(srv, tt.path, tt.body, bearerHeaders(srv))
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if got := st.IsOpen("alt/svc1"); got != tt.wantOpen {
				t.Errorf("alternate open = %v, want %v", got, tt.wantOpen)
			}
			if st.IsOpen("svc1") {
				t.Error("the main entry must never be opened by an alternate request")
			}
		})
	}
}

func TestAlternateAPI_AlwaysHasExpiry(t *testing.T) {
	srv, st, _ := newTestServer(t, altCfg(t, nil))
	if rec := postJSON(srv, "/api/services/svc1/alternate/open", `{"for":"3h"}`, bearerHeaders(srv)); rec.Code != http.StatusNoContent {
		t.Fatalf("open = %d", rec.Code)
	}
	got, _ := st.Get("alt/svc1")
	if !got.Open || got.Until.IsZero() {
		t.Fatalf("state = %+v, want open with an expiry", got)
	}
}

// Point 2 and 6: independent from main and group; closing is separate too.
func TestAlternateAPI_IndependentOfMainAndGroup(t *testing.T) {
	srv, st, _ := newTestServer(t, altCfg(t, nil))
	h := bearerHeaders(srv)

	postJSON(srv, "/api/services/svc1/open", `{"for":"1h"}`, h)
	postJSON(srv, "/api/services/grp/open", `{"for":"1h"}`, h)
	if st.IsOpen("alt/svc1") || st.IsOpen("alt/svcA") {
		t.Fatal("opening main/group opened an alternate entry")
	}

	postJSON(srv, "/api/services/svcA/alternate/open", `{"for":"1h"}`, h)
	if !st.IsOpen("alt/svcA") || st.IsOpen("alt/svc1") || st.IsOpen("alt/svcB") {
		t.Fatalf("alternate of svcA must open only itself (svcA=%v svc1=%v)", st.IsOpen("alt/svcA"), st.IsOpen("alt/svc1"))
	}

	postJSON(srv, "/api/services/svc1/close", ``, h)
	postJSON(srv, "/api/services/grp/close", ``, h)
	if !st.IsOpen("alt/svcA") {
		t.Fatal("closing main/group closed the alternate entry")
	}
	if rec := postJSON(srv, "/api/services/svcA/alternate/close", ``, h); rec.Code != http.StatusNoContent {
		t.Fatalf("close alternate = %d", rec.Code)
	}
	if st.IsOpen("alt/svcA") {
		t.Fatal("alternate still open after close")
	}
}

func TestAlternateAPI_RequiresAuth(t *testing.T) {
	srv, st, _ := newTestServer(t, altCfg(t, nil))
	for _, p := range []string{"/api/services/svc1/alternate/open", "/api/services/svc1/alternate/close"} {
		if rec := postJSON(srv, p, `{"for":"1h"}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s without credentials = %d, want 401", p, rec.Code)
		}
	}
	if st.IsOpen("alt/svc1") {
		t.Fatal("opened without credentials")
	}
}

// Point 6: a scoped API key (any scope, any action) can neither use the
// panel endpoint nor reach the alternate entry through /api/v1.
func TestAlternateAPI_APIKeysCannotTouchIt(t *testing.T) {
	cfg, raw := cfgWithKey(t, config.APIKey{ID: "k1", Name: "all", Services: []string{"*"}, Actions: []string{"open", "close", "status"}})
	cfg.Services[0].Alternate = &config.Alternate{Hosts: []string{"alt1.example.com"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, st, _ := newTestServer(t, cfg)

	if rec := postJSON(srv, "/api/services/svc1/alternate/open", `{"for":"1h"}`, map[string]string{"Authorization": "Bearer " + raw}); rec.Code != http.StatusForbidden {
		t.Errorf("api key on the panel endpoint = %d, want 403", rec.Code)
	}
	// Names built by hand to hit the key "alt/svc1".
	for _, name := range []string{"alt%2Fsvc1", "alt/svc1", "alt:svc1"} {
		for _, p := range []string{"/api/v1/services/" + name + "/open", "/api/services/" + name + "/open"} {
			h := map[string]string{"Authorization": "Bearer " + raw}
			if !strings.HasPrefix(p, "/api/v1/") {
				h = bearerHeaders(srv)
			}
			rec := postJSON(srv, p, `{"for":"1h"}`, h)
			if rec.Code == http.StatusNoContent || st.IsOpen("alt/svc1") {
				t.Fatalf("POST %s = %d, opened=%v: reached the alternate key", p, rec.Code, st.IsOpen("alt/svc1"))
			}
		}
	}
	// v1 with a "*" key opens svc1's main entry only, as before.
	if rec := postJSON(srv, "/api/v1/services/svc1/open", `{"for":"1h"}`, map[string]string{"Authorization": "Bearer " + raw}); rec.Code != http.StatusNoContent {
		t.Fatalf("v1 open = %d", rec.Code)
	}
	if !st.IsOpen("svc1") || st.IsOpen("alt/svc1") {
		t.Fatalf("v1 open: main=%v alternate=%v", st.IsOpen("svc1"), st.IsOpen("alt/svc1"))
	}
	// And the v1 status view carries nothing about the alternate entry.
	rec := doReqOrigin(srv, http.MethodGet, "/api/v1/services/svc1", altRemote, raw, "")
	if strings.Contains(rec.Body.String(), "alternate") {
		t.Errorf("v1 view leaks the alternate entry: %s", rec.Body.String())
	}
}

// GET /api/services reports the alternate entry; services without one are
// exactly as in 0.1.8 (no "alternate" key).
func TestAlternateAPI_ServicesListView(t *testing.T) {
	srv, _, _ := newTestServer(t, altCfg(t, nil))
	h := bearerHeaders(srv)
	postJSON(srv, "/api/services/svc1/alternate/open", `{"for":"1h"}`, h)

	rec := doReq(srv, http.MethodGet, "/api/services", altRemote, h)
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]json.RawMessage{}
	for _, m := range raw {
		var n string
		_ = json.Unmarshal(m["name"], &n)
		byName[n] = m
	}
	if _, ok := byName["svcB"]["alternate"]; ok {
		t.Error("a service without alternate must not carry the key")
	}
	var v AlternateView
	if err := json.Unmarshal(byName["svc1"]["alternate"], &v); err != nil {
		t.Fatalf("svc1 alternate: %v", err)
	}
	if !v.Open || v.Until == nil || v.Label != "Plan B" || v.Description != "otra puerta" || v.OpenedBy == "" {
		t.Errorf("view = %+v", v)
	}
	var main bool
	_ = json.Unmarshal(byName["svc1"]["open"], &main)
	if main {
		t.Error("main 'open' must not follow the alternate")
	}
}

func TestAlternateAPI_Metrics(t *testing.T) {
	srv, _, _ := newTestServer(t, altCfg(t, nil))
	h := bearerHeaders(srv)
	postJSON(srv, "/api/services/svc1/alternate/open", `{"for":"1h"}`, h)
	body := doReq(srv, http.MethodGet, "/metrics", altRemote, h).Body.String()
	for _, want := range []string{
		`hodor_service_alternate_open{service="svc1"} 1`,
		`hodor_service_alternate_open{service="svcA"} 0`,
		`hodor_service_open{service="svc1"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, `hodor_service_alternate_open{service="svcB"}`) {
		t.Error("svcB has no alternate and must not be reported")
	}
}

// The event log keys the alternate entry apart from the main one.
func TestAlternateAPI_EventsAreDistinguished(t *testing.T) {
	srv, st, _ := newTestServer(t, altCfg(t, nil))
	postJSON(srv, "/api/services/svc1/alternate/open", `{"for":"1h"}`, bearerHeaders(srv))
	var found bool
	for _, e := range st.Events() {
		if strings.HasPrefix(e.Message, "opened:alt/svc1:") {
			found = true
		}
	}
	if !found {
		t.Errorf("events = %+v, want an opened:alt/svc1 entry", st.Events())
	}
}

// The panel's service form saves the alternate block with the service,
// validates it, and removing it drops its state for good: putting it back
// later starts closed (the OnSwap hook below is the one cmd/hodor wires).
func TestAlternateAPI_ConfigPutLifecycle(t *testing.T) {
	srv, _ := newLiveTestServer(t, "")
	st := srv.state
	srv.live.OnSwap(func(_, next *config.Config) {
		keys, names := next.StateKeys()
		if err := st.PurgeAbsent(keys, names); err != nil {
			t.Errorf("purge: %v", err)
		}
	})
	h := bearerHeaders(srv)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/config/services/geo", strings.NewReader(body))
		req.RemoteAddr = altRemote
		for k, v := range h {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	const base = `"hosts":["geo.example.com"],"mode":"proxy","upstream":"http://127.0.0.1:9002"`
	withAlt := `{` + base + `,"alternate":{"hosts":["geo.cf.example.com"],"label":"Plan B","description":"otra puerta"}}`

	tests := []struct {
		name string
		body string
		want int
	}{
		{"alternate host used by a base service", `{` + base + `,"alternate":{"hosts":["svc1.example.com"]}}`, http.StatusBadRequest},
		{"alternate on a forwardauth service", `{"hosts":["geo.example.com"],"mode":"forwardauth","alternate":{"hosts":["x.example.com"]}}`, http.StatusBadRequest},
		{"alternate without hosts", `{` + base + `,"alternate":{"label":"x"}}`, http.StatusBadRequest},
		{"valid", withAlt, http.StatusOK},
	}
	for _, tt := range tests {
		if rec := put(tt.body); rec.Code != tt.want {
			t.Fatalf("%s: PUT = %d, want %d: %s", tt.name, rec.Code, tt.want, rec.Body.String())
		}
	}

	// The saved block comes back through GET /api/config and /api/services.
	var cfgResp ConfigGetResponse
	_ = json.Unmarshal(doReq(srv, http.MethodGet, "/api/config", altRemote, h).Body.Bytes(), &cfgResp)
	var got *config.Alternate
	for _, s := range cfgResp.Services {
		if s.Name == "geo" {
			got = s.Alternate
		}
	}
	if got == nil || got.Label != "Plan B" || got.Hosts[0] != "geo.cf.example.com" {
		t.Fatalf("alternate not stored: %+v", got)
	}

	if rec := postJSON(srv, "/api/services/geo/alternate/open", `{"for":"1h"}`, h); rec.Code != http.StatusNoContent {
		t.Fatalf("open = %d: %s", rec.Code, rec.Body.String())
	}
	if !st.IsOpen("alt/geo") {
		t.Fatal("alternate should be open")
	}

	// A save of the same service with the block must keep it open (state is
	// only dropped when the block goes away).
	if rec := put(withAlt); rec.Code != http.StatusOK || !st.IsOpen("alt/geo") {
		t.Fatalf("re-saving with the block: code=%d open=%v", rec.Code, st.IsOpen("alt/geo"))
	}

	// Removing the block, then putting it back: starts closed.
	if rec := put(`{` + base + `}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT without alternate = %d", rec.Code)
	}
	if st.IsOpen("alt/geo") {
		t.Fatal("state of a removed alternate entry survived")
	}
	if rec := postJSON(srv, "/api/services/geo/alternate/open", `{"for":"1h"}`, h); rec.Code != http.StatusNotFound {
		t.Fatalf("open on a service without alternate = %d, want 404", rec.Code)
	}
	if rec := put(withAlt); rec.Code != http.StatusOK {
		t.Fatalf("PUT re-adding = %d", rec.Code)
	}
	if st.IsOpen("alt/geo") {
		t.Fatal("re-added alternate entry came back open")
	}
}

// The accepted durations follow the configuration, not a fixed list.
func TestAlternateAPI_DurationsFollowConfig(t *testing.T) {
	srv, st, _ := newTestServer(t, altCfg(t, func(c *config.Config) { c.Durations = []string{"15m", "48h"} }))
	h := bearerHeaders(srv)
	for body, want := range map[string]int{`{"for":"1h"}`: http.StatusBadRequest, `{"for":"15m"}`: http.StatusNoContent, `{"for":"48h"}`: http.StatusNoContent} {
		if rec := postJSON(srv, "/api/services/svc1/alternate/open", body, h); rec.Code != want {
			t.Errorf("%s = %d, want %d", body, rec.Code, want)
		}
	}
	if !st.IsOpen("alt/svc1") {
		t.Error("a configured duration should have opened it")
	}
}
