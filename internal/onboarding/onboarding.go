package onboarding

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/referral"
)

var steps = []string{"name", "phone", "driver-details", "bank-details"}

type Snapshot struct {
	FullName              *string `json:"fullName"`
	Phone                 *string `json:"phone"`
	DriverID              *string `json:"driverId"`
	VehicleType           *string `json:"vehicleType"`
	BankAccountNumber     *string `json:"bankAccountNumber"`
	BankIfsc              *string `json:"bankIfsc"`
	BankAccountHolderName *string `json:"bankAccountHolderName"`
}

type State struct {
	Completed bool            `json:"completed"`
	NextStep  *string         `json:"nextStep"`
	Steps     map[string]bool `json:"steps"`
	Data      Snapshot        `json:"data"`
}

func filled(v *string) bool { return v != nil && strings.TrimSpace(*v) != "" }

// ComputeState derives onboarding progress from stored values.
func ComputeState(s Snapshot) State {
	done := map[string]bool{
		"name":           filled(s.FullName) && *s.FullName != "Pending",
		"phone":          filled(s.Phone),
		"driver-details": filled(s.DriverID) && filled(s.VehicleType),
		"bank-details":   filled(s.BankAccountNumber) && filled(s.BankIfsc),
	}
	st := State{Steps: done, Data: s, Completed: true}
	for _, step := range steps {
		if !done[step] {
			next := step
			st.NextStep = &next
			st.Completed = false
			break
		}
	}
	return st
}

type Profile struct {
	ID                    string     `json:"id"`
	UserID                string     `json:"userId"`
	FullName              string     `json:"fullName"`
	LicenseNumber         *string    `json:"licenseNumber"`
	VehiclePlateNumber    *string    `json:"vehiclePlateNumber"`
	VehicleType           *string    `json:"vehicleType"`
	BankAccountNumber     *string    `json:"bankAccountNumber"`
	BankIfsc              *string    `json:"bankIfsc"`
	BankAccountHolderName *string    `json:"bankAccountHolderName"`
	ReferralCode          *string    `json:"referralCode"`
	ReferredBy            *string    `json:"referredBy"`
	IsVerified            bool       `json:"isVerified"`
	IsOnline              bool       `json:"isOnline"`
	AIVerificationScore   *string    `json:"aiVerificationScore"`
	CreatedAt             *time.Time `json:"createdAt"`
	UpdatedAt             *time.Time `json:"updatedAt"`
	IsKycStarted          bool       `json:"isKycStarted"`
}

const profileCols = `id::text, user_id, full_name, license_number, vehicle_plate_number, vehicle_type,
	bank_account_number, bank_ifsc, bank_account_holder_name, referral_code, referred_by::text,
	is_verified, is_online, ai_verification_score::text, created_at, updated_at`

