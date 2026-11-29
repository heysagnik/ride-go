package rides

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/coupons"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
)

type Handler struct {
	svc     *Service
	fare    *fare.Service
	coupons *coupons.Service
	cache   *cache.Cache
}

func NewHandler(svc *Service, f *fare.Service, c *coupons.Service, ch *cache.Cache) *Handler {
	return &Handler{svc: svc, fare: f, coupons: c, cache: ch}
}

func (h *Handler) MountRides(r chi.Router) {
	r.Get("/fare-estimate", h.fareEstimate)
	r.Get("/offers", h.offers)
	r.Get("/active", h.active)
	r.Post("/validate-coupon", h.validateCoupon)
	r.Post("/request", h.request)
	r.Get("/history", h.history)
	r.With(httpx.RoleGuard("driver")).Post("/status", h.updateStatus)
	r.With(httpx.RoleGuard("driver"), httpx.RateLimit(h.cache, "ratelimit:otp-verify", 10, 10*time.Minute, httpx.ByUserOrIP)).
		Post("/verify-otp", h.verifyOTP)
	r.Get("/driver/{driverId}", h.driverCard)
	r.Post("/{rideId}/retry-matching", h.retryMatching)
	r.With(httpx.RoleGuard("driver")).Post("/{rideId}/resend-otp", h.resendOTP)
	r.Get("/{rideId}/eta", h.eta)
	r.Get("/{rideId}/track", h.track)
	r.Post("/{rideId}/cancel", h.cancel)
	r.Post("/{rideId}/rate", h.rate)
	r.Get("/{rideId}", h.get)
}

func (h *Handler) MountMatching(r chi.Router) {
	r.With(httpx.RoleGuard("admin")).Post("/match", h.match)
	r.Get("/requests", h.requests)
	r.Post("/respond", h.respond)
	r.Post("/accept", h.accept)
}

type placeBody struct {
	Lat     *float64 `json:"lat"`
	Lng     *float64 `json:"lng"`
	Address *string  `json:"address"`
}

func (p placeBody) validate(path string, errs *httpx.Errs) {
	errs.Require(p.Lat != nil, path+".lat", "Invalid input: expected number, received undefined")
	errs.Require(p.Lng != nil, path+".lng", "Invalid input: expected number, received undefined")
	errs.Require(p.Address != nil, path+".address", "Invalid input: expected string, received undefined")
}

func (p placeBody) place() matching.Place {
	if p.Lat == nil || p.Lng == nil || p.Address == nil {
		return matching.Place{}
	}
	return matching.Place{Lat: *p.Lat, Lng: *p.Lng, Address: *p.Address}
}

func ValidPaymentMethod(m string) bool { return m == "cash" || m == "upi" || m == "card" }

type requestBody struct {
	Pickup         placeBody `json:"pickup"`
	Drop           placeBody `json:"drop"`
	RideType       string    `json:"rideType"`
	PaymentMethod  string    `json:"paymentMethod"`
	CouponCode     string    `json:"couponCode"`
	IdempotencyKey string    `json:"idempotencyKey"`
}

func (b *requestBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	b.Pickup.validate("pickup", &errs)
	b.Drop.validate("drop", &errs)
	errs.Require(fare.ValidRideType(b.RideType), "rideType", "Invalid option: expected one of bike, auto, parcel, human")
	if b.PaymentMethod == "" {
		b.PaymentMethod = "cash"
	}
	errs.Require(ValidPaymentMethod(b.PaymentMethod), "paymentMethod", "Invalid option: expected one of cash, upi, card")
	if b.IdempotencyKey != "" {
		errs.Require(len(b.IdempotencyKey) >= 8 && len(b.IdempotencyKey) <= 80, "idempotencyKey", "Must be 8-80 characters")
	}
	return errs
}

func (h *Handler) request(w http.ResponseWriter, r *http.Request) {
	var body requestBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	res, err := h.svc.Create(r.Context(), CreateInput{
		CustomerID: httpx.MustUser(r).ID, Pickup: body.Pickup.place(), Drop: body.Drop.place(),
		RideType: body.RideType, PaymentMethod: body.PaymentMethod,
		CouponCode: body.CouponCode, IdempotencyKey: body.IdempotencyKey,
	})
	WriteCreateResult(w, res, err, "You already have an active ride")
}

// WriteCreateResult renders the outcome of Service.Create for both customer and partner endpoints.
func WriteCreateResult(w http.ResponseWriter, res *CreateResult, err error, conflictMessage string) {
	var conflict *ConflictError
	switch {
	case errors.As(err, &conflict):
		httpx.JSON(w, http.StatusConflict, map[string]any{"error": conflictMessage, "rideId": conflict.RideID, "status": conflict.Status})
	case err != nil:
		httpx.WriteErr(w, err)
	case res.IdempotentReplay:
		httpx.JSON(w, http.StatusOK, res)
	default:
		httpx.JSON(w, http.StatusAccepted, res)
	}
}

