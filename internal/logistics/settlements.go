package logistics

import (
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

//go:embed settlements.html
var settlementsPage []byte

// MountSettlements serves the money desk: what each buyer app owes us and what each rider is owed.
// It uses the same admin key as the complaints desk and stays off without one.
func (s *Service) MountSettlements(r chi.Router) {
	if len(s.cfg.AdminToken) < minAdminToken {
		return
	}
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
		_, _ = w.Write(settlementsPage)
	})
	r.Route("/api", func(r chi.Router) {
		r.Use(s.requireAdmin)
		r.Get("/summary", s.settlementSummary)
		r.Get("/payouts", s.duePayouts)
		r.Post("/payouts/pay", s.payRider)
		r.Get("/receivables", s.receivables)
		r.Post("/receivables/receive", s.receiveFromBuyer)
		r.Get("/orders.csv", s.settlementCSV)
	})
}

// record writes a row for every finished order that does not have one yet. The amounts are
// fixed here, so they stay as they were even if the fee settings change later.
func (s *Service) record(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO logistics_settlements (order_id, bap_id, driver_id, outcome, billable, platform_fee, rider_amount, completed_at, payout_due)
		SELECT o.id, o.bap_id, o.driver_id,
			CASE o.state WHEN 'Order-delivered' THEN 'delivered' WHEN 'RTO-Delivered' THEN 'returned' ELSE 'cancelled' END,
			a.amount, f.fee, a.amount - f.fee, c.at, ((c.at AT TIME ZONE 'Asia/Kolkata')::date + 1)
		FROM logistics_orders o
		CROSS JOIN LATERAL (SELECT COALESCE(o.returned_at, o.delivered_at, o.updated_at) AS at) c
		CROSS JOIN LATERAL (SELECT (CASE WHEN o.state = 'Cancelled' THEN COALESCE(o.cancel_charge, 0) ELSE o.fee END + o.return_charge) AS amount) a
		CROSS JOIN LATERAL (SELECT CASE WHEN o.driver_id IS NULL THEN a.amount ELSE round(a.amount * $1::numeric / 100, 2) END AS fee) f
		WHERE o.state IN ('Order-delivered', 'RTO-Delivered', 'Cancelled') AND a.amount > 0
		ON CONFLICT (order_id) DO NOTHING`, s.cfg.PlatformFeePercent)
	return err
}

func (s *Service) today() string { return s.now().In(ist).Format("2006-01-02") }

// day reads a YYYY-MM-DD query value, falling back when it is missing or not a date.
func day(raw, fallback string) string {
	if _, err := time.Parse("2006-01-02", raw); err != nil {
		return fallback
	}
	return raw
}

func (s *Service) settlementSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.record(ctx); err != nil {
		adminFailure(w, err)
		return
	}
	to := day(r.URL.Query().Get("to"), s.today())
	from := day(r.URL.Query().Get("from"), s.now().In(ist).AddDate(0, 0, -29).Format("2006-01-02"))
	rows, err := s.pool.Query(ctx, `
		SELECT (completed_at AT TIME ZONE 'Asia/Kolkata')::date::text, count(*), sum(billable)::float8, sum(platform_fee)::float8, sum(rider_amount)::float8,
			coalesce(sum(rider_amount) FILTER (WHERE payout_status = 'pending'), 0)::float8,
			coalesce(sum(billable) FILTER (WHERE receivable_status = 'expected'), 0)::float8
		FROM logistics_settlements
		WHERE (completed_at AT TIME ZONE 'Asia/Kolkata')::date BETWEEN $1::date AND $2::date
		GROUP BY 1 ORDER BY 1 DESC`, from, to)
	if err != nil {
		adminFailure(w, err)
		return
	}
	defer rows.Close()
	days := []map[string]any{}
	total := map[string]float64{"orders": 0, "billable": 0, "platformFee": 0, "riderAmount": 0, "riderUnpaid": 0, "notReceived": 0}
	for rows.Next() {
		var date string
		var n int
		var billable, platform, riders, unpaid, notReceived float64
		if err := rows.Scan(&date, &n, &billable, &platform, &riders, &unpaid, &notReceived); err != nil {
			adminFailure(w, err)
			return
		}
		days = append(days, map[string]any{"date": date, "orders": n, "billable": billable, "platformFee": platform,
			"riderAmount": riders, "riderUnpaid": unpaid, "notReceived": notReceived})
		total["orders"] += float64(n)
		total["billable"] += billable
		total["platformFee"] += platform
		total["riderAmount"] += riders
		total["riderUnpaid"] += unpaid
		total["notReceived"] += notReceived
	}
	if err := rows.Err(); err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "days": days, "total": total, "platformFeePercent": s.cfg.PlatformFeePercent})
}

type payoutRow struct {
	DriverID string  `json:"driverId"`
	Name     string  `json:"name"`
	Phone    string  `json:"phone"`
	Holder   string  `json:"accountHolder"`
	Account  string  `json:"account"`
	IFSC     string  `json:"ifsc"`
	Orders   int     `json:"orders"`
	Amount   float64 `json:"amount"`
	Oldest   string  `json:"oldest"`
}

// mask keeps only the last four digits of an account number on screen.
func mask(account string) string {
	if len(account) <= 4 {
		return account
	}
	return strings.Repeat("•", len(account)-4) + account[len(account)-4:]
}

// duePayouts lists riders owed money for days that are over, one line per rider.
func (s *Service) duePayouts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.record(ctx); err != nil {
		adminFailure(w, err)
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT d.id::text, coalesce(d.full_name, ''), coalesce(u.phone, ''), coalesce(d.bank_account_holder_name, ''),
			coalesce(d.bank_account_number, ''), coalesce(d.bank_ifsc, ''), count(*), sum(x.rider_amount)::float8, min(x.payout_due)::text
		FROM logistics_settlements x
		JOIN driver_profiles d ON d.id = x.driver_id JOIN users u ON u.id = d.user_id
		WHERE x.payout_status = 'pending' AND x.payout_due <= $1::date AND x.rider_amount > 0
		GROUP BY d.id, d.full_name, u.phone, d.bank_account_holder_name, d.bank_account_number, d.bank_ifsc
		ORDER BY min(x.payout_due), d.full_name`, s.today())
	if err != nil {
		adminFailure(w, err)
		return
	}
	defer rows.Close()
	list := []payoutRow{}
	for rows.Next() {
		var p payoutRow
		if err := rows.Scan(&p.DriverID, &p.Name, &p.Phone, &p.Holder, &p.Account, &p.IFSC, &p.Orders, &p.Amount, &p.Oldest); err != nil {
			adminFailure(w, err)
			return
		}
		p.Account = mask(p.Account)
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payouts": list, "today": s.today()})
}

