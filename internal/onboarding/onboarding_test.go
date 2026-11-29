package onboarding

import "testing"

func str(v string) *string { return &v }

func TestComputeStateWalksTheSteps(t *testing.T) {
	snap := Snapshot{}
	steps := []struct {
		apply func(*Snapshot)
		next  string
	}{
		{func(s *Snapshot) {}, "name"},
		{func(s *Snapshot) { s.FullName = str("Pending") }, "name"},
		{func(s *Snapshot) { s.FullName = str("Asha Rao") }, "phone"},
		{func(s *Snapshot) { s.Phone = str("+919876543210") }, "driver-details"},
		{func(s *Snapshot) { s.DriverID = str("KA0120110012345") }, "driver-details"},
		{func(s *Snapshot) { s.VehicleType = str("auto") }, "bank-details"},
		{func(s *Snapshot) { s.BankAccountNumber = str("123456789012") }, "bank-details"},
		{func(s *Snapshot) { s.BankIfsc = str("HDFC0001234") }, ""},
	}
	for i, step := range steps {
		step.apply(&snap)
		st := ComputeState(snap)
		got := ""
		if st.NextStep != nil {
			got = *st.NextStep
		}
		if got != step.next {
			t.Fatalf("step %d: next = %q, want %q", i, got, step.next)
		}
		if st.Completed != (step.next == "") {
			t.Fatalf("step %d: completed = %v", i, st.Completed)
		}
	}
}

func TestBlankValuesDoNotCountAsFilled(t *testing.T) {
	st := ComputeState(Snapshot{FullName: str("  "), Phone: str("")})
	if st.Steps["name"] || st.Steps["phone"] {
		t.Fatalf("blank values must not complete a step: %v", st.Steps)
	}
}

func TestNormalizers(t *testing.T) {
	mobiles := map[string]string{
		"98765 43210": "+919876543210", "+91-98765-43210": "+919876543210", "09876543210": "+919876543210",
		"+919876543210": "+919876543210", "(98765) 43210": "+919876543210",
	}
	for in, want := range mobiles {
		if got, ok := NormalizeIndianMobile(in); !ok || got != want {
			t.Errorf("mobile %q -> %q %v", in, got, ok)
		}
	}
	for _, bad := range []string{"12345", "5876543210", "+1 415 555 0100", "9876543210123", ""} {
		if _, ok := NormalizeIndianMobile(bad); ok {
			t.Errorf("mobile %q should be invalid", bad)
		}
	}

	if got, ok := NormalizeDriverID("ka01 2011/0012345"); !ok || got != "KA0120110012345" {
		t.Errorf("driver id: %q %v", got, ok)
	}
	if _, ok := NormalizeDriverID("short"); ok {
		t.Error("a short driver id is invalid")
	}
	if got, ok := NormalizeBankAccount("1234 5678-9012"); !ok || got != "123456789012" {
		t.Errorf("account: %q %v", got, ok)
	}
	if _, ok := NormalizeBankAccount("12345678"); ok {
		t.Error("an 8 digit account is invalid")
	}
	if got, ok := NormalizeIfsc("hdfc 0001234"); !ok || got != "HDFC0001234" {
		t.Errorf("ifsc: %q %v", got, ok)
	}
	if _, ok := NormalizeIfsc("HDFC1001234"); ok {
		t.Error("the fifth IFSC character must be zero")
	}
	if got, ok := NormalizeReferralCode(" abcd2345 "); !ok || got != "ABCD2345" {
		t.Errorf("referral: %q %v", got, ok)
	}
}

func TestSetClauseBuildsParameterisedUpdates(t *testing.T) {
	c := newSet()
	c.add("full_name", str("Asha"))
	c.add("phone", nil)
	c.add("vehicle_type", str("auto"))
	query, args := c.update("driver_profiles", "user_id", "u1", true)
	want := "UPDATE driver_profiles SET full_name = $1, vehicle_type = $2, updated_at = now() WHERE user_id = $3"
	if query != want || len(args) != 3 || args[2] != "u1" {
		t.Fatalf("query %q args %v", query, args)
	}
	if q, _ := newSet().update("users", "id", "u", false); q != "" {
		t.Fatalf("an empty set must produce no statement, got %q", q)
	}
}
