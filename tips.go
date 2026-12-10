package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// parseTips reads the -tips flag: tip percentages offered at the till, such
// as "5,10,15". "off" or empty turns the tip screen off.
func parseTips(s string) ([]int, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "off") {
		return nil, nil
	}
	var out []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 || n > 100 {
			return nil, fmt.Errorf("tip %q must be a whole percentage from 1 to 100", f)
		}
		out = append(out, n)
	}
	if len(out) > 4 {
		return nil, errors.New("at most 4 tip percentages fit on the screen")
	}
	return out, nil
}

// maxTip caps a tip so a fat-fingered custom amount can't go through: the
// sale amount itself, or 20.00 on small sales.
func maxTip(sale int64) int64 {
	return max(sale, 2000)
}

// tipMemo matches the end of a till memo with a tip, such as
// "40.00 AUD + tip 5.00 AUD". The dashboard parses the same format.
var tipMemo = regexp.MustCompile(`\d+\.\d\d [A-Z]{3} \+ tip (\d+)\.(\d\d) [A-Z]{3}$`)

// histPayment is the part of a spark-helper history entry tips need.
type histPayment struct {
	Kind      string `json:"kind"`
	Direction string `json:"direction"`
	Status    string `json:"status"`
	Memo      string `json:"memo"`
}

// tipsTaken adds up the tips in every completed incoming sale, the same way
// the dashboard does.
func tipsTaken(ps []histPayment) int64 {
	var sum int64
	for _, p := range ps {
		if p.Kind != "lightning" || p.Direction != "in" || p.Status != "done" {
			continue
		}
		if m := tipMemo.FindStringSubmatch(p.Memo); m != nil {
			whole, _ := strconv.ParseInt(m[1], 10, 64)
			cents, _ := strconv.ParseInt(m[2], 10, 64)
			sum += whole*100 + cents
		}
	}
	return sum
}

// payout records tips paid out to staff, so the dashboard can show what is
// still owed: all tips taken minus all payouts.
type payout struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Cents  int64     `json:"cents"`
	Method string    `json:"method"` // cash, lightning or other
	Note   string    `json:"note,omitempty"`
}

// payoutStore keeps payouts in a JSON file, rewritten whole on each change.
type payoutStore struct {
	mu   sync.Mutex
	path string
	list []payout
}

func openPayouts(dir string) (*payoutStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	st := &payoutStore{path: filepath.Join(dir, "tip-payouts.json")}
	data, err := os.ReadFile(st.path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &st.list); err != nil {
		return nil, fmt.Errorf("%s: %w", st.path, err)
	}
	return st, nil
}

// save writes the list to a temporary file and renames it over the old one,
// so a crash mid-write can't leave a half-written ledger. Callers hold mu.
func (st *payoutStore) save() error {
	data, err := json.MarshalIndent(st.list, "", "  ")
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

func (st *payoutStore) all() []payout {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]payout{}, st.list...)
}

// add records a payout of at most what is owed: taken (all tips ever)
// minus the payouts already recorded. Tips owed can't go below zero.
func (st *payoutStore) add(cents int64, method, note string, taken int64) (payout, error) {
	if cents <= 0 || cents > 100_000_000 {
		return payout{}, errors.New("payout amount must be positive")
	}
	switch method {
	case "cash", "lightning", "other":
	default:
		return payout{}, fmt.Errorf("unknown payout method %q", method)
	}
	if len(note) > 200 {
		note = note[:200]
	}
	id := make([]byte, 6)
	rand.Read(id)
	p := payout{ID: hex.EncodeToString(id), Time: time.Now().UTC(), Cents: cents,
		Method: method, Note: strings.TrimSpace(note)}

	st.mu.Lock()
	defer st.mu.Unlock()
	owed := taken
	for _, q := range st.list {
		owed -= q.Cents
	}
	if cents > owed {
		return payout{}, &overOwed{owed: max(owed, 0)}
	}
	st.list = append(st.list, p)
	if err := st.save(); err != nil {
		st.list = st.list[:len(st.list)-1]
		return payout{}, err
	}
	return p, nil
}

