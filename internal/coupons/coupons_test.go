package coupons

import "testing"

func s(v string) *string { return &v }

func TestDiscount(t *testing.T) {
	tests := []struct {
		name  string
		offer Offer
		fare  float64
		want  float64
	}{
		{"percentage rounds down", Offer{DiscountType: "pct", DiscountValue: "10"}, 105, 10},
		{"percentage is capped", Offer{DiscountType: "pct", DiscountValue: "50", MaxDiscount: s("30")}, 200, 30},
		{"flat discount", Offer{DiscountType: "flat", DiscountValue: "25"}, 100, 25},
		{"flat never exceeds the fare", Offer{DiscountType: "flat", DiscountValue: "80"}, 60, 60},
		{"percentage under the cap", Offer{DiscountType: "pct", DiscountValue: "10", MaxDiscount: s("100")}, 100, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.offer.Discount(tt.fare); got != tt.want {
				t.Fatalf("discount = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMinFare(t *testing.T) {
	o := Offer{MinFare: s("50.00")}
	if o.MeetsMinFare(49.99) || !o.MeetsMinFare(50) {
		t.Error("the minimum is inclusive")
	}
	if !(&Offer{}).MeetsMinFare(1) {
		t.Error("no minimum means any fare qualifies")
	}
	if !(&Offer{MinFare: s("0")}).MeetsMinFare(1) {
		t.Error("a zero minimum means any fare qualifies")
	}
	if (&Offer{}).MinFareValue() != "0" || o.MinFareValue() != "50.00" {
		t.Error("min fare display value")
	}
}

func TestNormalizeCode(t *testing.T) {
	if NormalizeCode("  save10\t") != "SAVE10" {
		t.Error("codes are trimmed and upper-cased")
	}
}
