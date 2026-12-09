// wavepos is a tiny fiat point-of-sale in front of a Spark wallet (run by
// spark-helper): punch an amount, get a Lightning invoice QR, see it go green.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

//go:embed index.html dashboard.html
var static embed.FS

const (
	// qrLife is how long a QR is shown before the till offers a fresh one.
	qrLife = 15 * time.Minute

	// watchLife is how long every invoice is watched for payment, including
	// replaced, timed-out and cancelled ones. It outlives the invoice expiry
	// so a late payment is always noticed.
	watchLife = 65 * time.Minute

	// keepLife is how long a finished bill stays queryable.
	keepLife = 2 * time.Hour
)

// zeroDecimal lists currencies without cents. The keypad works in cents, so
// they aren't supported.
var zeroDecimal = map[string]bool{
	"JPY": true, "KRW": true, "VND": true, "CLP": true, "ISK": true,
	"PYG": true, "UGX": true, "XAF": true, "XOF": true, "IDR": true,
}

// sparkClient talks to spark-helper, which holds the Spark wallet.
type sparkClient struct {
	base string
	hc   *http.Client
}

func (w *sparkClient) call(ctx context.Context, path string, req, resp any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, w.base+path,
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")

	res, err := w.hc.Do(r)
	if err != nil {
		return fmt.Errorf("spark-helper unreachable: %w", err)
	}
	defer res.Body.Close()
	// The full payment history can run to several megabytes.
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			return errors.New(e.Message)
		}
		return fmt.Errorf("spark-helper: HTTP %d", res.StatusCode)
	}
	return json.Unmarshal(data, resp)
}

// rateCache holds the BTC price in the configured fiat currency, refreshed at
// most once a minute.
type rateCache struct {
	mu       sync.Mutex
	currency string
	price    float64
	at       time.Time
	hc       *http.Client
}

func (c *rateCache) get(ctx context.Context) (float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.price > 0 && time.Since(c.at) < time.Minute {
		return c.price, nil
	}
	p, err := c.coinbase(ctx)
	if err != nil {
		log.Printf("coinbase rate: %v, trying kraken", err)
		p, err = c.kraken(ctx)
	}
	if err != nil {
		// A slightly stale price beats refusing the sale.
		if c.price > 0 && time.Since(c.at) < 10*time.Minute {
			return c.price, nil
		}
		return 0, err
	}
	c.price, c.at = p, time.Now()
	return p, nil
}

func (c *rateCache) fetch(ctx context.Context, url string, v any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := c.hc.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(v)
}

func (c *rateCache) coinbase(ctx context.Context) (float64, error) {
	var v struct {
		Data struct {
			Amount string `json:"amount"`
		} `json:"data"`
	}
	url := "https://api.coinbase.com/v2/prices/BTC-" + c.currency + "/spot"
	if err := c.fetch(ctx, url, &v); err != nil {
		return 0, err
	}
	return parsePrice(v.Data.Amount)
}

func (c *rateCache) kraken(ctx context.Context) (float64, error) {
	var v struct {
		Error  []string `json:"error"`
		Result map[string]struct {
			C []string `json:"c"`
		} `json:"result"`
	}
	url := "https://api.kraken.com/0/public/Ticker?pair=XBT" + c.currency
	if err := c.fetch(ctx, url, &v); err != nil {
		return 0, err
	}
	for _, t := range v.Result {
		if len(t.C) > 0 {
			return parsePrice(t.C[0])
		}
	}
	return 0, fmt.Errorf("kraken: no price %v", v.Error)
}

func parsePrice(s string) (float64, error) {
	p, err := strconv.ParseFloat(s, 64)
	if err != nil || p <= 0 || math.IsInf(p, 0) {
		return 0, fmt.Errorf("bad price %q", s)
	}
	return p, nil
}

// satsFor converts fiat cents to sats at price (fiat per BTC).
func satsFor(cents int64, price float64) int64 {
	return int64(math.Round(float64(cents) / 100 / price * 1e8))
}

// fmtCents renders cents as "12.50 AUD".
func fmtCents(c int64, cur string) string {
	return fmt.Sprintf("%d.%02d %s", c/100, c%100, cur)
}

// invoice is one Lightning invoice created for a part of a bill.
type invoice struct {
	id      string // Spark lightning receive request id
	bolt11  string
	qr      string // PNG data URL
	part    int
	cents   int64
	sats    int64
	created time.Time
	paid    bool
	failed  bool
}

