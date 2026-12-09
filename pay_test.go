package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlePay(t *testing.T) {
	var got string
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.URL.Path + " " + string(b)
		if strings.Contains(string(b), "bad") {
			w.WriteHeader(400)
			io.WriteString(w, `{"message":"that invoice has expired"}`)
			return
		}
		io.WriteString(w, `{"amount_sat":100,"fee_sat":2}`)
	}))
	defer helper.Close()
	s := &server{pay: &sparkClient{base: helper.URL, hc: helper.Client()}}

	do := func(path, ctype, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		rec := httptest.NewRecorder()
		s.handlePay(rec, req)
		return rec
	}

	rec := do("/api/pay/quote", "application/json", `{"invoice":"lnbc1"}`)
	if rec.Code != 200 || got != `/v1/pay/quote {"invoice":"lnbc1"}` ||
		!strings.Contains(rec.Body.String(), `"fee_sat":2`) {
		t.Errorf("quote: %d %q, helper saw %q", rec.Code, rec.Body, got)
	}
	got = ""
	if rec := do("/api/pay/send", "text/plain", `{"invoice":"lnbc1"}`); rec.Code != 415 || got != "" {
		t.Errorf("form post: %d, helper saw %q", rec.Code, got)
	}
	rec = do("/api/pay/send", "application/json", `{"invoice":"bad"}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "expired") {
		t.Errorf("helper error: %d %q", rec.Code, rec.Body)
	}
}
