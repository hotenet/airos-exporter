package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// device is a fake airOS bridge: 403 on status.cgi without its own session cookie.
type device struct {
	mu     sync.Mutex
	refuse bool
	logins int
	tokens map[string]bool
	srv    *httptest.Server
}

func newDevice(t *testing.T, refuse bool) *device {
	d := &device{refuse: refuse, tokens: map[string]bool{}}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if r.URL.Path == "/api/auth" {
			d.logins++
			if d.refuse {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			token := fmt.Sprintf("%p-%d", d, d.logins)
			d.tokens[token] = true
			http.SetCookie(w, &http.Cookie{Name: "AIROS", Value: token, Path: "/"})
			return
		}
		c, err := r.Cookie("AIROS")
		if err != nil || !d.tokens[c.Value] {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"host":{"hostname":"B1E"}}`)
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *device) target() target {
	u, _ := url.Parse(d.srv.URL)
	parts := strings.Split(u.Host, ":")
	return target{Scheme: "https", Host: parts[0], Port: parts[1], InsecureSkipVerify: true}
}

func (d *device) loginCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.logins
}

func scrape(h *handler, d *device) bool {
	set := NewMetricSet("")
	reg := set.Registry()
	h.Update(set, d.target())
	families, err := reg.Gather()
	if err != nil {
		return false
	}
	for _, f := range families {
		if f.GetName() == "ubnt_scrape_error" {
			return f.GetMetric()[0].GetGauge().GetValue() == 0
		}
	}
	return false
}

func TestOneLoginPerDevice(t *testing.T) {
	h := NewHandler(UbntConfig{Username: "u", Password: "p"})
	devices := []*device{newDevice(t, false), newDevice(t, false)}
	for i := 0; i < 5; i++ {
		for _, d := range devices {
			if !scrape(h, d) {
				t.Fatal("scrape failed")
			}
		}
	}
	for i, d := range devices {
		if n := d.loginCount(); n != 1 {
			t.Errorf("device %d: %d logins, want 1", i, n)
		}
	}
}

func TestConcurrentScrapes(t *testing.T) {
	h := NewHandler(UbntConfig{Username: "u", Password: "p"})
	devices := []*device{newDevice(t, false), newDevice(t, false)}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(d *device) {
			defer wg.Done()
			if !scrape(h, d) {
				t.Error("scrape failed")
			}
		}(devices[i%2])
	}
	wg.Wait()
	for i, d := range devices {
		if n := d.loginCount(); n != 1 {
			t.Errorf("device %d: %d logins, want 1", i, n)
		}
	}
}

func TestExpiredSessionLogsInAgain(t *testing.T) {
	h := NewHandler(UbntConfig{Username: "u", Password: "p"})
	d := newDevice(t, false)
	if !scrape(h, d) {
		t.Fatal("first scrape failed")
	}
	d.mu.Lock()
	d.tokens = map[string]bool{}
	d.mu.Unlock()
	if !scrape(h, d) {
		t.Fatal("scrape after expiry failed")
	}
	if n := d.loginCount(); n != 2 {
		t.Errorf("%d logins, want 2", n)
	}
}

func TestRefusedLoginIsNotRepeated(t *testing.T) {
	h := NewHandler(UbntConfig{Username: "u", Password: "bad"})
	bad, good := newDevice(t, true), newDevice(t, false)
	for i := 0; i < 3; i++ {
		if scrape(h, bad) {
			t.Fatal("scrape should fail")
		}
	}
	if n := bad.loginCount(); n != 1 {
		t.Errorf("%d logins on the refusing device, want 1", n)
	}
	if !scrape(h, good) {
		t.Error("a refusal on one device must not block another")
	}
}

// payloadDevice serves a fixed status.cgi payload after login.
func payloadDevice(t *testing.T, payload string) target {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth" {
			http.SetCookie(w, &http.Cookie{Name: "AIROS", Value: "tok", Path: "/"})
			return
		}
		if c, err := r.Cookie("AIROS"); err != nil || c.Value != "tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, payload)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	parts := strings.Split(u.Host, ":")
	return target{Scheme: "https", Host: parts[0], Port: parts[1], InsecureSkipVerify: true}
}

func chainSignals(t *testing.T, payload string) map[string]bool {
	t.Helper()
	h := NewHandler(UbntConfig{Username: "u", Password: "p"})
	set := NewMetricSet("")
	h.Update(set, payloadDevice(t, payload))
	families, err := set.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range families {
		if f.GetName() != "ubnt_cnx_peer_chain_signal_dbm" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[labels["peer"]+"/"+labels["chain"]] = true
		}
	}
	return got
}

// chainrssi may list more chains than chain_names names (or chain_names may
// be absent): the unnamed entries must be skipped, not crash the scrape.
func TestChainRssiLongerThanChainNames(t *testing.T) {
	payload := `{"host":{"hostname":"B1E"},
		"chain_names":[{"name":"Chain 0"}],
		"wireless":{"sta":[{"signal":-48,"rssi":48,"chainrssi":[-50,-52],
			"remote":{"signal":-49,"rssi":47,"chainrssi":[-51,-53]}}]}}`
	got := chainSignals(t, payload)
	if !got["local/Chain 0"] || !got["remote/Chain 0"] {
		t.Errorf("chain signals = %v, want local and remote Chain 0", got)
	}
	if len(got) != 2 {
		t.Errorf("chain signals = %v, want only the named chain", got)
	}
}

// A zero (inactive) chain must not hide the chains after it.
func TestZeroChainDoesNotHideLaterChains(t *testing.T) {
	payload := `{"host":{"hostname":"B1E"},
		"chain_names":[{"name":"Chain 0"},{"name":"Chain 1"}],
		"wireless":{"sta":[{"signal":-48,"rssi":48,"chainrssi":[0,-52],
			"remote":{"signal":-49,"rssi":47,"chainrssi":[0,-53]}}]}}`
	got := chainSignals(t, payload)
	if !got["local/Chain 1"] || !got["remote/Chain 1"] {
		t.Errorf("chain signals = %v, want local and remote Chain 1", got)
	}
	if got["local/Chain 0"] || got["remote/Chain 0"] {
		t.Errorf("chain signals = %v, zero chain should be skipped", got)
	}
}
