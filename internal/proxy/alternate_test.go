package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/saezro/hodor/internal/config"
	"github.com/saezro/hodor/internal/pin"
	"github.com/saezro/hodor/internal/state"
)

const (
	mainHost = "svc1.example.com"
	altHost  = "alt.example.com"
)

// altFixture is a service "svc1" (group "grp") with an alternate entry, a
// sibling "svc2" in the same group, and an upstream that echoes who it is.
type altFixture struct {
	srv      *Server
	st       *state.Store
	upstream *httptest.Server
}

func newAltFixture(t *testing.T, mutate func(*config.Config)) *altFixture {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(upstreamBody + " host=" + r.Host + " path=" + r.URL.Path))
	}))
	t.Cleanup(upstream.Close)
	cfg := newProxyTestConfig(t, upstream.URL, func(c *config.Config) {
		c.Public.TrustedProxies = []string{"10.0.0.0/8"}
		c.Services[0].Group = "grp"
		c.Services[0].Alternate = &config.Alternate{Hosts: []string{altHost}}
		c.Services = append(c.Services, config.Service{
			Name: "svc2", Hosts: []string{"svc2.example.com"}, Mode: config.ModeProxy, Upstream: upstream.URL, Group: "grp",
		})
		if mutate != nil {
			mutate(c)
		}
	})
	srv, st := newProxyTestServer(t, cfg)
	return &altFixture{srv: srv, st: st, upstream: upstream}
}

// get performs GET path against host and reports whether the upstream was
// reached, plus the response.
func (f *altFixture) get(host, path string, hdr map[string]string) (reached bool, rec *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	req.RemoteAddr = "198.51.100.1:1000"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec = httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return strings.Contains(rec.Body.String(), upstreamBody), rec
}

func (f *altFixture) openAlt(t *testing.T, d time.Duration) {
	t.Helper()
	if err := f.st.Open("alt/svc1", d, "test"); err != nil {
		t.Fatal(err)
	}
}

// Point 2: the main entry, the group and the alternate entry never
// influence each other.
func TestAlternate_StatesAreIndependent(t *testing.T) {
	tests := []struct {
		name                     string
		setup                    func(t *testing.T, f *altFixture)
		wantMain, wantAlt, want2 bool // want2: the group sibling svc2
	}{
		{"all closed", func(*testing.T, *altFixture) {}, false, false, false},
		{"group open: alternate stays closed", func(t *testing.T, f *altFixture) {
			if err := f.st.Open("grp", time.Hour, "t"); err != nil {
				t.Fatal(err)
			}
		}, true, false, true},
		{"alternate open: group and sibling stay closed", func(t *testing.T, f *altFixture) { f.openAlt(t, time.Hour) }, false, true, false},
		{"both open", func(t *testing.T, f *altFixture) {
			if err := f.st.Open("grp", time.Hour, "t"); err != nil {
				t.Fatal(err)
			}
			f.openAlt(t, time.Hour)
		}, true, true, true},
		{"closing the group leaves the alternate open", func(t *testing.T, f *altFixture) {
			if err := f.st.Open("grp", time.Hour, "t"); err != nil {
				t.Fatal(err)
			}
			f.openAlt(t, time.Hour)
			if err := f.st.Close("grp"); err != nil {
				t.Fatal(err)
			}
		}, false, true, false},
		{"closing the alternate leaves the group open", func(t *testing.T, f *altFixture) {
			if err := f.st.Open("grp", time.Hour, "t"); err != nil {
				t.Fatal(err)
			}
			f.openAlt(t, time.Hour)
			if err := f.st.Close("alt/svc1"); err != nil {
				t.Fatal(err)
			}
		}, true, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newAltFixture(t, nil)
			tt.setup(t, f)
			if got, _ := f.get(mainHost, "/", nil); got != tt.wantMain {
				t.Errorf("main reached upstream = %v, want %v", got, tt.wantMain)
			}
			if got, _ := f.get(altHost, "/", nil); got != tt.wantAlt {
				t.Errorf("alternate reached upstream = %v, want %v", got, tt.wantAlt)
			}
			if got, _ := f.get("svc2.example.com", "/", nil); got != tt.want2 {
				t.Errorf("group sibling reached upstream = %v, want %v", got, tt.want2)
			}
		})
	}
}

