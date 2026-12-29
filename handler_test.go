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
