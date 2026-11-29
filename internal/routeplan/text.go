package routeplan

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

type Category string

const (
	CategoryFood    Category = "food"
	CategoryGrocery Category = "grocery"
	CategoryParcel  Category = "parcel"
)

type brandRule struct {
	test     *regexp.Regexp
	platform string
	category Category
}

// Instamart is listed before Swiggy because "SWIGGY INSTAMART" contains both.
var brandRules = []brandRule{
	{regexp.MustCompile(`(?i)insta\s*mart`), "instamart", CategoryGrocery},
	{regexp.MustCompile(`(?i)blink\s*it|grofers`), "blinkit", CategoryGrocery},
	{regexp.MustCompile(`(?i)zepto`), "zepto", CategoryGrocery},
	{regexp.MustCompile(`(?i)big\s*basket`), "bigbasket", CategoryGrocery},
	{regexp.MustCompile(`(?i)swiggy`), "swiggy", CategoryFood},
	{regexp.MustCompile(`(?i)zomato|hyperpure`), "zomato", CategoryFood},
	{regexp.MustCompile(`(?i)flipkart|amazon|ecom|meesho|myntra|ajio|dunzo|porter|shadowfax|delhivery`), "parcel", CategoryParcel},
}

func NormalizeBrand(raw string) (platform string, category Category) {
	text := strings.TrimSpace(raw)
	for _, rule := range brandRules {
		if rule.test.MatchString(text) {
			return rule.platform, rule.category
		}
	}
	return "other", CategoryParcel
}

var (
	phonePattern = regexp.MustCompile(`(?:\+?91[\s-]?)?[6-9]\d{4}[\s-]?\d{5}`)
	emailPattern = regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.-]+`)
	spaces       = regexp.MustCompile(`\s+`)
	digitRun     = regexp.MustCompile(`\d+`)
)

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// RedactPII removes emails and phone numbers. The app already redacts; the server never trusts that.
func RedactPII(line string) string {
	line = emailPattern.ReplaceAllString(line, "")

	var out strings.Builder
	last := 0
	for _, loc := range phonePattern.FindAllStringIndex(line, -1) {
		start, end := loc[0], loc[1]
		if (start > 0 && isDigit(line[start-1])) || (end < len(line) && isDigit(line[end])) {
			continue
		}
		out.WriteString(line[last:start])
		last = end
	}
	out.WriteString(line[last:])
	return strings.TrimSpace(spaces.ReplaceAllString(out.String(), " "))
}

// ExtractJSON pulls the answer object out of a model reply. Replies can carry reasoning traces, prose or
// code fences, so every balanced object is considered and the last one with an "orders" list wins.
func ExtractJSON(text string) (json.RawMessage, error) {
	body := regexp.MustCompile(`(?is)<think>.*?</think>`).ReplaceAllString(text, " ")
	candidate := body
	if m := regexp.MustCompile("(?is)```(?:json)?\\s*(.*?)```").FindStringSubmatch(body); m != nil {
		candidate = m[1]
	}

	var found []json.RawMessage
	depth, start := 0, -1
	inString, escaped := false, false
	for i := 0; i < len(candidate); i++ {
		ch := candidate[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			continue
		}
		switch {
		case ch == '"' && depth > 0:
			inString = true
		case ch == '{':
			if depth == 0 {
				start = i
			}
			depth++
		case ch == '}' && depth > 0:
			depth--
			if depth == 0 {
				chunk := json.RawMessage(candidate[start : i+1])
				if json.Valid(chunk) {
					found = append(found, chunk)
				}
			}
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no JSON object in model reply")
	}

	var withOrders []json.RawMessage
	for _, f := range found {
		var probe map[string]json.RawMessage
		if json.Unmarshal(f, &probe) == nil {
			if _, ok := probe["orders"]; ok {
				withOrders = append(withOrders, f)
			}
		}
	}
	if len(withOrders) > 0 {
		return withOrders[len(withOrders)-1], nil
	}
	return found[len(found)-1], nil
}

// optStr decodes a model field that may be a string, a number or null.
type optStr struct{ val *string }

func (o *optStr) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	switch {
	case s == "null":
		o.val = nil
	case strings.HasPrefix(s, `"`):
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		o.val = &v
	case s == "true" || s == "false" || strings.HasPrefix(s, "{") || strings.HasPrefix(s, "["):
		return fmt.Errorf("expected string or number")
	default:
		o.val = &s
	}
	return nil
}

