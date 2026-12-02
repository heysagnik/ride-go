package logistics

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMaskHidesPeopleButKeepsPlaces(t *testing.T) {
	in := `{"order":{"billing":{"name":"Asha Rao","phone":"9886098860","email":"a@b.in","address":{"name":"Shree PG","city":"Bengaluru","area_code":"560078"}},
	"fulfillments":[{"end":{"person":{"name":"Ravi"},"contact":{"phone":"9000000000"},"location":{"address":{"city":"Bengaluru","area_code":"560041"}}}}],
	"items":[{"descriptor":{"name":"Immediate Delivery"}}]}}`
	var doc any
	if err := json.Unmarshal([]byte(in), &doc); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(mask(doc, ""))
	got := string(out)
	for _, secret := range []string{"Asha Rao", "9886098860", "a@b.in", "Ravi", "9000000000"} {
		if strings.Contains(got, secret) {
			t.Fatalf("%q should be masked: %s", secret, got)
		}
	}
	for _, kept := range []string{"Shree PG", "Bengaluru", "560078", "560041", "Immediate Delivery"} {
		if !strings.Contains(got, kept) {
			t.Fatalf("%q should be kept: %s", kept, got)
		}
	}
}
