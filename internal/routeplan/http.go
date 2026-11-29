package routeplan

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/maps"
	"time"
)

type Handler struct {
	parser   *Parser
	resolver *Resolver
	maps     *maps.Client
	cache    *cache.Cache
}

func NewHandler(p *Parser, r *Resolver, m *maps.Client, c *cache.Cache) *Handler {
	return &Handler{parser: p, resolver: r, maps: m, cache: c}
}

func (h *Handler) Mount(r chi.Router) {
	r.Use(httpx.RateLimit(h.cache, "ratelimit:route-plan", 20, time.Minute, httpx.ByUserOrIP))
	r.Use(requireVerifiedDriver)
	r.Post("/analyze", h.analyze)
	r.Post("/resolve", h.resolve)
	r.Post("/matrix", h.matrix)
}

func requireVerifiedDriver(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !httpx.MustUser(r).IsVerified {
			httpx.Error(w, http.StatusForbidden, "Your account is pending verification.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type latLng struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

func (p *latLng) check(path string, errs *httpx.Errs) {
	errs.Require(p.Lat != nil && *p.Lat >= -90 && *p.Lat <= 90, path+".lat", "lat must be between -90 and 90")
	errs.Require(p.Lng != nil && *p.Lng >= -180 && *p.Lng <= 180, path+".lng", "lng must be between -180 and 180")
}

func (p *latLng) point() *geo.Point {
	if p == nil || p.Lat == nil || p.Lng == nil {
		return nil
	}
	return &geo.Point{Lat: *p.Lat, Lng: *p.Lng}
}

type analyzeBody struct {
	Screens []ScreenText `json:"screens"`
	Rider   *latLng      `json:"rider"`
}

func (b *analyzeBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.Screens) >= 1 && len(b.Screens) <= 10, "screens", "Provide between 1 and 10 screens")
	for i, s := range b.Screens {
		path := fmt.Sprintf("screens.%d", i)
		errs.Require(len(s.ID) >= 1 && len(s.ID) <= 40, path+".id", "id must be 1-40 characters")
		errs.Require(len(s.Lines) <= 150, path+".lines", "At most 150 lines")
		for j, l := range s.Lines {
			errs.Require(len(l) <= 300, fmt.Sprintf("%s.lines.%d", path, j), "Line too long")
		}
	}
	if b.Rider != nil {
		b.Rider.check("rider", &errs)
	}
	return errs
}

type dropView struct {
	Address    string     `json:"address"`
	Unit       *string    `json:"unit"`
	Point      *geo.Point `json:"point"`
	NavigateTo string     `json:"navigateTo"`
	Problem    *string    `json:"problem"`
}

type orderView struct {
	ID           string   `json:"id"`
	Platform     string   `json:"platform"`
	Brand        *string  `json:"brand"`
	Category     Category `json:"category"`
	OrderRef     *string  `json:"orderRef"`
	CustomerName *string  `json:"customerName"`
	Screens      []string `json:"screens"`
	Drop         dropView `json:"drop"`
}

func (h *Handler) toView(r *http.Request, order ParsedOrder, index int, near *geo.Point) orderView {
	drop := *order.Drop
	resolved := h.resolver.ResolveDrop(r.Context(), drop, near)

	address := strings.TrimSpace(str(drop.Raw))
	if address == "" {
		address = str(drop.Address)
	}
	var unit *string
	if drop.Unit != nil && !IsFloorOnly(drop.Unit) && !strings.Contains(strings.ToLower(address), strings.ToLower(*drop.Unit)) {
		unit = drop.Unit
	}
	var problem *string
	if resolved.Problem != "" {
		problem = &resolved.Problem
	}
	screens := order.Screens
	if screens == nil {
		screens = []string{}
	}
	return orderView{
		ID: fmt.Sprintf("o%d", index), Platform: order.Platform, Brand: order.Brand, Category: order.Category,
		OrderRef: order.OrderRef, CustomerName: order.CustomerName, Screens: screens,
		Drop: dropView{Address: address, Unit: unit, Point: resolved.Point, NavigateTo: NavigationTarget(drop, &resolved), Problem: problem},
	}
}

const maxAnalyzeCharacters = 30_000

func (h *Handler) analyze(w http.ResponseWriter, r *http.Request) {
	var body analyzeBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	characters := 0
	for _, s := range body.Screens {
		for _, l := range s.Lines {
			characters += len(l)
		}
	}
	if characters > maxAnalyzeCharacters {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "Too much text to read at once.")
		return
	}

	parsed, err := h.parser.ParseScreens(r.Context(), body.Screens)
	if errors.Is(err, ErrParserUnavailable) {
		slog.Warn("analyze unavailable", "reason", err.Error())
		httpx.Error(w, http.StatusServiceUnavailable, "Reading screenshots is unavailable right now.")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	rider := body.Rider.point()
	orders := make([]orderView, len(parsed))
	var wg sync.WaitGroup
	for i, order := range parsed {
		wg.Go(func() { orders[i] = h.toView(r, order, i, rider) })
	}
	wg.Wait()

	used := map[string]bool{}
	var warnings []string
	for _, o := range orders {
		for _, s := range o.Screens {
			used[s] = true
		}
		if o.Drop.Problem != nil && !slices.Contains(warnings, *o.Drop.Problem) {
			warnings = append(warnings, *o.Drop.Problem)
		}
	}
	unread := []string{}
	for _, s := range body.Screens {
		if !used[s.ID] {
			unread = append(unread, s.ID)
		}
	}
	if warnings == nil {
		warnings = []string{}
	}
	if len(warnings) > 0 {
		slog.Error("could not place stops on the map", "warnings", warnings, "stops", len(orders))
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"orders": orders, "unreadScreens": unread, "warnings": warnings})
}

type resolveBody struct {
	Address string  `json:"address"`
	Rider   *latLng `json:"rider"`
}

func (b *resolveBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.Address) >= 3 && len(b.Address) <= 500, "address", "address must be 3-500 characters")
	if b.Rider != nil {
		b.Rider.check("rider", &errs)
	}
	return errs
}

func (h *Handler) resolve(w http.ResponseWriter, r *http.Request) {
	var body resolveBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	var pin *string
	if p := FindPincode(body.Address); p != "" {
		pin = &p
	}
	place := ParsedPlace{Address: &body.Address, Pincode: pin}
	resolved := h.resolver.ResolveDrop(r.Context(), place, body.Rider.point())
	httpx.JSON(w, http.StatusOK, map[string]any{"point": resolved.Point, "navigateTo": NavigationTarget(place, &resolved)})
}

type matrixBody struct {
	Points    []latLng `json:"points"`
	Start     *latLng  `json:"start"`
	StartOnly bool     `json:"startOnly"`
}

func (b *matrixBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.Points) >= 1 && len(b.Points) <= 14, "points", "Provide between 1 and 14 points")
	for i := range b.Points {
		b.Points[i].check(fmt.Sprintf("points.%d", i), &errs)
	}
	if b.Start != nil {
		b.Start.check("start", &errs)
	}
	return errs
}

func (h *Handler) matrix(w http.ResponseWriter, r *http.Request) {
	var body matrixBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	points := make([]geo.Point, len(body.Points))
	for i, p := range body.Points {
		points[i] = *p.point()
	}
	httpx.JSON(w, http.StatusOK, DriveMatrix(r.Context(), h.maps, points, body.Start.point(), body.StartOnly))
}