// watched reports whether the invoice can still be paid and needs checking.
func (in *invoice) watched() bool {
	return !in.paid && !in.failed && time.Since(in.created) < watchLife
}

// bill is one sale. The server owns its state so that a reload, a cancel or
// a retry can never lose track of a payment.
type bill struct {
	id       string
	total    int64   // cents: sale plus tip
	tip      int64   // cents of total that are a tip
	parts    []int64 // cents per part
	paid     []bool  // per part
	cur      int     // first unpaid part
	invoices []*invoice
	state    string // open, paid, cancelled
	paidC    int64  // cents of distinct paid parts
	extraC   int64  // cents paid twice for the same part
	err      string // last invoice creation error
	creating bool   // an invoice request is in flight
	touched  time.Time
}

// current returns the newest invoice for the current part, if any.
func (b *bill) current() *invoice {
	for i := len(b.invoices) - 1; i >= 0; i-- {
		if b.invoices[i].part == b.cur {
			return b.invoices[i]
		}
	}
	return nil
}

type notice struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type server struct {
	spark    *sparkClient
	pay      *sparkClient // the same helper, with time for a payment to go out
	rate     *rateCache
	memo     string
	maxCents int64 // largest bill, so a fat-fingered amount can't go through
	tips     []int // tip percentages offered at the till; none turns tips off
	payouts  *payoutStore

	mu      sync.Mutex
	bills   map[string]*bill
	notices []notice
	nextNID int
}

// addNotice records something staff must act on, such as an overpayment.
// Callers hold s.mu.
func (s *server) addNotice(format string, args ...any) {
	s.nextNID++
	n := notice{ID: s.nextNID, Text: fmt.Sprintf(format, args...)}
	s.notices = append(s.notices, n)
	log.Printf("NOTICE: %s", n.Text)
}

// status asks spark-helper whether an invoice is pending, paid, failed or
// stuck (paid, but Spark couldn't move it into the wallet).
func (s *server) status(ctx context.Context, id string) (string, error) {
	var res struct {
		Status string `json:"status"`
	}
	err := s.spark.call(ctx, "/v1/invoice/status", map[string]any{"id": id}, &res)
	if err != nil {
		return "", err
	}
	switch res.Status {
	case "paid", "failed", "stuck":
		return res.Status, nil
	}
	return "pending", nil
}

// newInvoice creates the invoice for b's current part. A second call while
// one is in flight does nothing, so a double-tapped Retry is harmless.
func (s *server) newInvoice(ctx context.Context, b *bill) {
	s.mu.Lock()
	if b.creating || b.state != "open" || b.cur >= len(b.parts) {
		s.mu.Unlock()
		return
	}
	b.creating = true
	part, cents := b.cur, b.parts[b.cur]
	label := billLabel(b.total, b.tip, s.rate.currency)
	s.mu.Unlock()

	in, err := s.makeInvoice(ctx, part, cents, label)

	s.mu.Lock()
	defer s.mu.Unlock()
	b.creating = false
	b.touched = time.Now()
	if err != nil {
		b.err = err.Error()
		log.Printf("bill %s part %d: %v", b.id, part+1, err)
		return
	}
	b.err = ""
	// Keep it even if the bill was cancelled meanwhile: it can still be
	// paid, so it must be watched.
	b.invoices = append(b.invoices, in)
}

// billLabel is what goes in the invoice memo after the shop's prefix, e.g.
// "40.00 AUD + tip 5.00 AUD". The dashboard reads sales and tips back from
// it, so keep the format stable.
func billLabel(total, tip int64, cur string) string {
	if tip <= 0 {
		return fmtCents(total, cur)
	}
	return fmtCents(total-tip, cur) + " + tip " + fmtCents(tip, cur)
}

func (s *server) makeInvoice(ctx context.Context, part int, cents int64,
	label string) (*invoice, error) {

	cur := s.rate.currency
	price, err := s.rate.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("no BTC/%s rate: %w", cur, err)
	}
	sats := satsFor(cents, price)
	if sats < 1 {
		return nil, errors.New("amount too small")
	}

	var recv struct {
		ID      string `json:"id"`
		Invoice string `json:"invoice"`
	}
	err = s.spark.call(ctx, "/v1/invoice/create", map[string]any{
		"amt_sat": sats,
		"memo":    strings.TrimSpace(s.memo + " " + label),
	}, &recv)
	if err != nil {
		return nil, err
	}
	if recv.Invoice == "" || recv.ID == "" {
		return nil, errors.New("spark-helper returned no invoice")
	}

	// Uppercase keeps the QR in alphanumeric mode: smaller, easier to scan.
	png, err := qrcode.Encode(strings.ToUpper("lightning:"+recv.Invoice),
		qrcode.Medium, 640)
	if err != nil {
		return nil, err
	}
	log.Printf("invoice %s: %s = %d sats @ %.0f", recv.ID, label, sats, price)
	return &invoice{
		id: recv.ID, bolt11: recv.Invoice, part: part, cents: cents,
		sats: sats, created: time.Now(),
		qr: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
	}, nil
}

