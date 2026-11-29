package onboarding

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/firebase"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/storage"
	"github.com/omni/ride/internal/referral"
)

type Handler struct {
	svc    *Service
	store  *storage.Store
	fb     *firebase.Client
	notify *notify.Service
	pool   *db.Pool
}

func NewHandler(svc *Service, pool *db.Pool, store *storage.Store, fb *firebase.Client, n *notify.Service) *Handler {
	return &Handler{svc: svc, pool: pool, store: store, fb: fb, notify: n}
}

// MountOnboarding registers the short onboarding flow under /api/onboarding.
func (h *Handler) MountOnboarding(r chi.Router) {
	r.Use(httpx.RoleGuard("driver"))
	r.Get("/", h.state)
	r.Patch("/", h.save)
}

// MountKYC registers the document flow under /api/onboard.
func (h *Handler) MountKYC(r chi.Router) {
	retired := func(w http.ResponseWriter, _ *http.Request) {
		httpx.Error(w, http.StatusGone, "KYC detail steps are retired. Use PATCH /api/onboarding.")
	}
	for _, p := range []string{"/personal-details", "/license-details", "/aadhaar-details", "/vehicle-details"} {
		r.Post(p, retired)
	}
	r.With(httpx.RoleGuard("driver")).Post("/upload-document", h.uploadDocument)
	r.With(httpx.RoleGuard("driver")).Post("/submit", h.submit)
	r.Get("/status", h.status)
	r.With(httpx.RoleGuard("admin")).Post("/admin/approve/{driverUserId}", h.approve)
}

func (h *Handler) state(w http.ResponseWriter, r *http.Request) {
	st, err := h.svc.State(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, st)
}

type saveBody struct {
	FullName              *string `json:"fullName"`
	Phone                 *string `json:"phone"`
	DriverID              *string `json:"driverId"`
	VehicleType           *string `json:"vehicleType"`
	BankAccountNumber     *string `json:"bankAccountNumber"`
	BankIfsc              *string `json:"bankIfsc"`
	BankAccountHolderName *string `json:"bankAccountHolderName"`
	ReferralCode          *string `json:"referralCode"`
}

func (b *saveBody) toInput() (Input, []httpx.FieldError) {
	var errs httpx.Errs
	in := Input{}

	trimmedName := func(path string, v *string, label string) *string {
		if v == nil {
			return nil
		}
		t := strings.TrimSpace(*v)
		if n := len([]rune(t)); n < 2 || n > 100 {
			errs.Add(path, label+" must be between 2 and 100 characters")
		}
		return &t
	}
	normalize := func(path string, v *string, fn func(string) (string, bool), msg string) *string {
		if v == nil {
			return nil
		}
		out, ok := fn(*v)
		if !ok {
			errs.Add(path, msg)
		}
		return &out
	}

	in.FullName = trimmedName("fullName", b.FullName, "Name")
	in.BankAccountHolderName = trimmedName("bankAccountHolderName", b.BankAccountHolderName, "Account holder name")
	in.Phone = normalize("phone", b.Phone, NormalizeIndianMobile, "Enter a valid 10-digit Indian mobile number")
	in.DriverID = normalize("driverId", b.DriverID, NormalizeDriverID, "Driver ID must be 8-20 letters or digits")
	in.BankAccountNumber = normalize("bankAccountNumber", b.BankAccountNumber, NormalizeBankAccount, "Enter a valid 9-18 digit bank account number")
	in.BankIfsc = normalize("bankIfsc", b.BankIfsc, NormalizeIfsc, "Enter a valid 11-character IFSC code (e.g. HDFC0001234)")
	in.ReferralCode = normalize("referralCode", b.ReferralCode, NormalizeReferralCode, "Enter a valid referral code")
	if b.VehicleType != nil {
		if !slices.Contains([]string{"auto", "sedan", "suv", "bike"}, *b.VehicleType) {
			errs.Add("vehicleType", "Invalid option: expected one of auto, sedan, suv, bike")
		}
		in.VehicleType = b.VehicleType
	}

	if in == (Input{}) && len(errs) == 0 {
		errs.Add("", "Provide at least one onboarding field")
	}
	return in, errs
}

func (h *Handler) save(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	var body saveBody
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		httpx.ValidationError(w, httpx.FieldError{Message: "Invalid body: " + err.Error()})
		return
	}
	in, errs := body.toInput()
	if len(errs) > 0 {
		httpx.ValidationError(w, errs...)
		return
	}

	st, err := h.svc.Save(r.Context(), httpx.MustUser(r).ID, in)
	var refErr *referral.Error
	if errors.As(err, &refErr) {
		httpx.Error(w, http.StatusBadRequest, refErr.Message)
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, st)
}

var documentTypes = []string{
	"driving_license_front", "driving_license_back", "driving_license_selfie",
	"aadhaar_front", "aadhaar_back",
	"vehicle_rc_front", "vehicle_rc_back", "vehicle_front", "vehicle_back",
	"profile_photo",
}

const maxUpload = 10 << 20