func queryFloat(r *http.Request, name string) (float64, bool) {
	v, err := strconv.ParseFloat(r.URL.Query().Get(name), 64)
	return v, err == nil && !math.IsNaN(v)
}

type fareOption struct {
	EstimatedFare float64        `json:"estimatedFare"`
	Breakdown     fare.Breakdown `json:"breakdown"`
}

func (h *Handler) fareEstimate(w http.ResponseWriter, r *http.Request) {
	pLat, ok1 := queryFloat(r, "pickupLat")
	pLng, ok2 := queryFloat(r, "pickupLng")
	dLat, ok3 := queryFloat(r, "dropLat")
	dLng, ok4 := queryFloat(r, "dropLng")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		httpx.Error(w, http.StatusBadRequest, "pickupLat, pickupLng, dropLat, dropLng are required")
		return
	}
	pickup, drop := geo.Point{Lat: pLat, Lng: pLng}, geo.Point{Lat: dLat, Lng: dLng}
	ctx := r.Context()

	if rt := r.URL.Query().Get("rideType"); fare.ValidRideType(rt) {
		httpx.JSON(w, http.StatusOK, h.fare.Calculate(ctx, pickup, drop, rt))
		return
	}

	bike := h.fare.Calculate(ctx, pickup, drop, "bike")
	auto := h.fare.Calculate(ctx, pickup, drop, "auto")
	parcel := h.fare.Calculate(ctx, pickup, drop, "parcel")
	option := func(e fare.Estimate) fareOption { return fareOption{e.EstimatedFare, e.Breakdown} }
	httpx.JSON(w, http.StatusOK, map[string]any{
		"distanceKm":  bike.DistanceKm,
		"durationMin": bike.DurationMin,
		"options": map[string]fareOption{
			"bike": option(bike), "auto": option(auto), "parcel": option(parcel), "human": option(bike),
		},
	})
}

func (h *Handler) offers(w http.ResponseWriter, r *http.Request) {
	offers, err := h.coupons.Available(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"offers": offers})
}

type couponBody struct {
	Code string   `json:"code"`
	Fare *float64 `json:"fare"`
}

func (b *couponBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.Code != "", "code", "Too small: expected string to have >=1 characters")
	errs.Require(b.Fare != nil && *b.Fare > 0, "fare", "Too small: expected number to be >0")
	return errs
}

func (h *Handler) validateCoupon(w http.ResponseWriter, r *http.Request) {
	var body couponBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	offer, err := h.coupons.Find(r.Context(), body.Code, "")
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if offer == nil {
		httpx.Error(w, http.StatusNotFound, "Invalid or expired coupon code")
		return
	}
	if !offer.MeetsMinFare(*body.Fare) {
		httpx.Error(w, http.StatusBadRequest, "Minimum fare of ₹"+offer.MinFareValue()+" required for this coupon")
		return
	}
	discount := offer.Discount(*body.Fare)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"code": offer.Code, "discount": discount, "finalFare": math.Max(0, *body.Fare-discount),
	})
}

func (h *Handler) active(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Active(r.Context(), httpx.MustUser(r))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) history(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.History(r.Context(), httpx.MustUser(r))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.GetForParty(r.Context(), httpx.MustUser(r).ID, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) eta(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Eta(r.Context(), httpx.MustUser(r).ID, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) track(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Track(r.Context(), httpx.MustUser(r).ID, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) retryMatching(w http.ResponseWriter, r *http.Request) {
	n, err := h.svc.RetryMatching(r.Context(), httpx.MustUser(r).ID, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "ok", "driversNotified": n})
}

type statusBody struct {
	RideID string `json:"rideId"`
	Status string `json:"status"`
}

func validUUID(s string) bool { _, err := uuid.Parse(s); return err == nil }

func (b *statusBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(validUUID(b.RideID), "rideId", "Invalid UUID")
	errs.Require(b.Status == StatusEnRoute || b.Status == StatusArrived || b.Status == StatusCompleted,
		"status", "Invalid option: expected one of driver_en_route, driver_arrived, ride_completed")
	return errs
}

func (h *Handler) updateStatus(w http.ResponseWriter, r *http.Request) {
	var body statusBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	if err := h.svc.UpdateStatus(r.Context(), httpx.MustUser(r).ID, body.RideID, body.Status); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

type otpBody struct {
	RideID string `json:"rideId"`
	OTP    string `json:"otp"`
}

func (b *otpBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(validUUID(b.RideID), "rideId", "Invalid UUID")
	valid := len(b.OTP) == 4 && strings.Trim(b.OTP, "0123456789") == ""
	errs.Require(valid, "otp", "Invalid string: must match pattern /^\\d{4}$/")
	return errs
}

func (h *Handler) verifyOTP(w http.ResponseWriter, r *http.Request) {
	var body otpBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	if err := h.svc.VerifyOTP(r.Context(), httpx.MustUser(r).ID, body.RideID, body.OTP); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "verified", "rideStarted": true})
}

func (h *Handler) resendOTP(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.ResendOTP(r.Context(), httpx.MustUser(r).ID, chi.URLParam(r, "rideId")); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "otp_resent"})
}

