package coupons

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/db"
)

type Offer struct {
	ID            string     `json:"id"`
	Code          string     `json:"code"`
	Title         string     `json:"title"`
	Description   *string    `json:"description"`
	DiscountType  string     `json:"discountType"`
	DiscountValue string     `json:"discountValue"`
	MaxDiscount   *string    `json:"maxDiscount"`
	MinFare       *string    `json:"minFare"`
	UsageLimit    *int       `json:"usageLimit"`
	UsageCount    int        `json:"usageCount"`
	IsActive      bool       `json:"isActive"`
	ExpiresAt     *time.Time `json:"expiresAt"`
	CreatedAt     *time.Time `json:"createdAt"`
}

const offerCols = `id::text, code, title, description, discount_type, discount_value::text,
	max_discount::text, min_fare::text, usage_limit, usage_count, is_active, expires_at, created_at`

const redeemable = `is_active = true
	AND (expires_at IS NULL OR expires_at > now())
	AND (usage_limit IS NULL OR usage_count < usage_limit)`

func scanOffer(row pgx.Row) (*Offer, error) {
	var o Offer
	err := row.Scan(&o.ID, &o.Code, &o.Title, &o.Description, &o.DiscountType, &o.DiscountValue,
		&o.MaxDiscount, &o.MinFare, &o.UsageLimit, &o.UsageCount, &o.IsActive, &o.ExpiresAt, &o.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &o, nil
}

type Service struct{ pool *db.Pool }

func New(pool *db.Pool) *Service { return &Service{pool: pool} }

func NormalizeCode(code string) string { return strings.ToUpper(strings.TrimSpace(code)) }

// Available lists offers the user can still redeem.
func (s *Service) Available(ctx context.Context, userID string) ([]Offer, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+offerCols+` FROM offers WHERE `+redeemable+`
		 AND id NOT IN (SELECT offer_id FROM coupon_usages WHERE user_id = $1)`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Offer{}
	for rows.Next() {
		o, err := scanOffer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// Find returns a redeemable offer, optionally excluding ones the user already used. It returns nil when none matches.
func (s *Service) Find(ctx context.Context, code string, excludeUsedBy string) (*Offer, error) {
	query := `SELECT ` + offerCols + ` FROM offers WHERE code = $1 AND ` + redeemable
	args := []any{NormalizeCode(code)}
	if excludeUsedBy != "" {
		query += ` AND id NOT IN (SELECT offer_id FROM coupon_usages WHERE user_id = $2)`
		args = append(args, excludeUsedBy)
	}
	o, err := scanOffer(s.pool.QueryRow(ctx, query+` LIMIT 1`, args...))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return o, err
}

func (o *Offer) MeetsMinFare(fare float64) bool {
	if o.MinFare == nil {
		return true
	}
	min, err := strconv.ParseFloat(*o.MinFare, 64)
	return err != nil || min == 0 || fare >= min
}

func (o *Offer) Discount(fare float64) float64 {
	value, _ := strconv.ParseFloat(o.DiscountValue, 64)
	if o.DiscountType == "flat" {
		return math.Min(value, fare)
	}
	d := math.Floor(fare * value / 100)
	if o.MaxDiscount != nil {
		if max, err := strconv.ParseFloat(*o.MaxDiscount, 64); err == nil {
			d = math.Min(d, max)
		}
	}
	return d
}

func (o *Offer) MinFareValue() string {
	if o.MinFare == nil {
		return "0"
	}
	return *o.MinFare
}

// Redeem records the usage inside the caller's transaction and bumps the offer's counter.
func Redeem(ctx context.Context, tx pgx.Tx, offerID, userID, rideID string) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO coupon_usages (offer_id, user_id, ride_id) VALUES ($1, $2, $3)`, offerID, userID, rideID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE offers SET usage_count = usage_count + 1 WHERE id = $1`, offerID)
	return err
}
