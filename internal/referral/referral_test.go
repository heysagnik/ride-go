package referral

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestGenerateCodeUsesTheUnambiguousAlphabet(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		code, err := GenerateCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != codeLength {
			t.Fatalf("length %d", len(code))
		}
		for _, r := range code {
			if !strings.ContainsRune(alphabet, r) {
				t.Fatalf("%q contains %q", code, r)
			}
		}
		seen[code] = true
	}
	if strings.ContainsAny(alphabet, "01OI") {
		t.Fatal("the alphabet must not contain 0, 1, O or I")
	}
	if len(seen) < 190 {
		t.Fatalf("codes should be random, only %d distinct of 200", len(seen))
	}
}

func TestWithNewCodeRetriesOnlyOnCollision(t *testing.T) {
	collision := &pgconn.PgError{Code: "23505", ConstraintName: "driver_profiles_referral_code_unique"}

	attempts := 0
	got, err := WithNewCode(func(code string) (string, error) {
		attempts++
		if attempts < 3 {
			return "", collision
		}
		return code, nil
	})
	if err != nil || attempts != 3 || got == "" {
		t.Fatalf("expected success on the third attempt: %d %v", attempts, err)
	}

	attempts = 0
	boom := errors.New("connection reset")
	if _, err := WithNewCode(func(string) (string, error) { attempts++; return "", boom }); !errors.Is(err, boom) || attempts != 1 {
		t.Fatalf("other errors must not be retried: %d %v", attempts, err)
	}

	attempts = 0
	if _, err := WithNewCode(func(string) (string, error) { attempts++; return "", collision }); err == nil || attempts != maxAttempts {
		t.Fatalf("collisions are retried up to the limit: %d %v", attempts, err)
	}
}

func TestReward(t *testing.T) {
	cases := map[float64]float64{0: 0, 100: 5, 400: 20, 33.33: 1.67, 1234.56: 61.73}
	for in, want := range cases {
		if got := Reward(in); got != want {
			t.Errorf("Reward(%v) = %v, want %v", in, got, want)
		}
	}
}