func scanProfile(row pgx.Row) (*Profile, error) {
	var p Profile
	err := row.Scan(&p.ID, &p.UserID, &p.FullName, &p.LicenseNumber, &p.VehiclePlateNumber, &p.VehicleType,
		&p.BankAccountNumber, &p.BankIfsc, &p.BankAccountHolderName, &p.ReferralCode, &p.ReferredBy,
		&p.IsVerified, &p.IsOnline, &p.AIVerificationScore, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	p.IsKycStarted = filled(p.LicenseNumber)
	return &p, nil
}

type Service struct {
	pool *db.Pool

	// OnVerificationChange is called after an admin changes a driver's verification, so cached sessions refresh.
	OnVerificationChange func(ctx context.Context, userID string)
}

func New(pool *db.Pool) *Service { return &Service{pool: pool} }

func (s *Service) Profile(ctx context.Context, userID string) (*Profile, error) {
	p, err := scanProfile(s.pool.QueryRow(ctx, `SELECT `+profileCols+` FROM driver_profiles WHERE user_id = $1`, userID))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return p, err
}

func (s *Service) EnsureDriverProfile(ctx context.Context, userID, fullName string) (*Profile, error) {
	return referral.WithNewCode(func(code string) (*Profile, error) {
		return scanProfile(s.pool.QueryRow(ctx, `
			INSERT INTO driver_profiles (user_id, full_name, referral_code, is_verified, is_online)
			VALUES ($1, COALESCE(NULLIF($2, ''), 'Pending'), $3, false, false)
			ON CONFLICT (user_id) DO UPDATE SET updated_at = now()
			RETURNING `+profileCols, userID, fullName, code))
	})
}

func (s *Service) State(ctx context.Context, userID string) (*State, error) {
	var snap Snapshot
	err := s.pool.QueryRow(ctx, `
		SELECT u.full_name, u.phone, dp.license_number, dp.vehicle_type,
			dp.bank_account_number, dp.bank_ifsc, dp.bank_account_holder_name
		FROM users u LEFT JOIN driver_profiles dp ON dp.user_id = u.id
		WHERE u.id = $1`, userID).
		Scan(&snap.FullName, &snap.Phone, &snap.DriverID, &snap.VehicleType,
			&snap.BankAccountNumber, &snap.BankIfsc, &snap.BankAccountHolderName)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	st := ComputeState(snap)
	return &st, nil
}

type Input struct {
	FullName              *string
	Phone                 *string
	DriverID              *string
	VehicleType           *string
	BankAccountNumber     *string
	BankIfsc              *string
	BankAccountHolderName *string
	ReferralCode          *string
}

func (s *Service) Save(ctx context.Context, userID string, in Input) (*State, error) {
	fullName := ""
	if in.FullName != nil {
		fullName = *in.FullName
	}
	if _, err := s.EnsureDriverProfile(ctx, userID, fullName); err != nil {
		return nil, err
	}

	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if in.ReferralCode != nil {
			if err := referral.Redeem(ctx, tx, userID, *in.ReferralCode); err != nil {
				return err
			}
		}

		userSet := newSet()
		userSet.add("full_name", in.FullName)
		userSet.add("phone", in.Phone)
		if q, args := userSet.update("users", "id", userID, false); q != "" {
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}

		profileSet := newSet()
		profileSet.add("full_name", in.FullName)
		profileSet.add("license_number", in.DriverID)
		profileSet.add("vehicle_type", in.VehicleType)
		profileSet.add("bank_account_number", in.BankAccountNumber)
		profileSet.add("bank_ifsc", in.BankIfsc)
		profileSet.add("bank_account_holder_name", in.BankAccountHolderName)
		if q, args := profileSet.update("driver_profiles", "user_id", userID, true); q != "" {
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.State(ctx, userID)
}

type setClause struct {
	cols []string
	args []any
}

func newSet() *setClause { return &setClause{} }

func (c *setClause) add(col string, v *string) {
	if v != nil {
		c.cols = append(c.cols, col)
		c.args = append(c.args, *v)
	}
}

func (c *setClause) update(table, keyCol, key string, touch bool) (string, []any) {
	if len(c.cols) == 0 {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "UPDATE %s SET ", table)
	for i, col := range c.cols {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s = $%d", col, i+1)
	}
	if touch {
		b.WriteString(", updated_at = now()")
	}
	fmt.Fprintf(&b, " WHERE %s = $%d", keyCol, len(c.cols)+1)
	return b.String(), append(c.args, key)
}

var (
	mobilePattern  = regexp.MustCompile(`^(?:\+?91|0)?([6-9]\d{9})$`)
	driverIDRegexp = regexp.MustCompile(`^[A-Z0-9]{8,20}$`)
	accountPattern = regexp.MustCompile(`^\d{9,18}$`)
	ifscPattern    = regexp.MustCompile(`^[A-Z]{4}0[A-Z0-9]{6}$`)
	referralCode   = regexp.MustCompile(`^[A-Z0-9]{6,12}$`)

	mobileSeparators = strings.NewReplacer(" ", "", "\t", "", "(", "", ")", "", "-", "")
	idSeparators     = strings.NewReplacer(" ", "", "/", "", "-", "")
	numSeparators    = strings.NewReplacer(" ", "", "-", "")
)

func NormalizeIndianMobile(in string) (string, bool) {
	m := mobilePattern.FindStringSubmatch(mobileSeparators.Replace(in))
	if m == nil {
		return "", false
	}
	return "+91" + m[1], true
}

func NormalizeDriverID(in string) (string, bool) {
	v := strings.ToUpper(idSeparators.Replace(in))
	return v, driverIDRegexp.MatchString(v)
}

func NormalizeBankAccount(in string) (string, bool) {
	v := numSeparators.Replace(in)
	return v, accountPattern.MatchString(v)
}

func NormalizeIfsc(in string) (string, bool) {
	v := strings.ToUpper(numSeparators.Replace(in))
	return v, ifscPattern.MatchString(v)
}

func NormalizeReferralCode(in string) (string, bool) {
	v := strings.ToUpper(strings.TrimSpace(in))
	return v, referralCode.MatchString(v)
}
