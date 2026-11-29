package routeplan

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/maps"
)

func s(v string) *string { return &v }

func TestNormalizeBrand(t *testing.T) {
	tests := []struct {
		in       string
		platform string
		category Category
	}{
		{"SWIGGY INSTAMART", "instamart", CategoryGrocery},
		{"Swiggy Food", "swiggy", CategoryFood},
		{"Blinkit", "blinkit", CategoryGrocery},
		{"zepto", "zepto", CategoryGrocery},
		{"Zomato", "zomato", CategoryFood},
		{"Porter", "parcel", CategoryParcel},
		{"Some Local Shop", "other", CategoryParcel},
		{"", "other", CategoryParcel},
	}
	for _, tt := range tests {
		p, c := NormalizeBrand(tt.in)
		if p != tt.platform || c != tt.category {
			t.Errorf("%q: got %s/%s, want %s/%s", tt.in, p, c, tt.platform, tt.category)
		}
	}
}

func TestRedactPII(t *testing.T) {
	tests := map[string]string{
		"Call 9876543210 now":        "Call now",
		"+91 98765 43210":            "",
		"mail me at a.b@example.com": "mail me at",
		"Pincode 560001":             "Pincode 560001",
		"Order 12345678901 ready":    "Order 12345678901 ready",
	}
	for in, want := range tests {
		if got := RedactPII(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestExtractJSON(t *testing.T) {
	tests := map[string]string{
		"plain":     `{"orders":[]}`,
		"fenced":    "Here you go:\n```json\n{\"orders\":[{\"brand\":\"Zepto\"}]}\n```",
		"thinking":  `<think>maybe {"orders": 1}</think>{"orders":[{"brand":"Blinkit"}]}`,
		"prose":     `Sure! {"orders":[{"brand":"X"}]} Hope that helps.`,
		"last wins": `{"orders":[{"brand":"A"}]} then {"orders":[{"brand":"B"}]}`,
		"in string": `{"orders":[{"customerName":"Tom } Jerry"}]}`,
	}
	for name, in := range tests {
		raw, err := ExtractJSON(in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var out llmResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Errorf("%s: result is not an orders object: %v (%s)", name, err, raw)
		}
	}

	raw, _ := ExtractJSON(`{"orders":[{"brand":"A"}]} then {"orders":[{"brand":"B"}]}`)
	var out llmResult
	_ = json.Unmarshal(raw, &out)
	if *out.Orders[0].Brand.ptr() != "B" {
		t.Errorf("the last answer should win, got %v", *out.Orders[0].Brand.ptr())
	}
	if _, err := ExtractJSON("no json here"); err == nil {
		t.Error("a reply without JSON must error")
	}
}

func TestOptStrAcceptsNumbersAndNull(t *testing.T) {
	var o struct {
		A optStr `json:"a"`
		B optStr `json:"b"`
		C optStr `json:"c"`
	}
	if err := json.Unmarshal([]byte(`{"a":"x","b":4637,"c":null}`), &o); err != nil {
		t.Fatal(err)
	}
	if *o.A.ptr() != "x" || *o.B.ptr() != "4637" || o.C.ptr() != nil {
		t.Fatalf("got %v %v %v", o.A.ptr(), o.B.ptr(), o.C.ptr())
	}
	if err := json.Unmarshal([]byte(`{"a":true}`), &o); err == nil {
		t.Error("a boolean is not a valid field value")
	}
}

func TestSplitUnit(t *testing.T) {
	addr, unit := SplitUnit(s("GF, Prestige Towers, Indiranagar"), nil)
	if *addr != "Prestige Towers, Indiranagar" || *unit != "GF" {
		t.Errorf("floor prefix: %q / %v", *addr, unit)
	}
	addr, unit = SplitUnit(s("Flat 204, Green Apartments, HSR Layout"), nil)
	if *unit != "Flat 204" || *addr != "Green Apartments, HSR Layout" {
		t.Errorf("flat prefix: %q / %v", *addr, *unit)
	}
	addr, unit = SplitUnit(s("Sunrise Villas, Whitefield"), s("01 Mold House"))
	if *unit != "01" || *addr != "Mold House, Sunrise Villas, Whitefield" {
		t.Errorf("building name in unit: %q / %v", *addr, *unit)
	}
	addr, unit = SplitUnit(s("Short"), nil)
	if *addr != "Short" || unit != nil {
		t.Errorf("untouched: %q / %v", *addr, unit)
	}
}

func TestSimplifyAddress(t *testing.T) {
	got := SimplifyAddress("No 34, GF, Near Maple Park, 3rd Cross, Indiranagar, Bengaluru, 560038")
	if got != "Maple Park, Indiranagar, Bengaluru, 560038" {
		t.Errorf("got %q", got)
	}
}

func TestFixOcrDigits(t *testing.T) {
	cases := map[string]string{"O1 Mold House": "01 Mold House", "560O83": "560083", "OFFICE": "OFFICE", "Room O": "Room O"}
	for in, want := range cases {
		if got := *FixOcrDigits(&in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestFindPincodeAndOrderRef(t *testing.T) {
	if FindPincode("Bengaluru 560001, ph 9876543210") != "560001" {
		t.Error("pincode")
	}
	if FindPincode("order 12345678") != "" {
		t.Error("an eight digit number is not a pincode")
	}
	if ref := FindOrderRef([]string{"ignore", "25346646016 4637"}); ref == nil || *ref != "253466460164637" {
		t.Errorf("order ref: %v", ref)
	}
}

func TestAddressBlockFromLines(t *testing.T) {
	lines := []string{"Pickup", "Burger Joint, 5th Block", "Delivery Address", "12, Maple Residency", "Indiranagar", "Bengaluru 560038", "Call"}
	got := AddressBlockFromLines(lines)
	if got != "12, Maple Residency, Indiranagar, Bengaluru 560038" {
		t.Errorf("got %q", got)
	}
	drop := DropLabelBlockFromLines([]string{"Drop: 0.6 km", "Kalena Agrahara", "Bannerghatta Road", "Accept"})
	if drop != "Kalena Agrahara, Bannerghatta Road" {
		t.Errorf("drop block %q", drop)
	}
}

func TestNormalizeParsedMergesTheSameOrder(t *testing.T) {
	order := func(ref, addr, screen string) llmOrder {
		o := llmOrder{Brand: optStr{s("Blinkit")}, OrderRef: optStr{s(ref)}, Screens: []any{screen}}
		o.Drop = &llmPlace{Address: optStr{s(addr)}}
		return o
	}
	got := NormalizeParsed(llmResult{Orders: []llmOrder{
		order("25346646016 4637", "12 Maple Residency, Indiranagar", "1"),
		order("98765432101 4637", "12 Maple Residency, Indiranagar", "2"),
		order("11111111111 9999", "Other Place, Koramangala", "2"),
		{Brand: optStr{s("Zepto")}, Screens: []any{"3"}},
	}})
	if len(got) != 2 {
		t.Fatalf("same order tail merges, others stay, address-less is dropped: %d orders", len(got))
	}
	if !slices.Equal(got[0].Screens, []string{"1", "2"}) {
		t.Errorf("screens of the merged order: %v", got[0].Screens)
	}
	if got[0].Category != CategoryGrocery {
		t.Errorf("category: %v", got[0].Category)
	}
}

func TestDropQueryVariants(t *testing.T) {
	v := DropQueryVariants(ParsedPlace{
		Address: s("SNN Raj Serenity, Begur Road, Hongasandra, Bengaluru"), Unit: s("P6-301"), Pincode: s("560068"),
	})
	if v.WithUnit != "P6-301, SNN Raj Serenity, Begur Road, Hongasandra, Bengaluru 560068" {
		t.Errorf("with unit: %q", v.WithUnit)
	}
	if v.Name != "SNN Raj Serenity" || len(v.ByName) != 1 || v.ByName[0] != "SNN Raj Serenity, Hongasandra, Bengaluru" {
		t.Errorf("name variants: %q %v", v.Name, v.ByName)
	}
	floor := DropQueryVariants(ParsedPlace{Address: s("Maple Residency, Indiranagar"), Unit: s("GF")})
	if floor.WithUnit != "" {
		t.Errorf("a bare floor is never sent to the geocoder: %q", floor.WithUnit)
	}
}

func geocodeResult(types []string, locationType string, partial bool, postal string, p geo.Point) maps.GeocodeResult {
	var r maps.GeocodeResult
	r.Types = types
	r.PartialMatch = partial
	r.Geometry.Location = p
	r.Geometry.LocationType = locationType
	if postal != "" {
		r.AddressComponents = append(r.AddressComponents, struct {
			LongName string   `json:"long_name"`
			Types    []string `json:"types"`
		}{postal, []string{"postal_code"}})
	}
	return r
}

func TestScoreGeocode(t *testing.T) {
	here := geo.Point{Lat: 12.97, Lng: 77.59}
	rider := &here
	tests := []struct {
		name string
		r    maps.GeocodeResult
		pin  string
		near *geo.Point
		want Confidence
	}{
		{"exact premise with matching pincode", geocodeResult([]string{"premise"}, "ROOFTOP", false, "560001", here), "560001", rider, ConfHigh},
		{"street address", geocodeResult([]string{"street_address"}, "ROOFTOP", false, "", here), "", rider, ConfHigh},
		{"a road is medium", geocodeResult([]string{"route"}, "GEOMETRIC_CENTER", false, "", here), "", rider, ConfMedium},
		{"a locality is low", geocodeResult([]string{"locality"}, "APPROXIMATE", false, "", here), "", rider, ConfLow},
		{"partial match is demoted", geocodeResult([]string{"premise"}, "ROOFTOP", true, "", here), "", rider, ConfMedium},
		{"wrong pincode is demoted", geocodeResult([]string{"premise"}, "ROOFTOP", false, "560099", here), "560001", rider, ConfLow},
		{"far from the rider is low", geocodeResult([]string{"premise"}, "ROOFTOP", false, "", geo.Point{Lat: 28.6, Lng: 77.2}), "", rider, ConfLow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ScoreGeocode(tt.r, tt.pin, tt.near); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestOverlaps(t *testing.T) {
	if got := NameOverlap("SNN Raj Serenity", "SNN Raj Serenity, Begur Road, Bengaluru"); got != 1 {
		t.Errorf("name overlap = %v", got)
	}
	if got := NameOverlap("Maple Residency", "Oak Towers, Indiranagar"); got != 0 {
		t.Errorf("unrelated names overlap = %v", got)
	}
	overlap, words := AddressOverlap("12 Maple Residency, Indiranagar, Bengaluru", "Maple Residency, Koramangala")
	if words != 3 || overlap < 0.5 || overlap > 0.7 {
		t.Errorf("address overlap = %v over %d words", overlap, words)
	}
	if o, w := AddressOverlap("12, Main Road", "anything"); o != 1 || w != 0 {
		t.Errorf("an address with no distinctive words matches vacuously, got %v/%d", o, w)
	}
}

func TestCapConfidence(t *testing.T) {
	if capConfidence(ConfHigh, ConfMedium) != ConfMedium || capConfidence(ConfLow, ConfMedium) != ConfLow {
		t.Error("cap")
	}
}
