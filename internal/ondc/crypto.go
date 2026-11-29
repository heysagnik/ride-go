package ondc

import (
	"bytes"
	"crypto/aes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/blake2b"
)

var errBadSignature = errors.New("signature verification failed")

// Keys holds this participant's signing identity.
type Keys struct {
	SubscriberID string
	UniqueKeyID  string
	private      ed25519.PrivateKey
	public       ed25519.PublicKey
}

// ParseSigningKey accepts a libsodium secret key (64 bytes), a bare seed (32 bytes) or a PKCS#8 document, all base64.
func ParseSigningKey(b64 string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("signing key is not base64: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(raw); err == nil {
		if key, ok := parsed.(ed25519.PrivateKey); ok {
			return key, nil
		}
	}
	return nil, fmt.Errorf("unsupported signing key length %d", len(raw))
}

func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("public key is not base64: %w", err)
	}
	if len(raw) == ed25519.PublicKeySize {
		return ed25519.PublicKey(raw), nil
	}
	if parsed, err := x509.ParsePKIXPublicKey(raw); err == nil {
		if key, ok := parsed.(ed25519.PublicKey); ok {
			return key, nil
		}
	}
	return nil, fmt.Errorf("unsupported public key length %d", len(raw))
}

func NewKeys(subscriberID, uniqueKeyID, privateB64, publicB64 string) (*Keys, error) {
	priv, err := ParseSigningKey(privateB64)
	if err != nil {
		return nil, err
	}
	pub, err := ParsePublicKey(publicB64)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(priv.Public().(ed25519.PublicKey), pub) {
		return nil, errors.New("ONDC signing public key does not match the private key")
	}
	return &Keys{SubscriberID: subscriberID, UniqueKeyID: uniqueKeyID, private: priv, public: pub}, nil
}

// Digest is the base64 BLAKE2b-512 hash of a request body.
func Digest(body []byte) string {
	sum := blake2b.Sum512(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func signingString(created, expires int64, digest string) string {
	return fmt.Sprintf("(created): %d\n(expires): %d\ndigest: BLAKE-512=%s", created, expires, digest)
}

// AuthorizationHeader signs body for the Authorization header of an outbound request.
func (k *Keys) AuthorizationHeader(body []byte, now time.Time, ttl time.Duration) string {
	created := now.Unix()
	expires := now.Add(ttl).Unix()
	sig := ed25519.Sign(k.private, []byte(signingString(created, expires, Digest(body))))
	return fmt.Sprintf(`Signature keyId="%s|%s|ed25519",algorithm="ed25519",created="%d",expires="%d",headers="(created) (expires) digest",signature="%s"`,
		k.SubscriberID, k.UniqueKeyID, created, expires, base64.StdEncoding.EncodeToString(sig))
}

// SignRequestID signs a registry request id for the site verification page.
func (k *Keys) SignRequestID(requestID string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(k.private, []byte(requestID)))
}

type ParsedAuth struct {
	SubscriberID string
	UniqueKeyID  string
	Created      int64
	Expires      int64
	Signature    []byte
}

var authParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

func ParseAuthorization(header string) (*ParsedAuth, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(header), "Signature ")
	if !ok {
		return nil, errors.New("authorization header is not a Signature")
	}
	params := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(rest, -1) {
		params[m[1]] = m[2]
	}

	keyParts := strings.Split(params["keyId"], "|")
	if len(keyParts) != 3 || keyParts[2] != "ed25519" {
		return nil, errors.New("keyId must be subscriber_id|unique_key_id|ed25519")
	}
	created, err1 := strconv.ParseInt(params["created"], 10, 64)
	expires, err2 := strconv.ParseInt(params["expires"], 10, 64)
	if err1 != nil || err2 != nil {
		return nil, errors.New("created and expires must be unix timestamps")
	}
	sig, err := base64.StdEncoding.DecodeString(params["signature"])
	if err != nil {
		return nil, errors.New("signature is not base64")
	}
	return &ParsedAuth{SubscriberID: keyParts[0], UniqueKeyID: keyParts[1], Created: created, Expires: expires, Signature: sig}, nil
}

// VerifySignature checks a parsed Authorization header against the body and the sender's public key.
func VerifySignature(a *ParsedAuth, body []byte, pub ed25519.PublicKey, now time.Time, skew time.Duration) error {
	if now.Add(skew).Unix() < a.Created {
		return errors.New("signature created in the future")
	}
	if now.Add(-skew).Unix() > a.Expires {
		return errors.New("signature expired")
	}
	if !ed25519.Verify(pub, []byte(signingString(a.Created, a.Expires, Digest(body))), a.Signature) {
		return errBadSignature
	}
	return nil
}

// Challenge answers the registry's on_subscribe challenge: derive the shared secret and AES-256-ECB decrypt.
type Challenge struct {
	private *ecdh.PrivateKey
	network *ecdh.PublicKey
}

func parseX25519Private(b64 string) (*ecdh.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, err
	}
	if len(raw) == 32 {
		return ecdh.X25519().NewPrivateKey(raw)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(raw)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdh.PrivateKey)
	if !ok {
		return nil, errors.New("encryption private key is not X25519")
	}
	return key, nil
}

func parseX25519Public(b64 string) (*ecdh.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, err
	}
	if len(raw) == 32 {
		return ecdh.X25519().NewPublicKey(raw)
	}
	parsed, err := x509.ParsePKIXPublicKey(raw)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdh.PublicKey)
	if !ok {
		return nil, errors.New("network encryption public key is not X25519")
	}
	return key, nil
}

func NewChallenge(privateB64, networkPublicB64 string) (*Challenge, error) {
	priv, err := parseX25519Private(privateB64)
	if err != nil {
		return nil, fmt.Errorf("encryption private key: %w", err)
	}
	pub, err := parseX25519Public(networkPublicB64)
	if err != nil {
		return nil, fmt.Errorf("network encryption public key: %w", err)
	}
	return &Challenge{private: priv, network: pub}, nil
}

func (c *Challenge) Answer(challengeB64 string) (string, error) {
	secret, err := c.private.ECDH(c.network)
	if err != nil {
		return "", err
	}
	cipherText, err := base64.StdEncoding.DecodeString(challengeB64)
	if err != nil {
		return "", errors.New("challenge is not base64")
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	if len(cipherText) == 0 || len(cipherText)%aes.BlockSize != 0 {
		return "", errors.New("challenge is not a whole number of AES blocks")
	}
	plain := make([]byte, len(cipherText))
	for i := 0; i < len(cipherText); i += aes.BlockSize {
		block.Decrypt(plain[i:i+aes.BlockSize], cipherText[i:i+aes.BlockSize])
	}
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return "", errors.New("invalid padding")
	}
	return string(plain[:len(plain)-pad]), nil
}