func (o optStr) ptr() *string { return o.val }

type llmPlace struct {
	Name    optStr `json:"name"`
	Address optStr `json:"address"`
	Unit    optStr `json:"unit"`
	Pincode optStr `json:"pincode"`
	Raw     optStr `json:"raw"`
}

type llmOrder struct {
	Brand        optStr    `json:"brand"`
	OrderRef     optStr    `json:"orderRef"`
	CustomerName optStr    `json:"customerName"`
	Drop         *llmPlace `json:"drop"`
	Screens      []any     `json:"screens"`
}

type llmResult struct {
	Orders []llmOrder `json:"orders"`
}

type ParsedPlace struct {
	Name    *string `json:"name"`
	Address *string `json:"address"`
	Unit    *string `json:"unit"`
	Pincode *string `json:"pincode"`
	Raw     *string `json:"raw,omitempty"`
}

type ParsedOrder struct {
	Platform     string
	Brand        *string
	Category     Category
	OrderRef     *string
	CustomerName *string
	Drop         *ParsedPlace
	Screens      []string
}

var nullWords = regexp.MustCompile(`(?i)^(null|none|n/a|unknown)$`)

func clean(v *string) *string {
	if v == nil {
		return nil
	}
	t := strings.TrimSpace(spaces.ReplaceAllString(*v, " "))
	if t == "" || nullWords.MatchString(t) {
		return nil
	}
	return &t
}

func countDigits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if isDigit(s[i]) {
			n++
		}
	}
	return n
}

// cleanRef drops short numbers: a bare "5" or "16" is a badge or a timer the model mistook for an order number.
func cleanRef(v *string) *string {
	ref := clean(v)
	if ref == nil || countDigits(*ref) < 4 {
		return nil
	}
	return ref
}

var unitPrefix = regexp.MustCompile(`(?i)^(GF|G\.?\s?F\.?|Ground\s+Floor|(?:\d+(?:st|nd|rd|th)|Top)\s+Floor|Flat\s*(?:No\.?)?\s*[\w-]+)\s*[,.]\s*|^((?:\d+(?:st|nd|rd|th)|Top)\s+Floor)\s+`)
var unitWithName = regexp.MustCompile(`^([A-Za-z]?[\w-]*\d[\w-]*)\s+([A-Za-z][A-Za-z .'&-]{3,})$`)
var unitKeyword = regexp.MustCompile(`(?i)^(floor|flat|door|block|tower|wing|room|no\b)`)

// SplitUnit separates a floor or flat number from an address so geocoding sees the building.
func SplitUnit(address, unit *string) (*string, *string) {
	if address != nil && unit != nil {
		if m := unitWithName.FindStringSubmatch(*unit); m != nil && !unitKeyword.MatchString(m[2]) {
			combined := strings.TrimSpace(m[2]) + ", " + *address
			u := m[1]
			return &combined, &u
		}
	}
	if address == nil || unit != nil {
		return address, unit
	}
	m := unitPrefix.FindStringSubmatchIndex(*address)
	if m == nil {
		return address, unit
	}
	rest := strings.TrimSpace((*address)[m[1]:])
	if len(rest) < 6 {
		return address, unit
	}
	var u string
	if m[2] >= 0 {
		u = (*address)[m[2]:m[3]]
	} else {
		u = (*address)[m[4]:m[5]]
	}
	u = strings.TrimSpace(u)
	return &rest, &u
}

var (
	partWithDigit  = regexp.MustCompile(`\d`)
	pincodeOnly    = regexp.MustCompile(`^\D*\d{6}\D*$`)
	groundFloor    = regexp.MustCompile(`(?i)^(gf|g\.?\s?f\.?)$`)
	locationPrefix = regexp.MustCompile(`(?i)^(situated\s+at|near|opp(?:osite)?\.?|behind)\s+`)
)