type markBody struct {
	DriverID  string `json:"driverId"`
	BapID     string `json:"bapId"`
	UpTo      string `json:"upTo"`
	Reference string `json:"reference"`
}

// readMark checks the common parts of a "mark as paid / received" request.
func (s *Service) readMark(w http.ResponseWriter, r *http.Request) (markBody, bool) {
	var b markBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return b, false
	}
	b.Reference = strings.TrimSpace(b.Reference)
	if b.Reference == "" || len(b.Reference) > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enter the bank reference (UTR) of the transfer, up to 100 characters"})
		return b, false
	}
	if _, err := time.Parse("2006-01-02", b.UpTo); err != nil || b.UpTo > s.today() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "upTo must be a date up to today, as YYYY-MM-DD"})
		return b, false
	}
	return b, true
}

// payRider records a bank transfer to one rider, covering every day they are owed up to a date.
func (s *Service) payRider(w http.ResponseWriter, r *http.Request) {
	b, ok := s.readMark(w, r)
	if !ok {
		return
	}
	var n int
	var amount float64
	err := s.pool.QueryRow(r.Context(), `
		WITH paid AS (
			UPDATE logistics_settlements SET payout_status = 'paid', payout_ref = $3, paid_at = now()
			WHERE driver_id::text = $1 AND payout_status = 'pending' AND payout_due <= $2::date AND rider_amount > 0
			RETURNING rider_amount)
		SELECT count(*), coalesce(sum(rider_amount), 0)::float8 FROM paid`, b.DriverID, b.UpTo, b.Reference).Scan(&n, &amount)
	if err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": n, "amount": amount})
}