// settle applies a status result to an invoice and its bill. Callers hold
// s.mu.
func (s *server) settle(b *bill, in *invoice, status string) {
	cur := s.rate.currency
	switch {
	case status == "failed":
		in.failed = true
	case status == "stuck":
		// Not counted as paid, but staff must know before refunding.
		in.failed = true
		b.touched = time.Now()
		s.addNotice("Bill %s: the customer paid %s, but Spark couldn't move it "+
			"into the wallet. Check the spark-helper log and the wallet before "+
			"refunding or charging again.", b.id, fmtCents(in.cents, cur))
	case status == "paid" && !in.paid:
		in.paid = true
		b.touched = time.Now()
		if b.paid[in.part] {
			b.extraC += in.cents
			s.addNotice("Bill %s: payment %d was paid twice. The customer "+
				"overpaid %s, refund them.", b.id, in.part+1, fmtCents(in.cents, cur))
			return
		}
		b.paid[in.part] = true
		b.paidC += in.cents
		if b.state == "cancelled" {
			s.addNotice("Bill %s was cancelled, but %s was paid on it "+
				"afterwards. Refund the customer or count it towards their bill.",
				b.id, fmtCents(in.cents, cur))
		}
		for b.cur < len(b.parts) && b.paid[b.cur] {
			b.cur++
		}
		if b.state == "open" && b.cur == len(b.parts) {
			b.state = "paid"
		}
	}
}

// watch checks every invoice of a bill, one request at a time, until none
// can be paid any more, and moves the bill on to its next part.
func (s *server) watch(b *bill) {
	for {
		time.Sleep(2 * time.Second)

		s.mu.Lock()
		var todo []*invoice
		for _, in := range b.invoices {
			if in.watched() {
				todo = append(todo, in)
			}
		}
		if b.state == "open" && len(todo) == 0 && !b.creating &&
			time.Since(b.touched) > watchLife {
			b.state = "cancelled" // abandoned without Cancel
		}
		done := b.state != "open" && len(todo) == 0 && !b.creating
		s.mu.Unlock()

		if done {
			time.AfterFunc(keepLife, func() {
				s.mu.Lock()
				delete(s.bills, b.id)
				s.mu.Unlock()
			})
			return
		}

		for _, in := range todo {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			st, err := s.status(ctx, in.id)
			cancel()
			if err != nil {
				log.Printf("status %s: %v", in.id, err)
				continue
			}
			s.mu.Lock()
			s.settle(b, in, st)
			s.mu.Unlock()
		}

		// After a part is paid, line up the next one.
		s.mu.Lock()
		next := b.state == "open" && b.cur < len(b.parts) &&
			b.current() == nil && b.err == "" && !b.creating
		s.mu.Unlock()
		if next {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			s.newInvoice(ctx, b)
			cancel()
		}
	}
}

// billView is what the till sees.
type billView struct {
	ID         string   `json:"id"`
	State      string   `json:"state"`
	TotalCents int64    `json:"total_cents"`
	TipCents   int64    `json:"tip_cents"`
	PaidCents  int64    `json:"paid_cents"`
	ExtraCents int64    `json:"extra_cents"`
	Part       int      `json:"part"`  // 1-based current part
	Parts      int      `json:"parts"` // number of parts
	Error      string   `json:"error,omitempty"`
	Current    *qrView  `json:"current,omitempty"`
	CanRetry   bool     `json:"can_retry"`
	Notices    []notice `json:"notices"`
}

type qrView struct {
	Cents   int64  `json:"cents"`
	Sats    int64  `json:"sats"`
	Invoice string `json:"invoice"`
	QR      string `json:"qr"`
}