// The alternate entry reaches the same upstream (shared, not copied) and
// the upstream sees the host the client used.
func TestAlternate_SameUpstream(t *testing.T) {
	f := newAltFixture(t, nil)
	f.openAlt(t, time.Hour)
	reached, rec := f.get(altHost, "/x", nil)
	if !reached || !strings.Contains(rec.Body.String(), "host="+altHost+" path=/x") {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

// Point 3: it always expires, and a state with no expiry never opens it.
func TestAlternate_Expiry(t *testing.T) {
	t.Run("expires on schedule", func(t *testing.T) {
		now := time.Now()
		clock := &fakeClock{t: now}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(upstreamBody)) }))
		defer upstream.Close()
		cfg := newProxyTestConfig(t, upstream.URL, func(c *config.Config) {
			c.Services[0].Alternate = &config.Alternate{Hosts: []string{altHost}}
		})
		st, err := state.New(t.TempDir()+"/s.json", nil, clock)
		if err != nil {
			t.Fatal(err)
		}
		srv, err := New(config.NewLiveFrom(cfg), st, pin.New(nil), []byte("s"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Open("alt/svc1", time.Hour, "t"); err != nil {
			t.Fatal(err)
		}
		do := func() bool {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Host = altHost
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			return strings.Contains(rec.Body.String(), upstreamBody)
		}
		if !do() {
			t.Fatal("open alternate must reach upstream")
		}
		clock.t = now.Add(61 * time.Minute)
		if do() {
			t.Fatal("alternate must close when its time is up")
		}
	})
	t.Run("hand-edited state without expiry counts as closed", func(t *testing.T) {
		f := newAltFixture(t, nil)
		f.openAlt(t, 0) // state.Open(…, 0) = no timer: what the panel never sends
		if got, _ := f.get(altHost, "/", nil); got {
			t.Fatal("an alternate entry open without expiry must stay closed")
		}
	})
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time { return c.t }

// Point 5: device passes never count on the alternate host.
func TestAlternate_PassesNeverCount(t *testing.T) {
	for _, bypass := range []*bool{nil, ptr(true), ptr(false)} {
		name := "default"
		if bypass != nil {
			name = map[bool]string{true: "bypass=true", false: "bypass=false"}[*bypass]
		}
		t.Run(name, func(t *testing.T) {
			f := newAltFixture(t, func(c *config.Config) { c.Services[0].PassBypassesClosed = bypass })
			cookie := validPassCookie(t, f.st, []byte("test-secret"), "svc1")
			hdr := map[string]string{"Cookie": cookie}

			if got, _ := f.get(altHost, "/", hdr); got {
				t.Error("a device pass must not open the closed alternate entry")
			}
			// Sanity: the same cookie does work on the main host when allowed.
			wantMain := bypass == nil || *bypass
			if got, _ := f.get(mainHost, "/", hdr); got != wantMain {
				t.Errorf("main host with pass reached upstream = %v, want %v", got, wantMain)
			}
		})
	}
}

func ptr(b bool) *bool { return &b }

// Point 5: no PIN and no pairing page through the alternate host while
// closed; an approved PIN of the main entry is not redeemable there.
func TestAlternate_TVNeverPairs(t *testing.T) {
	t.Run("closed: no PIN, no pairing page", func(t *testing.T) {
		f := newAltFixture(t, nil)
		_, rec := f.get(altHost, "/tv", map[string]string{"X-Forwarded-For": "203.0.113.10"})
		if n := pendingCountFor(f.srv.pins, "svc1"); n != 0 {
			t.Fatalf("pending pins = %d, want 0", n)
		}
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want the closed page or a 404", rec.Code)
		}
		// Control: the very same request on the main host mints a PIN.
		req := httptest.NewRequest(http.MethodGet, "/tv", nil)
		req.Host = mainHost
		req.RemoteAddr = "203.0.113.11:1"
		f.srv.ServeHTTP(httptest.NewRecorder(), req)
		if n := pendingCountFor(f.srv.pins, "svc1"); n != 1 {
			t.Fatalf("control: pending pins on main = %d, want 1 (test would not discriminate)", n)
		}
	})
	t.Run("open: forwards to the upstream, still no PIN", func(t *testing.T) {
		f := newAltFixture(t, nil)
		f.openAlt(t, time.Hour)
		reached, _ := f.get(altHost, "/tv", nil)
		if !reached || pendingCountFor(f.srv.pins, "svc1") != 0 {
			t.Fatalf("reached=%v pins=%d", reached, pendingCountFor(f.srv.pins, "svc1"))
		}
	})
	t.Run("status endpoint never issues a pass nor consumes the PIN", func(t *testing.T) {
		f := newAltFixture(t, nil)
		entry, err := f.srv.pins.Create("svc1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.srv.pins.Approve(entry.Code); err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{altHost, "svc2.example.com"} {
			_, rec := f.get(host, "/.hodor/tv/status?session="+entry.SessionID, nil)
			if strings.Contains(rec.Body.String(), `"approved":true`) || rec.Header().Get("Set-Cookie") != "" {
				t.Fatalf("host %s: body=%q cookie=%q, want no approval", host, rec.Body.String(), rec.Header().Get("Set-Cookie"))
			}
		}
		if _, ok := f.srv.pins.Get(entry.SessionID); !ok {
			t.Fatal("the PIN was consumed by a poll through the wrong host")
		}
		// Control: it does redeem on its own host.
		_, rec := f.get(mainHost, "/.hodor/tv/status?session="+entry.SessionID, nil)
		if !strings.Contains(rec.Body.String(), `"approved":true`) || rec.Header().Get("Set-Cookie") == "" {
			t.Fatalf("control: main host body=%q", rec.Body.String())
		}
	})
}