func (st *payoutStore) remove(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i, p := range st.list {
		if p.ID == id {
			old := st.list
			st.list = append(append([]payout{}, old[:i]...), old[i+1:]...)
			if err := st.save(); err != nil {
				st.list = old
				return err
			}
			return nil
		}
	}
	return errors.New("no such payout")
}

// overOwed refuses a payout bigger than the tips owed.
type overOwed struct{ owed int64 }

func (e *overOwed) Error() string {
	if e.owed == 0 {
		return "no tips are owed right now"
	}
	return fmt.Sprintf("only %d.%02d of tips is owed", e.owed/100, e.owed%100)
}

func (s *server) handlePayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Cents  int64  `json:"cents"`
		Method string `json:"method"`
		Note   string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var hist struct {
		Payments []histPayment `json:"payments"`
	}
	if err := s.spark.call(r.Context(), "/v1/history", map[string]any{}, &hist); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	p, err := s.payouts.add(req.Cents, req.Method, req.Note, tipsTaken(hist.Payments))
	var over *overOwed
	if errors.As(err, &over) && over.owed > 0 {
		err = fmt.Errorf("only %s of tips is owed", fmtCents(over.owed, s.rate.currency))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) handlePayoutDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if err := s.payouts.remove(r.URL.Query().Get("id")); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ownerPaths are only for the shop owner: takings, balance and the tip
// ledger.
var ownerPaths = map[string]bool{
	"/dashboard":              true,
	"/api/dashboard":          true,
	"/api/tips/payout":        true,
	"/api/tips/payout/delete": true,
	"/api/pay/quote":          true,
	"/api/pay/send":           true,
	"/api/pay/status":         true,
}

// keyGate locks the POS. The shop key opens the till; the owner key opens
// everything, including the dashboard. Visiting a page with ?k=<shop key>
// or ?o=<owner key> stores the key in a cookie for the calls that follow, so
// a bookmarked link is all a device needs. The key stays in the URL on
// purpose: an iOS home-screen app keeps its own cookie jar and bookmarks the
// URL as shown.
//
// With no owner key, the shop key opens the dashboard too. With no shop key,
// the till is open to anyone who can reach it.
type keyGate struct {
	shop, owner string
	next        http.Handler
}

// has reports whether the request carries key, by query parameter or
// cookie, and remembers a key given by parameter in a cookie.
func has(w http.ResponseWriter, r *http.Request, key, param, cookie string) bool {
	if key == "" {
		return false
	}
	match := func(s string) bool {
		return subtle.ConstantTimeCompare([]byte(s), []byte(key)) == 1
	}
	if v := r.URL.Query().Get(param); v != "" && match(v) {
		http.SetCookie(w, &http.Cookie{
			Name: cookie, Value: key, Path: "/", MaxAge: 365 * 24 * 3600,
			HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
		return true
	}
	c, err := r.Cookie(cookie)
	return err == nil && match(c.Value)
}

func (g keyGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	owner := has(w, r, g.owner, "o", "wavepos_owner")
	shop := g.shop == "" || has(w, r, g.shop, "k", "wavepos_key")
	ok := owner || shop
	if ownerPaths[r.URL.Path] && g.owner != "" {
		ok = owner
	}
	if !ok {
		http.Error(w, "Locked", http.StatusUnauthorized)
		return
	}
	// Paying out takes the owner key itself, so it's off with no owner key.
	if ownerOnlyPay(r.URL.Path) && !owner {
		http.Error(w, "Paying invoices needs the owner key", http.StatusForbidden)
		return
	}
	g.next.ServeHTTP(w, r)
}

// readKey loads a key file and insists on a key worth having.
func readKey(path, what string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s key: %w", what, err)
	}
	k := strings.TrimSpace(string(data))
	if len(k) < 16 {
		return "", fmt.Errorf("%s key in %s is shorter than 16 chars", what, path)
	}
	return k, nil
}