// SimplifyAddress drops house, survey and floor numbers and keeps the area words and the pincode.
func SimplifyAddress(address string) string {
	var parts []string
	for _, part := range strings.Split(address, ",") {
		part = strings.TrimSpace(part)
		if part == "" || groundFloor.MatchString(part) {
			continue
		}
		if partWithDigit.MatchString(part) && !pincodeOnly.MatchString(part) {
			continue
		}
		parts = append(parts, strings.TrimSpace(locationPrefix.ReplaceAllString(part, "")))
	}
	return strings.Join(parts, ", ")
}

// FindPincode returns the first standalone six-digit number.
func FindPincode(s string) string {
	for _, m := range digitRun.FindAllString(s, -1) {
		if len(m) == 6 {
			return m
		}
	}
	return ""
}

var ocrToken = regexp.MustCompile(`\b[0-9O]{2,}\b`)

// FixOcrDigits reads the letter O as zero inside numbers: "O1 Mold House", "560O83".
func FixOcrDigits(text *string) *string {
	if text == nil {
		return nil
	}
	out := ocrToken.ReplaceAllStringFunc(*text, func(tok string) string {
		if countDigits(tok) == 0 {
			return tok
		}
		return strings.ReplaceAll(tok, "O", "0")
	})
	return &out
}

var floorOnly = regexp.MustCompile(`(?i)^(gf|g\.?\s?f\.?|ground\s+floor|top\s+floor|\d+(?:st|nd|rd|th)\s+floor)$`)

func IsFloorOnly(unit *string) bool {
	return unit != nil && floorOnly.MatchString(strings.TrimSpace(*unit))
}

func cleanPlace(p *llmPlace) *ParsedPlace {
	if p == nil {
		return nil
	}
	var pincode *string
	if fixed := FixOcrDigits(clean(p.Pincode.ptr())); fixed != nil {
		if m := regexp.MustCompile(`\d{6}`).FindString(*fixed); m != "" {
			pincode = &m
		}
	}
	address, unit := SplitUnit(FixOcrDigits(clean(p.Address.ptr())), clean(p.Unit.ptr()))
	place := &ParsedPlace{Name: clean(p.Name.ptr()), Address: address, Unit: unit, Pincode: pincode, Raw: FixOcrDigits(clean(p.Raw.ptr()))}
	if place.Name == nil && place.Address == nil {
		return nil
	}
	return place
}

var (
	foodWords    = regexp.MustCompile(`(?i)rebel|faasos|behrouz|oven\s?story|toing|kfc|mcdonald|domino|pizza|burger|biryani|restaurant|kitchen|cafe|café|\bfoods?\b|bakery|sweets|dhaba|masala`)
	groceryWords = regexp.MustCompile(`(?i)dark\s?store|mart\b|basket|supermarket|grocer|kirana|fresh|mother\s?hub`)
)