func (s *Service) receivables(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.record(ctx); err != nil {
		adminFailure(w, err)
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT bap_id, count(*), sum(billable)::float8, min((completed_at AT TIME ZONE 'Asia/Kolkata')::date)::text
		FROM logistics_settlements WHERE receivable_status = 'expected' GROUP BY bap_id ORDER BY min(completed_at)`)
	if err != nil {
		adminFailure(w, err)
		return
	}
	defer rows.Close()
	list := []map[string]any{}
	for rows.Next() {
		var bap, oldest string
		var n int
		var amount float64
		if err := rows.Scan(&bap, &n, &amount, &oldest); err != nil {
			adminFailure(w, err)
			return
		}
		list = append(list, map[string]any{"bapId": bap, "orders": n, "amount": amount, "oldest": oldest})
	}
	if err := rows.Err(); err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"receivables": list, "today": s.today()})
}

// receiveFromBuyer records a payment from a buyer app, covering its orders finished up to a date.
func (s *Service) receiveFromBuyer(w http.ResponseWriter, r *http.Request) {
	b, ok := s.readMark(w, r)
	if !ok {
		return
	}
	var n int
	var amount float64
	err := s.pool.QueryRow(r.Context(), `
		WITH got AS (
			UPDATE logistics_settlements SET receivable_status = 'received', received_ref = $3, received_at = now()
			WHERE bap_id = $1 AND receivable_status = 'expected' AND (completed_at AT TIME ZONE 'Asia/Kolkata')::date <= $2::date
			RETURNING billable)
		SELECT count(*), coalesce(sum(billable), 0)::float8 FROM got`, b.BapID, b.UpTo, b.Reference).Scan(&n, &amount)
	if err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": n, "amount": amount})
}

// safeCell stops a spreadsheet from running a value that came from outside as a formula.
func safeCell(v string) string {
	if v != "" && strings.ContainsAny(v[:1], "=+-@\t\r") {
		return "'" + v
	}
	return v
}

func (s *Service) settlementCSV(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.record(ctx); err != nil {
		adminFailure(w, err)
		return
	}
	to := day(r.URL.Query().Get("to"), s.today())
	from := day(r.URL.Query().Get("from"), s.now().In(ist).AddDate(0, 0, -29).Format("2006-01-02"))
	rows, err := s.pool.Query(ctx, `
		SELECT (x.completed_at AT TIME ZONE 'Asia/Kolkata')::text, x.bap_id, o.order_id, x.outcome, x.billable::text, x.platform_fee::text, x.rider_amount::text,
			coalesce(d.full_name, ''), x.payout_due::text, x.payout_status, coalesce(x.payout_ref, ''), x.receivable_status, coalesce(x.received_ref, '')
		FROM logistics_settlements x JOIN logistics_orders o ON o.id = x.order_id LEFT JOIN driver_profiles d ON d.id = x.driver_id
		WHERE (x.completed_at AT TIME ZONE 'Asia/Kolkata')::date BETWEEN $1::date AND $2::date
		ORDER BY x.completed_at`, from, to)
	if err != nil {
		adminFailure(w, err)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="settlements-`+from+`-to-`+to+`.csv"`)
	out := csv.NewWriter(w)
	_ = out.Write([]string{"completed_at_ist", "buyer_app", "order_id", "outcome", "billable_inr", "platform_fee_inr", "rider_inr", "rider", "payout_due", "payout_status", "payout_ref", "received_status", "received_ref"})
	for rows.Next() {
		cells := make([]string, 13)
		ptrs := make([]any, 13)
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return
		}
		for i := range cells {
			cells[i] = safeCell(cells[i])
		}
		_ = out.Write(cells)
	}
	out.Flush()
}
