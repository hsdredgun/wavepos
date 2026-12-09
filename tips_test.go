package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestParseTips(t *testing.T) {
	if got, err := parseTips("5, 10,15"); err != nil || len(got) != 3 || got[2] != 15 {
		t.Fatalf("parseTips: %v %v", got, err)
	}
	for _, off := range []string{"", "off", "OFF"} {
		if got, err := parseTips(off); err != nil || got != nil {
			t.Fatalf("parseTips(%q) = %v %v, want off", off, got, err)
		}
	}
	for _, bad := range []string{"0", "101", "x", "5,10,15,20,25"} {
		if _, err := parseTips(bad); err == nil {
			t.Errorf("parseTips(%q) accepted", bad)
		}
	}
}

func TestBillLabel(t *testing.T) {
	if got := billLabel(4500, 500, "AUD"); got != "40.00 AUD + tip 5.00 AUD" {
		t.Errorf("with tip: %q", got)
	}
	if got := billLabel(1250, 0, "AUD"); got != "12.50 AUD" {
		t.Errorf("no tip: %q", got)
	}
}

func TestMaxTip(t *testing.T) {
	if maxTip(4000) != 4000 || maxTip(300) != 2000 {
		t.Errorf("maxTip: %d %d", maxTip(4000), maxTip(300))
	}
}

func TestPayoutStore(t *testing.T) {
	dir := t.TempDir()
	st, err := openPayouts(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.add(500, "cash", "Friday")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.add(300, "lightning", ""); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		c int64
		m string
	}{{0, "cash"}, {-5, "cash"}, {100, "bitcoin"}} {
		if _, err := st.add(bad.c, bad.m, ""); err == nil {
			t.Errorf("add(%d, %q) accepted", bad.c, bad.m)
		}
	}
	if err := st.remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.remove("nope"); err == nil {
		t.Error("removing an unknown payout succeeded")
	}

	// It survives a restart.
	again, err := openPayouts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l := again.all(); len(l) != 1 || l[0].Cents != 300 || l[0].Method != "lightning" {
		t.Fatalf("after reopen: %+v", l)
	}
	if fi, err := os.Stat(filepath.Join(dir, "tip-payouts.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("ledger file: %v %v", fi, err)
	}
}

func TestKeyGate(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	const shop, owner = "shopshopshopshop", "ownerownerowner1"
	tests := []struct {
		name string
		gate keyGate
		url  string
		want int
	}{
		{"till, no key", keyGate{shop: shop, owner: owner}, "/", 401},
		{"till, shop key", keyGate{shop: shop, owner: owner}, "/?k=" + shop, 200},
		{"till, owner key", keyGate{shop: shop, owner: owner}, "/?o=" + owner, 200},
		{"dashboard, shop key", keyGate{shop: shop, owner: owner}, "/dashboard?k=" + shop, 401},
		{"payout, shop key", keyGate{shop: shop, owner: owner}, "/api/tips/payout?k=" + shop, 401},
		{"dashboard, owner key", keyGate{shop: shop, owner: owner}, "/dashboard?o=" + owner, 200},
		{"dashboard, shop key, no owner set", keyGate{shop: shop}, "/dashboard?k=" + shop, 200},
		{"wrong key", keyGate{shop: shop, owner: owner}, "/?k=" + owner, 401},
		{"unlocked till", keyGate{owner: owner}, "/", 200},
		{"unlocked till, dashboard", keyGate{owner: owner}, "/dashboard", 401},
		{"pay, owner key", keyGate{shop: shop, owner: owner}, "/api/pay/send?o=" + owner, 200},
		{"pay, shop key", keyGate{shop: shop, owner: owner}, "/api/pay/send?k=" + shop, 401},
		{"pay, shop key, no owner set", keyGate{shop: shop}, "/api/pay/send?k=" + shop, 403},
		{"pay, nothing set", keyGate{}, "/api/pay/quote", 403},
	}
	for _, tt := range tests {
		tt.gate.next = ok
		rec := httptest.NewRecorder()
		tt.gate.ServeHTTP(rec, httptest.NewRequest("GET", tt.url, nil))
		if rec.Code != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, rec.Code, tt.want)
		}
	}

	// The cookie set by ?o= opens the dashboard on the next request.
	g := keyGate{shop: shop, owner: owner, next: ok}
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest("GET", "/dashboard?o="+owner, nil))
	req := httptest.NewRequest("GET", "/api/dashboard", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("owner cookie: got %d", rec.Code)
	}
}