// view snapshots a bill for the till. Callers hold s.mu.
func (s *server) view(b *bill) billView {
	v := billView{
		ID: b.id, State: b.state, TotalCents: b.total, TipCents: b.tip, PaidCents: b.paidC,
		ExtraCents: b.extraC, Part: min(b.cur+1, len(b.parts)),
		Parts: len(b.parts), Error: b.err, Notices: s.notices,
	}
	if b.state != "open" {
		return v
	}
	in := b.current()
	fresh := in != nil && !in.failed && time.Since(in.created) < qrLife
	if fresh && b.err == "" {
		v.Current = &qrView{Cents: in.cents, Sats: in.sats, Invoice: in.bolt11, QR: in.qr}
	}
	v.CanRetry = !b.creating && (!fresh || b.err != "")
	return v
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	log.Printf("error: %v", err)
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (s *server) handleRate(w http.ResponseWriter, r *http.Request) {
	p, err := s.rate.get(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	s.mu.Lock()
	notices := s.notices
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"btc_price": p,
		"currency":  s.rate.currency,
		"tips":      s.tips,
		"notices":   notices,
	})
}

// handleDashboard gathers what the dashboard shows: balance, sweep status,
// recent payments and the current BTC price.
func (s *server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var bal json.RawMessage
	if err := s.spark.call(ctx, "/v1/balance", map[string]any{}, &bal); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	var hist struct {
		Payments json.RawMessage `json:"payments"`
	}
	if err := s.spark.call(ctx, "/v1/history", map[string]any{}, &hist); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	// A missing price only blanks the fiat columns.
	price, err := s.rate.get(ctx)
	if err != nil {
		log.Printf("dashboard rate: %v", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"currency":  s.rate.currency,
		"btc_price": price,
		"balance":   bal,
		"payments":  hist.Payments,
		"payouts":   s.payouts.all(),
	})
}