func (h *Handler) uploadDocument(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := httpx.MustUser(r)

	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+1<<20)
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		httpx.Error(w, http.StatusBadRequest, "No file uploaded")
		return
	}
	docType := r.FormValue("documentType")
	if !slices.Contains(documentTypes, docType) {
		httpx.Error(w, http.StatusBadRequest, "documentType must be one of: "+strings.Join(documentTypes, ", "))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "No file uploaded")
		return
	}
	defer file.Close()
	if header.Size > maxUpload {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "File too large")
		return
	}
	data, err := io.ReadAll(file)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "No file uploaded")
		return
	}

	profile, err := h.svc.Profile(ctx, user.ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if profile == nil {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found. Complete onboarding first.")
		return
	}

	up, err := h.store.UploadDocument(ctx, data, profile.ID, docType)
	if errors.Is(err, storage.ErrNotConfigured) {
		httpx.Error(w, http.StatusServiceUnavailable, "Document storage is not configured")
		return
	}
	if err != nil {
		slog.Warn("document upload failed", "err", err)
		httpx.Error(w, http.StatusBadRequest, "Could not process the image")
		return
	}

	_, err = h.pool.Exec(ctx, `
		WITH updated AS (
			UPDATE documents SET front_image_url = $3, ai_extraction_status = 'skipped', updated_at = now()
			WHERE driver_id = $1 AND document_type = $2 RETURNING id
		)
		INSERT INTO documents (driver_id, document_type, front_image_url, ai_extraction_status)
		SELECT $1, $2, $3, 'skipped' WHERE NOT EXISTS (SELECT 1 FROM updated)`, profile.ID, docType, up.PublicURL)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if docType == "profile_photo" {
		if _, err := h.pool.Exec(ctx, `UPDATE users SET photo_url = $2 WHERE id = $1`, user.ID, up.PublicURL); err != nil {
			httpx.WriteErr(w, err)
			return
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"publicUrl": up.PublicURL, "key": up.Key, "documentType": docType})
}

func (h *Handler) submit(w http.ResponseWriter, r *http.Request) {
	tag, err := h.pool.Exec(r.Context(),
		`UPDATE driver_profiles SET is_verified = false, updated_at = now() WHERE user_id = $1`, httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "submitted"})
}

type document struct {
	ID                 string     `json:"id"`
	DriverID           string     `json:"driverId"`
	DocumentType       string     `json:"documentType"`
	DocumentNumber     string     `json:"documentNumber"`
	FrontImageURL      string     `json:"frontImageUrl"`
	AIExtractionStatus *string    `json:"aiExtractionStatus"`
	IsVerified         *bool      `json:"isVerified"`
	RejectionReason    *string    `json:"rejectionReason"`
	CreatedAt          *time.Time `json:"createdAt"`
	UpdatedAt          *time.Time `json:"updatedAt"`
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	profile, err := h.svc.Profile(ctx, httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if profile == nil {
		httpx.JSON(w, http.StatusOK, map[string]any{"verified": false, "documents": []document{}})
		return
	}

	rows, err := h.pool.Query(ctx, `
		SELECT id::text, driver_id::text, document_type, document_number, front_image_url,
			ai_extraction_status, is_verified, rejection_reason, created_at, updated_at
		FROM documents WHERE driver_id = $1`, profile.ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	defer rows.Close()
	docs := []document{}
	for rows.Next() {
		var d document
		if err := rows.Scan(&d.ID, &d.DriverID, &d.DocumentType, &d.DocumentNumber, &d.FrontImageURL,
			&d.AIExtractionStatus, &d.IsVerified, &d.RejectionReason, &d.CreatedAt, &d.UpdatedAt); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		docs = append(docs, d)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"verified": profile.IsVerified, "documents": docs})
}

type approveBody struct {
	Approved *bool  `json:"approved"`
	Reason   string `json:"reason"`
}

func (b *approveBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.Approved != nil, "approved", "Invalid input: expected boolean, received undefined")
	return errs
}

func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	driverUserID := chi.URLParam(r, "driverUserId")

	var body approveBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	approved := *body.Approved

	tag, err := h.pool.Exec(ctx,
		`UPDATE driver_profiles SET is_verified = $2, updated_at = now() WHERE user_id = $1`, driverUserID, approved)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}

	if h.svc.OnVerificationChange != nil {
		h.svc.OnVerificationChange(ctx, driverUserID)
	}
	go func() {
		if err := h.fb.SetClaims(ctx, driverUserID, "driver", approved); err != nil {
			slog.Warn("set claims after approval", "err", err)
		}
	}()

	title, text := "Account Approved!", "Your driver account has been verified. You can now go online and accept rides."
	if !approved {
		reason := body.Reason
		if reason == "" {
			reason = "Please contact support."
		}
		title, text = "Application Update", "Your application was not approved. "+reason
	}
	h.notify.PushUser(ctx, driverUserID, notify.Message{
		Title: title, Body: text,
		Data: map[string]string{"type": "kyc_status", "approved": boolString(approved)},
	})

	status := "rejected"
	if approved {
		status = "approved"
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": status})
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