// Point 4: the per-path rules are the service's own, public included.
func TestAlternate_PathRulesShared(t *testing.T) {
	rules := func(c *config.Config) {
		c.Services[0].DefaultAccess = config.AccessGated
		c.Services[0].Paths = []config.PathRule{
			{Path: "/health", Access: config.AccessPublic},
			{Prefix: "/admin", Access: config.AccessDeny},
		}
	}
	tests := []struct {
		name      string
		altOpen   bool
		path      string
		wantCode  int
		wantReach bool
	}{
		{"public path, alternate closed (as is)", false, "/health", 200, true},
		{"deny path, alternate open", true, "/admin/x", 404, false},
		{"deny path, alternate closed", false, "/admin/x", 404, false},
		{"gated path, alternate closed", false, "/other", 200, false},
		{"gated path, alternate open", true, "/other", 200, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newAltFixture(t, rules)
			if tt.altOpen {
				f.openAlt(t, time.Hour)
			}
			reached, rec := f.get(altHost, tt.path, nil)
			if rec.Code != tt.wantCode || reached != tt.wantReach {
				t.Errorf("code=%d reached=%v, want %d/%v", rec.Code, reached, tt.wantCode, tt.wantReach)
			}
			// Same answer on the main host with its switch in the same state.
			if tt.altOpen {
				if err := f.st.Open("grp", time.Hour, "t"); err != nil {
					t.Fatal(err)
				}
			}
			reached2, rec2 := f.get(mainHost, tt.path, nil)
			if rec2.Code != rec.Code || reached2 != reached {
				t.Errorf("main host differs: code=%d reached=%v", rec2.Code, reached2)
			}
		})
	}
}

