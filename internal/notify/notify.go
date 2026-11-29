package notify

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/firebase"
	"github.com/omni/ride/internal/platform/realtime"
)

type Service struct {
	pool *db.Pool
	fb   *firebase.Client
	hub  realtime.Publisher
}

func New(pool *db.Pool, fb *firebase.Client, hub realtime.Publisher) *Service {
	return &Service{pool: pool, fb: fb, hub: hub}
}

func (s *Service) Publish(ctx context.Context, channel, event string, data any) {
	s.hub.Publish(ctx, channel, event, data)
}

type Message struct {
	Title string
	Body  string
	Data  map[string]string
	Sound string
}

func (s *Service) tokensFor(ctx context.Context, userIDs ...string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT token FROM device_tokens WHERE user_id = ANY($1) AND is_active = true`, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tokens []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// PushUsers sends one message to every active device of the given users.
func (s *Service) PushUsers(ctx context.Context, userIDs []string, msg Message) {
	if len(userIDs) == 0 {
		return
	}
	tokens, err := s.tokensFor(ctx, userIDs...)
	if err != nil {
		slog.Error("load device tokens", "err", err)
		return
	}
	s.pushTokens(ctx, tokens, msg)
}

func (s *Service) PushUser(ctx context.Context, userID string, msg Message) {
	s.PushUsers(ctx, []string{userID}, msg)
}

// PushEach sends a per-user message, for payloads that differ by recipient.
func (s *Service) PushEach(ctx context.Context, perUser map[string]Message) {
	var wg sync.WaitGroup
	for userID, msg := range perUser {
		wg.Go(func() { s.PushUser(ctx, userID, msg) })
	}
	wg.Wait()
}

const pushConcurrency = 16

func (s *Service) pushTokens(ctx context.Context, tokens []string, msg Message) {
	sem := make(chan struct{}, pushConcurrency)
	var wg sync.WaitGroup
	for _, token := range tokens {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			stale, err := s.fb.Push(ctx, token, msg.Title, msg.Body, msg.Data, firebase.PushOptions{Sound: msg.Sound})
			if err != nil {
				slog.Error("fcm send failed", "err", err)
				return
			}
			if stale {
				if _, err := s.pool.Exec(ctx, `DELETE FROM device_tokens WHERE token = $1`, token); err != nil {
					slog.Warn("remove stale token", "err", err)
				}
			}
		})
	}
	wg.Wait()
}

// RideEvent emits a lifecycle event on the realtime channel and as a push to the recipient.
func (s *Service) RideEvent(ctx context.Context, rideID, event, recipientUserID string, data map[string]any, title, body string) {
	push := Message{Title: title, Body: body, Data: stringify(data)}
	push.Data["type"] = event
	push.Data["rideId"] = rideID

	var wg sync.WaitGroup
	wg.Go(func() { s.hub.Publish(ctx, realtime.RideChannel(rideID), event, data) })
	wg.Go(func() { s.PushUser(ctx, recipientUserID, push) })
	wg.Wait()
}

// stringify flattens values for FCM data payloads, which only carry strings.
func stringify(data map[string]any) map[string]string {
	out := make(map[string]string, len(data)+2)
	for k, v := range data {
		if str, ok := v.(string); ok {
			out[k] = str
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			continue
		}
		out[k] = string(raw)
	}
	return out
}
