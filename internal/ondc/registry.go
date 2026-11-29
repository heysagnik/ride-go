package ondc

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const registryCacheTTL = 10 * time.Minute

type Registry struct {
	baseURL string
	country string
	domain  string
	keys    *Keys
	http    *http.Client

	mu    sync.Mutex
	cache map[string]cachedKey
}

type cachedKey struct {
	key     ed25519.PublicKey
	expires time.Time
}

func NewRegistry(baseURL, country, domain string, keys *Keys) *Registry {
	return &Registry{baseURL: baseURL, country: country, domain: domain, keys: keys, http: &http.Client{Timeout: 8 * time.Second}, cache: map[string]cachedKey{}}
}

type lookupEntry struct {
	SubscriberID     string `json:"subscriber_id"`
	UkID             string `json:"ukId"`
	SigningPublicKey string `json:"signing_public_key"`
	ValidFrom        string `json:"valid_from"`
	ValidUntil       string `json:"valid_until"`
	Status           string `json:"status"`
	Type             string `json:"type"`
}

// SigningKey returns the public signing key registered for a subscriber's unique key id.
func (r *Registry) SigningKey(ctx context.Context, subscriberID, ukID, role string) (ed25519.PublicKey, error) {
	cacheKey := strings.Join([]string{subscriberID, ukID, role}, "|")
	r.mu.Lock()
	if c, ok := r.cache[cacheKey]; ok && time.Now().Before(c.expires) {
		r.mu.Unlock()
		return c.key, nil
	}
	r.mu.Unlock()

	body, err := json.Marshal(map[string]string{
		"subscriber_id": subscriberID, "domain": r.domain, "country": r.country,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/v2.0/lookup", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", r.keys.AuthorizationHeader(body, time.Now(), outboundTTL))
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry lookup failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry lookup returned %d", resp.StatusCode)
	}

	var entries []lookupEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("registry lookup response: %w", err)
	}

	now := time.Now()
	for _, e := range entries {
		if e.SubscriberID != subscriberID || (e.UkID != "" && e.UkID != ukID) || (e.Type != "" && !strings.EqualFold(e.Type, role)) {
			continue
		}
		if e.Status != "" && !strings.EqualFold(e.Status, "SUBSCRIBED") {
			continue
		}
		if from, err := time.Parse(time.RFC3339, e.ValidFrom); err == nil && now.Before(from) {
			continue
		}
		if until, err := time.Parse(time.RFC3339, e.ValidUntil); err == nil && now.After(until) {
			continue
		}
		key, err := ParsePublicKey(e.SigningPublicKey)
		if err != nil {
			continue
		}
		r.mu.Lock()
		r.cache[cacheKey] = cachedKey{key: key, expires: now.Add(registryCacheTTL)}
		r.mu.Unlock()
		return key, nil
	}
	return nil, errors.New("subscriber is not registered with a valid signing key")
}