// Host matching: ports and case do not matter, for both entries.
func TestAlternate_HostPortAndCase(t *testing.T) {
	f := newAltFixture(t, func(c *config.Config) {
		c.Services[0].Alternate = &config.Alternate{Hosts: []string{"Alt.Example.COM"}}
	})
	f.openAlt(t, time.Hour)
	if err := f.st.Open("grp", time.Hour, "t"); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"alt.example.com", "ALT.EXAMPLE.COM", "Alt.Example.com:8443", "svc1.example.com:80", "SVC1.Example.Com"} {
		if got, _ := f.get(host, "/", nil); !got {
			t.Errorf("host %q did not reach the upstream", host)
		}
	}
	for _, host := range []string{"alt.example.com.evil.test", "xalt.example.com", "alt.example.org"} {
		if got, rec := f.get(host, "/", nil); got || rec.Code != http.StatusNotFound {
			t.Errorf("host %q: reached=%v code=%d, want 404", host, got, rec.Code)
		}
	}
}

// X-Forwarded-Host from an untrusted peer never changes which entry
// answers; /auth never resolves an alternate host at all.
func TestAlternate_ForwardedHostNotTrusted(t *testing.T) {
	t.Run("alternate open, request to main host claims alt via X-Forwarded-Host", func(t *testing.T) {
		f := newAltFixture(t, nil)
		f.openAlt(t, time.Hour)
		if got, _ := f.get(mainHost, "/", map[string]string{"X-Forwarded-Host": altHost}); got {
			t.Fatal("X-Forwarded-Host must not move a request onto the open alternate entry")
		}
	})
	t.Run("main open, request to alt host claims main via X-Forwarded-Host", func(t *testing.T) {
		f := newAltFixture(t, nil)
		if err := f.st.Open("grp", time.Hour, "t"); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.get(altHost, "/", map[string]string{"X-Forwarded-Host": mainHost}); got {
			t.Fatal("X-Forwarded-Host must not move a request onto the open main entry")
		}
	})
	for _, remote := range []string{"198.51.100.1:1", "10.0.0.5:1"} { // untrusted, trusted
		t.Run("/auth with alternate host from "+remote, func(t *testing.T) {
			f := newAltFixture(t, nil)
			f.openAlt(t, time.Hour)
			for _, set := range []func(*http.Request){
				func(r *http.Request) { r.Host = altHost },
				func(r *http.Request) { r.Host = "unknown.example.com"; r.Header.Set("X-Forwarded-Host", altHost) },
			} {
				req := httptest.NewRequest(http.MethodGet, "/auth", nil)
				req.RemoteAddr = remote
				set(req)
				rec := httptest.NewRecorder()
				f.srv.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Errorf("/auth for an alternate host = %d, want 404 (never authorizes it)", rec.Code)
				}
			}
		})
	}
}

// Reload: removing the alternate stops serving it and drops its state;
// putting it back later starts closed.
func TestAlternate_RemovedAndReAddedStartsClosed(t *testing.T) {
	f := newAltFixture(t, nil)
	f.openAlt(t, time.Hour)
	cfg := f.srv.cfg()

	without := newProxyTestConfig(t, f.upstream.URL, func(c *config.Config) {
		c.Services[0].Group = "grp"
	})
	keys, names := without.StateKeys()
	if err := f.st.PurgeAbsent(keys, names); err != nil {
		t.Fatal(err)
	}
	if f.st.IsOpen("alt/svc1") {
		t.Fatal("alternate state survived the removal of the alternate block")
	}

	// Back again, same name and host, on the same store.
	srv2, err := New(config.NewLiveFrom(cfg), f.st, pin.New(nil), []byte("test-secret"), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = altHost
	rec := httptest.NewRecorder()
	srv2.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), upstreamBody) {
		t.Fatal("re-added alternate entry came back open from an old state")
	}
}

// A routing rebuilt from a config without the alternate stops answering it.
func TestAlternate_NotServedWithoutBlock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(upstreamBody)) }))
	defer upstream.Close()
	cfg := newProxyTestConfig(t, upstream.URL, nil)
	srv, st := newProxyTestServer(t, cfg)
	if err := st.Open("alt/svc1", time.Hour, "t"); err != nil { // stale entry from an older config
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = altHost
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown alternate host = %d, want 404", rec.Code)
	}
}
