package referral

import (
	"context"
	"crypto/rand"
	"math"
	"math/big"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/httpx"
)

// Rate is the share of a referee's earnings paid to their referrer, settled offline.
const Rate = 0.05

// The alphabet leaves out 0/O and 1/I so a code read aloud or typed from a screenshot is not misread.
const (
	alphabet    = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	codeLength  = 8
	maxAttempts = 5
)

type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func GenerateCode() (string, error) {
	code := make([]byte, codeLength)
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		code[i] = alphabet[n.Int64()]
	}
	return string(code), nil
}

// WithNewCode runs insert with a fresh code, retrying on the unlikely collision.
func WithNewCode[T any](insert func(code string) (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		code, err := GenerateCode()
		if err != nil {
			return zero, err
		}
		v, err := insert(code)
		if err == nil || !db.IsReferralCodeCollision(err) || attempt >= maxAttempts {
			return v, err
		}
	}
}

func Reward(refereeEarnings float64) float64 { return roundToPaise(refereeEarnings * Rate) }

func roundToPaise(v float64) float64 { return math.Round(v*100) / 100 }

// Redeem links the driver to the owner of code. Repeating the same code is a no-op.
func Redeem(ctx context.Context, tx pgx.Tx, userID, code string) error {
	var driverID string
	var driverRef *string
	if err := tx.QueryRow(ctx, `SELECT id::text, referred_by::text FROM driver_profiles WHERE user_id = $1`, userID).
		Scan(&driverID, &driverRef); err != nil {
		return err
	}

	var referrerID string
	var referrerRef *string
	err := tx.QueryRow(ctx, `SELECT id::text, referred_by::text FROM driver_profiles WHERE referral_code = $1`, code).
		Scan(&referrerID, &referrerRef)
	if db.IsNoRows(err) {
		return &Error{"That referral code is not valid."}
	}
	if err != nil {
		return err
	}

	switch {
	case referrerID == driverID:
		return &Error{"You can't use your own referral code."}
	case driverRef != nil && *driverRef == referrerID:
		return nil
	case driverRef != nil:
		return &Error{"A referral code has already been used on this account."}
	case referrerRef != nil && *referrerRef == driverID:
		return &Error{"That driver joined with your code, so you can't use theirs."}
	}

	_, err = tx.Exec(ctx, `UPDATE driver_profiles SET referred_by = $1 WHERE id = $2`, referrerID, driverID)
	return err
}

type Summary struct {
	Code            string  `json:"code"`
	ReferralCount   int     `json:"referralCount"`
	RefereeEarnings float64 `json:"refereeEarnings"`
	RewardRate      float64 `json:"rewardRate"`
	RewardEarned    float64 `json:"rewardEarned"`
}

type Service struct{ pool *db.Pool }

func New(pool *db.Pool) *Service { return &Service{pool: pool} }

func (s *Service) Summary(ctx context.Context, userID string) (*Summary, error) {
	var driverID string
	var code *string
	err := s.pool.QueryRow(ctx, `SELECT id::text, referral_code FROM driver_profiles WHERE user_id = $1`, userID).Scan(&driverID, &code)
	if db.IsNoRows(err) || (err == nil && code == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var count int
	var earnings float64
	err = s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT p.id)::int, coalesce(sum(e.amount), 0)::float8
		FROM driver_profiles p LEFT JOIN driver_daily_earnings e ON e.driver_id = p.id
		WHERE p.referred_by = $1`, driverID).Scan(&count, &earnings)
	if err != nil {
		return nil, err
	}
	earnings = roundToPaise(earnings)
	return &Summary{Code: *code, ReferralCount: count, RefereeEarnings: earnings, RewardRate: Rate, RewardEarned: Reward(earnings)}, nil
}

func (s *Service) Handle(w http.ResponseWriter, r *http.Request) {
	summary, err := s.Summary(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if summary == nil {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}
	httpx.JSON(w, http.StatusOK, summary)
}