type cancelBody struct {
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	var body cancelBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	ctx := r.Context()
	user := httpx.MustUser(r)
	ride, err := h.svc.Get(ctx, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if ride == nil {
		httpx.Error(w, http.StatusNotFound, "Ride not found")
		return
	}

	profileID, err := h.svc.ProfileID(ctx, user.ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	actor := Actor{
		IsCustomer: ride.CustomerID == user.ID,
		IsDriver:   profileID != "" && ride.DriverID != nil && *ride.DriverID == profileID,
	}
	res, err := h.svc.Cancel(ctx, ride.ID, actor, body.Reason, body.IdempotencyKey)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

type rateBody struct {
	Rating  json.RawMessage `json:"rating"`
	Comment string          `json:"comment"`
	value   int
}

func (b *rateBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	raw := strings.Trim(string(b.Rating), `"`)
	v, err := strconv.ParseFloat(raw, 64)
	errs.Require(err == nil && v >= 1 && v <= 5, "rating", "Rating must be a number between 1 and 5")
	b.value = int(math.Round(v))
	return errs
}

func (h *Handler) rate(w http.ResponseWriter, r *http.Request) {
	var body rateBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	user := httpx.MustUser(r)
	if err := h.svc.Rate(r.Context(), user.ID, user.Role, chi.URLParam(r, "rideId"), body.value, body.Comment); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "rated"})
}

func (h *Handler) driverCard(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.DriverCard(r.Context(), chi.URLParam(r, "driverId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

type matchBody struct {
	RideID  string `json:"rideId"`
	Request struct {
		CustomerID string    `json:"customerId"`
		Pickup     placeBody `json:"pickup"`
		Drop       placeBody `json:"drop"`
		RideType   string    `json:"rideType"`
	} `json:"request"`
}

func (b *matchBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(validUUID(b.RideID), "rideId", "Invalid UUID")
	errs.Require(b.Request.CustomerID != "", "request.customerId", "Invalid input: expected string")
	b.Request.Pickup.validate("request.pickup", &errs)
	b.Request.Drop.validate("request.drop", &errs)
	errs.Require(fare.ValidRideType(b.Request.RideType), "request.rideType", "Invalid option")
	return errs
}

func (h *Handler) match(w http.ResponseWriter, r *http.Request) {
	var body matchBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	req := matching.Request{
		CustomerID: body.Request.CustomerID, Pickup: body.Request.Pickup.place(),
		Drop: body.Request.Drop.place(), RideType: body.Request.RideType,
	}
	drivers, err := h.svc.matching.FindDrivers(r.Context(), req)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if len(drivers) == 0 {
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "no_drivers_found", "rideId": body.RideID})
		return
	}
	if _, err := h.svc.matching.SendOffers(r.Context(), body.RideID, drivers, req); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "drivers_notified", "count": len(drivers), "rideId": body.RideID})
}

func (h *Handler) requests(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.RequestsForDriver(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

type claimBody struct {
	RideID   string `json:"rideId"`
	Response string `json:"response"`
	Location *struct {
		Lat *float64 `json:"lat"`
		Lng *float64 `json:"lng"`
	} `json:"location"`
	requireResponse bool
}

func (b *claimBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(validUUID(b.RideID), "rideId", "Invalid UUID")
	if b.requireResponse {
		errs.Require(b.Response == "accepted" || b.Response == "rejected", "response", "Invalid option: expected one of accepted, rejected")
	}
	if b.Location != nil {
		errs.Require(b.Location.Lat != nil && b.Location.Lng != nil, "location", "lat and lng are required")
	}
	return errs
}

func (b *claimBody) point() *geo.Point {
	if b.Location == nil || b.Location.Lat == nil || b.Location.Lng == nil {
		return nil
	}
	return &geo.Point{Lat: *b.Location.Lat, Lng: *b.Location.Lng}
}

func (h *Handler) respond(w http.ResponseWriter, r *http.Request) {
	body := claimBody{requireResponse: true}
	if !httpx.Decode(w, r, &body) {
		return
	}
	user := httpx.MustUser(r)
	ride, err := h.svc.Respond(r.Context(), user.ID, body.RideID, body.Response == "accepted", body.point())
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if ride == nil {
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "rejected"})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "assigned", "rideId": body.RideID})
}

func (h *Handler) accept(w http.ResponseWriter, r *http.Request) {
	var body claimBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	ride, err := h.svc.Accept(r.Context(), httpx.MustUser(r).ID, body.RideID, body.point())
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "assigned", "rideId": body.RideID, "ride": ride})
}
