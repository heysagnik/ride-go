package ondc

import (
	"crypto/aes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func testKeys(t *testing.T) (*Keys, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewKeys("bpp.test", "uk-1", base64.StdEncoding.EncodeToString(priv), base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	return k, pub
}

func TestSignAndVerifyRoundTrip(t *testing.T) {
	keys, pub := testKeys(t)
	body := []byte(`{"context":{"action":"search"},"message":{}}`)
	now := time.Now()

	header := keys.AuthorizationHeader(body, now, 5*time.Minute)
	auth, err := ParseAuthorization(header)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if auth.SubscriberID != "bpp.test" || auth.UniqueKeyID != "uk-1" {
		t.Fatalf("keyId: %+v", auth)
	}
	if err := VerifySignature(auth, body, pub, now, time.Second); err != nil {
		t.Fatalf("a freshly signed body must verify: %v", err)
	}
}

func TestVerifyRejectsTamperingExpiryAndWrongKey(t *testing.T) {
	keys, pub := testKeys(t)
	body := []byte(`{"a":1}`)
	now := time.Now()
	auth, _ := ParseAuthorization(keys.AuthorizationHeader(body, now, time.Minute))

	if err := VerifySignature(auth, []byte(`{"a":2}`), pub, now, time.Second); err == nil {
		t.Error("a modified body must not verify")
	}
	if err := VerifySignature(auth, body, pub, now.Add(2*time.Minute), time.Second); err == nil {
		t.Error("an expired signature must not verify")
	}
	if err := VerifySignature(auth, body, pub, now.Add(-2*time.Minute), time.Second); err == nil {
		t.Error("a signature from the future must not verify")
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := VerifySignature(auth, body, other, now, time.Second); err == nil {
		t.Error("the wrong public key must not verify")
	}
}

func TestParseAuthorizationErrors(t *testing.T) {
	for _, bad := range []string{
		"", "Bearer abc", `Signature keyId="only-two|parts"`,
		`Signature keyId="a|b|rsa",created="1",expires="2",signature="AA=="`,
		`Signature keyId="a|b|ed25519",created="x",expires="2",signature="AA=="`,
		`Signature keyId="a|b|ed25519",created="1",expires="2",signature="***"`,
	} {
		if _, err := ParseAuthorization(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestDigestIsBlake2b512(t *testing.T) {
	// BLAKE2b-512 of the empty string, base64.
	const want = "eGoC90IBWQPGxv2FJVLScpEvR0DhWEdhiobiF/cfVBnSXhAxr+5YUxOJZESTTrBLkDpoWxRIt1XVb3Aa/pvizg=="
	if got := Digest(nil); got != want {
		t.Fatalf("digest = %s", got)
	}
}

func TestSigningKeyFormats(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	for name, raw := range map[string][]byte{"seed": priv.Seed(), "libsodium": priv} {
		key, err := ParseSigningKey(base64.StdEncoding.EncodeToString(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !key.Public().(ed25519.PublicKey).Equal(pub) {
			t.Fatalf("%s: wrong key derived", name)
		}
	}
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	if _, err := ParseSigningKey(base64.StdEncoding.EncodeToString(der)); err != nil {
		t.Fatalf("pkcs8: %v", err)
	}
	if _, err := ParseSigningKey("not base64!"); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if _, err := NewKeys("s", "u", base64.StdEncoding.EncodeToString(priv), base64.StdEncoding.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatal("a public key that does not match the private key must be rejected")
	}
}

func TestChallengeDecryption(t *testing.T) {
	ours, _ := ecdh.X25519().GenerateKey(rand.Reader)
	theirs, _ := ecdh.X25519().GenerateKey(rand.Reader)

	// The registry encrypts with its private key and our public key; the shared secret is symmetric.
	secret, err := theirs.ECDH(ours.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(secret)
	plain := []byte("challenge-1234")
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(plain, []byte(strings.Repeat(string(rune(pad)), pad))...)
	cipherText := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(cipherText[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}

	c, err := NewChallenge(base64.StdEncoding.EncodeToString(ours.Bytes()), base64.StdEncoding.EncodeToString(theirs.PublicKey().Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Answer(base64.StdEncoding.EncodeToString(cipherText))
	if err != nil || got != "challenge-1234" {
		t.Fatalf("answer = %q, %v", got, err)
	}
	if _, err := c.Answer("AAAA"); err == nil {
		t.Fatal("a partial block must be rejected")
	}
}

func TestParseISODuration(t *testing.T) {
	tests := map[string]time.Duration{
		"PT30S": 30 * time.Second, "PT5M": 5 * time.Minute, "PT1H30M": 90 * time.Minute, "pt10s": 10 * time.Second,
	}
	for in, want := range tests {
		if got := parseISODuration(in, time.Hour); got != want {
			t.Errorf("%s: %v, want %v", in, got, want)
		}
	}
	for _, bad := range []string{"", "30S", "PT", "PTxS", "P1D"} {
		if got := parseISODuration(bad, 7*time.Second); got != 7*time.Second {
			t.Errorf("%q should fall back, got %v", bad, got)
		}
	}
}

func TestContextValidationAndFreshness(t *testing.T) {
	c := Context{Domain: "ONDC:TRV10", Action: "search", BapID: "b", BapURI: "https://b", TransactionID: "t", MessageID: "m",
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano), TTL: "PT30S"}
	if err := c.Validate("search", "ONDC:TRV10"); err != nil {
		t.Fatalf("valid context: %v", err)
	}
	if err := c.Validate("select", "ONDC:TRV10"); err == nil {
		t.Error("an action mismatch must be rejected")
	}
	if err := c.Validate("search", "ONDC:RET10"); err == nil {
		t.Error("another domain must be rejected")
	}
	if !c.Fresh(time.Now()) {
		t.Error("a current timestamp is fresh")
	}
	c.Timestamp = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	if c.Fresh(time.Now()) {
		t.Error("an hour-old request is stale")
	}
	c.Timestamp = "yesterday"
	if c.Fresh(time.Now()) {
		t.Error("an unparseable timestamp is not fresh")
	}
}

func TestParseGPS(t *testing.T) {
	p, ok := ParseGPS(" 12.9716 , 77.5946 ")
	if !ok || p.Lat != 12.9716 || p.Lng != 77.5946 {
		t.Fatalf("parse: %v %v", p, ok)
	}
	for _, bad := range []string{"", "12.9", "a,b", "91,10", "10,181"} {
		if _, ok := ParseGPS(bad); ok {
			t.Errorf("%q should be invalid", bad)
		}
	}
	if FormatGPS(12.5, 77.25) != "12.5,77.25" {
		t.Error("format")
	}
}

func TestEndpoints(t *testing.T) {
	stops := []Stop{{Type: "start"}, {Type: "END"}}
	if _, _, ok := endpoints(stops); !ok {
		t.Fatal("start and end are case-insensitive")
	}
	if _, _, ok := endpoints(stops[:1]); ok {
		t.Fatal("both stops are required")
	}
}

func TestOrderStateMapping(t *testing.T) {
	cases := map[string][2]string{
		"searching":       {"ACTIVE", ""},
		"driver_en_route": {"ACTIVE", "RIDE_ENROUTE_PICKUP"},
		"driver_arrived":  {"ACTIVE", "RIDE_ARRIVED_PICKUP"},
		"ride_started":    {"ACTIVE", "RIDE_STARTED"},
		"ride_completed":  {"COMPLETE", "RIDE_ENDED"},
		"cancelled":       {"CANCELLED", "RIDE_CANCELLED"},
		"stale":           {"CANCELLED", "RIDE_CANCELLED"},
	}
	for status, want := range cases {
		if got := orderState(status); got != want[0] {
			t.Errorf("%s order state %s, want %s", status, got, want[0])
		}
		if got := fulfillmentCode(status); got != want[1] {
			t.Errorf("%s fulfillment %q, want %q", status, got, want[1])
		}
	}
}