// handleNewBill starts a sale: create its invoice and start watching.
func (s *server) handleNewBill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Cents    int64 `json:"cents"`
		TipCents int64 `json:"tip_cents"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Cents <= 0 || req.Cents > s.maxCents {
		writeErr(w, http.StatusBadRequest,
			fmt.Errorf("amount must be between 0.01 and %d", s.maxCents/100))
		return
	}

	if req.TipCents < 0 || req.TipCents > maxTip(req.Cents) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("tip can be at most %s",
			fmtCents(maxTip(req.Cents), s.rate.currency)))
		return
	}
	total := req.Cents + req.TipCents

	// Spark has no per-payment limit, so a bill is always one part. The
	// part bookkeeping stays: it tracks retried QRs and double payments.
	parts := []int64{total}
	id := make([]byte, 4)
	rand.Read(id)
	b := &bill{
		id: hex.EncodeToString(id), total: total, tip: req.TipCents, parts: parts,
		paid: make([]bool, len(parts)), state: "open", touched: time.Now(),
	}
	s.newInvoice(r.Context(), b)

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(b.invoices) == 0 {
		// Nothing was created, so there's nothing to watch: refuse outright.
		writeErr(w, http.StatusConflict, errors.New(b.err))
		return
	}
	s.bills[b.id] = b
	go s.watch(b)
	writeJSON(w, http.StatusOK, s.view(b))
}

// lookup finds the bill named by ?id=. Callers hold s.mu.
func (s *server) lookup(w http.ResponseWriter, r *http.Request) *bill {
	b := s.bills[r.URL.Query().Get("id")]
	if b == nil {
		writeErr(w, http.StatusNotFound, errors.New("no such bill"))
	}
	return b
}

func (s *server) handleBill(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.lookup(w, r); b != nil {
		writeJSON(w, http.StatusOK, s.view(b))
	}
}

// handleRetry makes a fresh QR for the current part. It's a no-op while the
// current QR is still fresh, so tapping twice can't create extra invoices.
func (s *server) handleRetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	b := s.lookup(w, r)
	if b == nil {
		s.mu.Unlock()
		return
	}
	retry := s.view(b).CanRetry
	if retry {
		b.err = ""
	}
	s.mu.Unlock()

	if retry {
		s.newInvoice(r.Context(), b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.view(b))
}

// handleCancel stops a bill. Its invoices are still watched, so a payment
// that arrives afterwards raises a notice instead of going unnoticed.
func (s *server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.lookup(w, r)
	if b == nil {
		return
	}
	if b.state == "open" {
		b.state = "cancelled"
		log.Printf("bill %s cancelled with %s paid", b.id, fmtCents(b.paidC, s.rate.currency))
	}
	writeJSON(w, http.StatusOK, s.view(b))
}

// handleAck dismisses a notice once staff have dealt with it.
func (s *server) handleAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	id, _ := strconv.Atoi(r.URL.Query().Get("id"))
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.notices[:0:0]
	for _, n := range s.notices {
		if n.ID != id {
			kept = append(kept, n)
		}
	}
	s.notices = kept
	writeJSON(w, http.StatusOK, map[string]any{"notices": s.notices})
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	sparkURL := flag.String("spark", "http://127.0.0.1:10040", "spark-helper URL")
	currency := flag.String("currency", "AUD",
		"fiat currency code with cents, e.g. AUD, USD, EUR")
	memo := flag.String("memo", "", "invoice memo prefix, e.g. your shop name")
	maxBill := flag.Int64("max-bill", 1000,
		"largest bill in whole currency units, against fat-fingered amounts")
	keyFile := flag.String("key-file", "",
		"file holding the shop key (opens the till); empty leaves the till unlocked")
	ownerKeyFile := flag.String("owner-key-file", "",
		"file holding the owner key (opens the dashboard); empty lets the shop key open it")
	tipsFlag := flag.String("tips", "5,10,15",
		"tip percentages offered after Charge (a Custom button is always added), or off")
	dataDir := flag.String("data-dir", "/var/lib/wavepos", "where the tip payout ledger is kept")
	icon := flag.String("icon", "",
		"PNG shown as the browser tab and home-screen icon (180x180 works best)")
	flag.Parse()

	cur := strings.ToUpper(*currency)
	if zeroDecimal[cur] {
		log.Fatalf("-currency %s has no cents, which WavePos doesn't support yet", cur)
	}
	if *maxBill < 1 || *maxBill > 1e9 {
		log.Fatal("-max-bill must be between 1 and 1000000000")
	}
	tips, err := parseTips(*tipsFlag)
	if err != nil {
		log.Fatalf("-tips: %v", err)
	}
	payouts, err := openPayouts(*dataDir)
	if err != nil {
		log.Fatalf("tip ledger: %v", err)
	}

	hc := &http.Client{Timeout: 30 * time.Second}
	s := &server{
		spark: &sparkClient{base: strings.TrimRight(*sparkURL, "/"), hc: hc},
		pay: &sparkClient{base: strings.TrimRight(*sparkURL, "/"),
			hc: &http.Client{Timeout: 2 * time.Minute}},
		rate: &rateCache{currency: cur,
			hc: &http.Client{Timeout: 10 * time.Second}},
		memo:     *memo,
		maxCents: *maxBill * 100,
		tips:     tips,
		payouts:  payouts,
		bills:    make(map[string]*bill),
	}

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(static)))
	mux.HandleFunc("/api/rate", s.handleRate)
	mux.HandleFunc("/api/dashboard", s.handleDashboard)
	mux.HandleFunc("/api/tips/payout", s.handlePayout)
	mux.HandleFunc("/api/tips/payout/delete", s.handlePayoutDelete)
	for p := range payPaths {
		mux.HandleFunc(p, s.handlePay)
	}
	mux.HandleFunc("/dashboard", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, static, "dashboard.html")
	})
	mux.HandleFunc("/api/bill/new", s.handleNewBill)
	mux.HandleFunc("/api/bill", s.handleBill)
	mux.HandleFunc("/api/bill/retry", s.handleRetry)
	mux.HandleFunc("/api/bill/cancel", s.handleCancel)
	mux.HandleFunc("/api/notice/ack", s.handleAck)
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		if *icon == "" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, *icon)
	})

	gate := keyGate{next: mux}
	if *keyFile != "" {
		if gate.shop, err = readKey(*keyFile, "shop"); err != nil {
			log.Fatal(err)
		}
	}
	if *ownerKeyFile != "" {
		if gate.owner, err = readKey(*ownerKeyFile, "owner"); err != nil {
			log.Fatal(err)
		}
		if gate.owner == gate.shop {
			log.Fatal("the owner key must differ from the shop key")
		}
	} else {
		log.Printf("no -owner-key-file: anyone with the shop key can open the dashboard")
	}

	log.Printf("wavepos listening on %s (spark-helper %s, %s, locked=%v, owner key=%v, tips=%v)",
		*listen, *sparkURL, cur, *keyFile != "", *ownerKeyFile != "", tips)
	log.Fatal(http.ListenAndServe(*listen, gate))
}
