package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type Publisher interface {
	Publish(ctx context.Context, channel, event string, data any)
}

// Hub publishes ride events, offers and driver location to Centrifugo.
type Hub struct {
	centrifugoURL string
	apiKey        string
	secret        []byte
	http          *http.Client
}

func New(centrifugoURL, apiKey, secret string) *Hub {
	return &Hub{
		centrifugoURL: centrifugoURL,
		apiKey:        apiKey,
		secret:        []byte(secret),
		http:          &http.Client{Timeout: 3 * time.Second},
	}
}

func (h *Hub) TokensEnabled() bool { return len(h.secret) > 0 }

func (h *Hub) Publish(ctx context.Context, channel, event string, data any) {
	if h.centrifugoURL == "" {
		return
	}
	if err := h.publishCentrifugo(ctx, channel, event, data); err != nil {
		slog.Error("centrifugo publish failed", "channel", channel, "event", event, "err", err)
	}
}

func (h *Hub) publishCentrifugo(ctx context.Context, channel, event string, data any) error {
	body, err := json.Marshal(map[string]any{
		"channel": channel,
		"data":    map[string]any{"event": event, "data": data},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.centrifugoURL+"/api/publish", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", h.apiKey)
	req.Header.Set("Authorization", "apikey "+h.apiKey)
	return h.do(req)
}

func (h *Hub) do(req *http.Request) error {
	resp, err := h.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	var reply struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err == nil && reply.Error != nil {
		return fmt.Errorf("centrifugo error %d: %s", reply.Error.Code, reply.Error.Message)
	}
	return nil
}

func (h *Hub) ConnectionToken(userID string, ttl time.Duration) (string, error) {
	return h.sign(jwt.MapClaims{"sub": userID, "exp": time.Now().Add(ttl).Unix()})
}

func (h *Hub) SubscriptionToken(userID, channel string, ttl time.Duration) (string, error) {
	return h.sign(jwt.MapClaims{"sub": userID, "channel": channel, "exp": time.Now().Add(ttl).Unix()})
}

func (h *Hub) sign(claims jwt.MapClaims) (string, error) {
	if !h.TokensEnabled() {
		return "", errors.New("realtime tokens are not configured")
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.secret)
}

func RideChannel(rideID string) string      { return "ride:" + rideID }
func SOSChannel(userID string) string       { return "user:" + userID + ":sos" }
func OfferChannel(driverID string) string   { return "driver:" + driverID + ":offers" }
func ShareChannel(shareToken string) string { return "share:" + shareToken }
