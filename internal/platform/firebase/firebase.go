package firebase

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	fb "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"firebase.google.com/go/v4/messaging"
	"google.golang.org/api/option"
)

type Client struct {
	auth *auth.Client
	msg  *messaging.Client
}

// New returns a client that logs instead of sending when no credentials are configured.
func New(ctx context.Context, credentialsJSON, credentialsPath string) (*Client, error) {
	var opt option.ClientOption
	switch {
	case credentialsJSON != "":
		opt = option.WithCredentialsJSON([]byte(credentialsJSON))
	case fileExists(credentialsPath):
		opt = option.WithCredentialsFile(credentialsPath)
	default:
		slog.Warn("firebase credentials not configured; auth and push are disabled")
		return &Client{}, nil
	}

	app, err := fb.NewApp(ctx, nil, opt)
	if err != nil {
		return nil, err
	}
	authClient, err := app.Auth(ctx)
	if err != nil {
		return nil, err
	}
	msgClient, err := app.Messaging(ctx)
	if err != nil {
		return nil, err
	}
	return &Client{auth: authClient, msg: msgClient}, nil
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func (c *Client) AuthEnabled() bool { return c != nil && c.auth != nil }

type Identity struct {
	UID   string
	Email string
}

var ErrAuthDisabled = errors.New("firebase auth is not configured")

func (c *Client) VerifyIDToken(ctx context.Context, token string) (*Identity, error) {
	if !c.AuthEnabled() {
		return nil, ErrAuthDisabled
	}
	t, err := c.auth.VerifyIDToken(ctx, token)
	if err != nil {
		return nil, err
	}
	email, _ := t.Claims["email"].(string)
	return &Identity{UID: t.UID, Email: email}, nil
}

func (c *Client) SetClaims(ctx context.Context, uid, role string, verified bool) error {
	if !c.AuthEnabled() {
		return nil
	}
	return c.auth.SetCustomUserClaims(ctx, uid, map[string]any{"role": role, "isVerified": verified})
}

type PushOptions struct {
	Sound string
}

// Push sends one data message. The returned bool is true when the token is no longer registered.
func (c *Client) Push(ctx context.Context, token, title, body string, data map[string]string, opts PushOptions) (stale bool, err error) {
	if c == nil || c.msg == nil {
		slog.Debug("mock push (firebase not configured)", "title", title)
		return false, nil
	}

	payload := make(map[string]string, len(data)+2)
	for k, v := range data {
		payload[k] = v
	}
	payload["title"] = title
	payload["body"] = body

	ttl := time.Duration(0)
	aps := &messaging.Aps{ContentAvailable: true}
	if opts.Sound != "" {
		aps.Sound = opts.Sound + ".caf"
	}
	msg := &messaging.Message{
		Token:   token,
		Data:    payload,
		Android: &messaging.AndroidConfig{Priority: "high", TTL: &ttl},
		APNS: &messaging.APNSConfig{
			Headers: map[string]string{"apns-priority": "10", "apns-push-type": "alert"},
			Payload: &messaging.APNSPayload{Aps: aps},
		},
	}
	if data["type"] != "ride_request" {
		msg.Notification = &messaging.Notification{Title: title, Body: body}
		msg.Android.Notification = &messaging.AndroidNotification{
			Sound:                 "default",
			ChannelID:             "ride_requests_call_v3",
			Priority:              messaging.PriorityMax,
			DefaultVibrateTimings: true,
		}
	}

	if _, err := c.msg.Send(ctx, msg); err != nil {
		if messaging.IsUnregistered(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}
