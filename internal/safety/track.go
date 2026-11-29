package safety

import (
	_ "embed"
	"net/http"
)

//go:embed track.html
var trackPage []byte

// TrackPage serves the page behind a share link; it reads the ride from /api/safety/share-trip/{token}.
func TrackPage(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// The map tile server requires a referrer; sending only the origin keeps the token private.
	h.Set("Referrer-Policy", "strict-origin")
	_, _ = w.Write(trackPage)
}