func CategoryFromShop(name string) Category {
	switch {
	case groceryWords.MatchString(name):
		return CategoryGrocery
	case foodWords.MatchString(name):
		return CategoryFood
	}
	return CategoryParcel
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func refKey(ref *string) string {
	if ref == nil {
		return ""
	}
	digits := regexp.MustCompile(`\D`).ReplaceAllString(*ref, "")
	if len(digits) > 4 {
		digits = digits[len(digits)-4:]
	}
	return digits
}

var squashPattern = regexp.MustCompile(`[^a-z0-9]`)

func squash(s string) string { return squashPattern.ReplaceAllString(strings.ToLower(s), "") }

func contentKey(o *ParsedOrder) string {
	if o.Drop == nil {
		return ""
	}
	return squash(str(o.Drop.Address))
}

func sharesScreen(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func isSameOrder(a, b *ParsedOrder) bool {
	if a.Platform != b.Platform {
		return false
	}
	ra, rb := refKey(a.OrderRef), refKey(b.OrderRef)
	if ra != "" && rb != "" {
		return ra == rb
	}
	// The same order screenshotted twice shows an identical address on different screens.
	// Identical cards on one screen are separate orders.
	return !sharesScreen(a.Screens, b.Screens) && contentKey(a) != "" && contentKey(a) == contentKey(b)
}

// NormalizeParsed turns the model's answer into clean orders and joins the same order seen on several screens.
func NormalizeParsed(result llmResult) []ParsedOrder {
	var parsed []ParsedOrder
	for _, raw := range result.Orders {
		brand := clean(raw.Brand.ptr())
		platform, category := NormalizeBrand(str(brand))
		if platform == "other" {
			category = CategoryFromShop(str(brand))
		}
		order := ParsedOrder{
			Platform: platform, Brand: brand, Category: category,
			OrderRef: cleanRef(raw.OrderRef.ptr()), CustomerName: clean(raw.CustomerName.ptr()),
			Drop: cleanPlace(raw.Drop),
		}
		for _, s := range raw.Screens {
			order.Screens = append(order.Screens, fmt.Sprint(s))
		}
		if order.Drop == nil || order.Drop.Address == nil {
			continue
		}
		parsed = append(parsed, order)
	}

	var merged []ParsedOrder
	for _, order := range parsed {
		twin := -1
		for i := range merged {
			if isSameOrder(&merged[i], &order) {
				twin = i
				break
			}
		}
		if twin < 0 {
			merged = append(merged, order)
			continue
		}
		m := &merged[twin]
		if m.OrderRef == nil {
			m.OrderRef = order.OrderRef
		}
		if m.CustomerName == nil {
			m.CustomerName = order.CustomerName
		}
		for _, s := range order.Screens {
			if !sharesScreen(m.Screens, []string{s}) {
				m.Screens = append(m.Screens, s)
			}
		}
	}
	return merged
}

var orderRefLine = regexp.MustCompile(`^(\d{8,})(?:\s(\d{3,5}))?$`)

func FindOrderRef(lines []string) *string {
	for _, line := range lines {
		if m := orderRefLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			ref := m[1] + m[2]
			return &ref
		}
	}
	return nil
}

var (
	screenNoise = regexp.MustCompile(`(?i)(₹|rs\.?\s*\d|\bkm\b|\bmins?\b|\bcall\b|\baccept\b|\bdecline\b|\border\s*(?:id|#|no)|\bpickup\b|\botp\b|\bpaid\b|\bcod\b|\bnavigate\b|\bdirections?\b|\bdelivered\b|\d{1,2}:\d{2}|\d+\s*%|choose order|swipe|prepaid|get directions)`)
	screenLabel = regexp.MustCompile(`(?i)^(?:delivery\s+address|deliver(?:y)?\s+to|drop(?:\s*-?\s*off)?(?:\s+location)?|customer\s+address|address)\b\s*[:\-]?\s*(.*)$`)
	letters     = regexp.MustCompile(`[A-Za-z]`)
	dropLabel   = regexp.MustCompile(`(?i)^drop\b`)
)

func looksLikeAddressLine(line string) bool {
	if len(line) < 4 || screenNoise.MatchString(line) || !letters.MatchString(line) {
		return false
	}
	if p, _ := NormalizeBrand(line); p != "other" {
		return false
	}
	if m := screenLabel.FindStringSubmatch(line); m != nil && m[1] == "" {
		return false
	}
	return true
}

func joinLines(parts []string) string {
	for i := 0; i < len(parts)-1; i++ {
		if !strings.HasSuffix(parts[i], ",") {
			parts[i] += ","
		}
	}
	joined := strings.Join(parts, " ")
	joined = regexp.MustCompile(`\s+,`).ReplaceAllString(joined, ",")
	joined = regexp.MustCompile(`,\s*,`).ReplaceAllString(joined, ",")
	return strings.TrimSpace(joined)
}

func tidyLines(raw []string) []string {
	var lines []string
	for _, l := range raw {
		if l = strings.TrimSpace(spaces.ReplaceAllString(l, " ")); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// AddressBlockFromLines reads the customer address as the screenshot shows it, without a model:
// the lines above the last pincode, or the lines after a "Drop" label.
func AddressBlockFromLines(raw []string) string {
	lines := tidyLines(raw)
	for i := len(lines) - 1; i >= 0; i-- {
		if FindPincode(lines[i]) == "" || screenNoise.MatchString(lines[i]) {
			continue
		}
		block := []string{lines[i]}
		for j := i - 1; j >= 0 && len(block) < 4; j-- {
			if !looksLikeAddressLine(lines[j]) {
				break
			}
			block = append([]string{lines[j]}, block...)
		}
		return joinLines(block)
	}
	return DropLabelBlockFromLines(lines)
}

// DropLabelBlockFromLines reads the delivery address on an offer card: the lines right after its "Drop" label.
func DropLabelBlockFromLines(raw []string) string {
	lines := tidyLines(raw)
	for i, line := range lines {
		if !dropLabel.MatchString(line) {
			continue
		}
		var block []string
		for j := i + 1; j < len(lines) && len(block) < 2; j++ {
			if !looksLikeAddressLine(lines[j]) {
				break
			}
			block = append(block, lines[j])
		}
		if len(block) > 0 {
			return joinLines(block)
		}
	}
	return ""
}

var (
	roadish    = regexp.MustCompile(`(?i)\b(road|rd|main|cross|street|st|lane|layout|extension|colony|phase|sector|block|highway|avenue)\b`)
	region     = regexp.MustCompile(`(?i)^(karnataka|india|kerala|tamil nadu|maharashtra|telangana|andhra pradesh|delhi|haryana|uttar pradesh|west bengal|gujarat)$`)
	pin6       = regexp.MustCompile(`^\d{6}$`)
	pinTail    = regexp.MustCompile(`[-\s]*\d{6}$`)
	bldgTail   = regexp.MustCompile(`(?i)\b(building|bldg|apartments?|apts?)\s*(no\.?)?\s*[\d&/,-]*\s*$`)
	lettersRun = regexp.MustCompile(`(?i)[a-z]{3}`)
)

type QueryVariants struct {
	Raw         string
	WithUnit    string
	WithoutUnit string
	ByName      []string
	Name        string
}

// AddressForGeocoding is the part of an address a geocoder understands: without the flat or door number.
func AddressForGeocoding(p ParsedPlace) string {
	address := str(p.Address)
	if p.Unit != nil && *p.Unit != "" {
		address = strings.Replace(address, *p.Unit, "", 1)
		address = strings.TrimLeft(address, " \t\r\n,")
	}
	if p.Pincode != nil && !strings.Contains(address, *p.Pincode) {
		address += " " + *p.Pincode
	}
	return strings.TrimSpace(spaces.ReplaceAllString(address, " "))
}

// DropQueryVariants lists ways to ask a geocoder about a customer address, most specific first.
func DropQueryVariants(p ParsedPlace) QueryVariants {
	base := strings.TrimSpace(str(p.Address))
	pin := ""
	if p.Pincode != nil && !strings.Contains(base, *p.Pincode) {
		pin = " " + *p.Pincode
	}
	unitInAddress := p.Unit != nil && strings.Contains(strings.ToLower(base), strings.ToLower(*p.Unit))

	withUnit := ""
	if p.Unit != nil && base != "" && !IsFloorOnly(p.Unit) {
		prefix := ""
		if !unitInAddress {
			prefix = *p.Unit + ", "
		}
		withUnit = prefix + base + pin
	}

	var segs []string
	for _, seg := range strings.Split(base, ",") {
		seg = strings.TrimSpace(seg)
		if seg == "" || pin6.MatchString(seg) || region.MatchString(pinTail.ReplaceAllString(seg, "")) {
			continue
		}
		segs = append(segs, seg)
	}

	city := ""
	if len(segs) >= 2 && !partWithDigit.MatchString(segs[len(segs)-1]) {
		city = segs[len(segs)-1]
	}
	name := ""
	if len(segs) > 0 {
		name = strings.TrimSpace(bldgTail.ReplaceAllString(segs[0], ""))
	}
	usable := lettersRun.MatchString(name) && !roadish.MatchString(name) && len(strings.Fields(name)) <= 5

	var areas []string
	for _, seg := range segs[min(1, len(segs)):] {
		if seg != city && !roadish.MatchString(seg) && !partWithDigit.MatchString(seg) {
			areas = append(areas, seg)
		}
	}
	if len(areas) > 2 {
		areas = areas[:2]
	}

	v := QueryVariants{Raw: strings.TrimSpace(str(p.Raw)), WithUnit: withUnit, WithoutUnit: AddressForGeocoding(p)}
	if usable {
		v.Name = name
		for _, area := range areas {
			parts := []string{name, area}
			if city != "" {
				parts = append(parts, city)
			}
			v.ByName = append(v.ByName, strings.Join(parts, ", "))
		}
	}
	return v
}
