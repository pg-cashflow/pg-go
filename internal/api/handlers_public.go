package api

import (
	"context"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/localization"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

const (
	RefreshCookieName = "pg_refresh_token"
	RefreshCookiePath = "/api/auth"
)

func (h *Handlers) isProduction() bool {
	return strings.EqualFold(h.AppEnv, "production")
}

func (h *Handlers) isStaging() bool {
	return strings.EqualFold(strings.TrimSpace(h.AppEnv), "staging")
}

// refreshCookieSecure reports whether the refresh cookie must carry the Secure flag.
// Production and staging always set it unconditionally. Non-deployed environments
// (development/test) set it on direct TLS or trusted-proxy HTTPS.
func (h *Handlers) refreshCookieSecure(c *gin.Context) bool {
	if h.isProduction() || h.isStaging() || (c.Request != nil && c.Request.TLS != nil) {
		return true
	}
	if len(h.TrustedProxies) > 0 {
		trustedPeer := c.GetBool("proxy.trusted_peer") ||
			(c.Request != nil && isTrustedProxyPeer(c.Request.RemoteAddr, h.TrustedProxies))
		return trustedPeer && strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
	}
	return strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

func (h *Handlers) setRefreshCookie(c *gin.Context, token string, expiresAt time.Time) {
	c.SetSameSite(http.SameSiteStrictMode)
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 0 {
		maxAge = -1
	}
	c.SetCookie(
		RefreshCookieName,
		token,
		maxAge,
		RefreshCookiePath,
		"", // host-only
		h.refreshCookieSecure(c),
		true, // HttpOnly
	)
}

func (h *Handlers) clearRefreshCookie(c *gin.Context) {
	c.SetSameSite(http.SameSiteStrictMode)
	// Attributes must match the set call, or browsers keep the original cookie.
	c.SetCookie(RefreshCookieName, "", -1, RefreshCookiePath, "", h.refreshCookieSecure(c), true)
}

type paymentPageI18n struct {
	Lang         string
	Title        string
	MetaDesc     string
	PayText      string
	DueCodeLabel string
	ExpiresLabel string
	KYCPolicy    string
	PayButton    string
	AlreadyPaid  string
}

var paymentPageLocales = map[string]paymentPageI18n{
	"en-IN": {
		Lang:         "en",
		Title:        "Pay rent",
		MetaDesc:     "Rent payment due for",
		PayText:      "Pay",
		DueCodeLabel: "Due code",
		ExpiresLabel: "expires",
		KYCPolicy:    "Mandatory KYC Policy: In compliance with RBI regulations and platform security standards, tenant identity verification is required before making payments. Please log in to complete verification and pay securely via UPI, Card, or Netbanking.",
		PayButton:    "Log in to Pay Due",
		AlreadyPaid:  "This due is already paid or waived.",
	},
	"te-IN": {
		Lang:         "te",
		Title:        "అద్దె చెల్లించండి",
		MetaDesc:     "అద్దె చెల్లింపు బాకీ",
		PayText:      "చెల్లించాల్సిన వారు:",
		DueCodeLabel: "బాకీ కోడ్",
		ExpiresLabel: "గడువు",
		KYCPolicy:    "తప్పనిసరి KYC విధానం: RBI నిబంధనలు మరియు ప్లాట్‌ఫారమ్ భద్రతా ప్రమాణాలకు అనుగుణంగా, చెల్లింపులు చేయడానికి ముందు అద్దెదారు గుర్తింపు ధృవీకరణ అవసరం. దయచేసి ధృవీకరణను పూర్తి చేయడానికి మరియు UPI, కార్డ్ లేదా నెట్‌బ్యాంకింగ్ ద్వారా సురక్షితంగా చెల్లించడానికి లాగిన్ అవ్వండి.",
		PayButton:    "బాకీ చెల్లించడానికి లాగిన్ అవ్వండి",
		AlreadyPaid:  "ఈ బాకీ ఇప్పటికే చెల్లించబడింది లేదా మినహాయించబడింది.",
	},
	"ta-IN": {
		Lang:         "ta",
		Title:        "வாடகை செலுத்தவும்",
		MetaDesc:     "வாடகை நிலுவைத்தொகை",
		PayText:      "செலுத்த வேண்டியவர்:",
		DueCodeLabel: "நிலுவைக் குறியீடு",
		ExpiresLabel: "காலாவதி",
		KYCPolicy:    "கட்டாய KYC கொள்கை: RBI விதிமுறைகள் மற்றும் தள பாதுகாப்பு தரநிலைகளின்படி, பணம் செலுத்துவதற்கு முன் வாடகைதாரர் அடையாள சரிபார்ப்பு அவசியம். சரிபார்ப்பை முடித்து UPI, கார்டு அல்லது நெட்பேங்கிங் மூலம் பாதுகாப்பாக செலுத்த உள்நுழையவும்.",
		PayButton:    "நிலுவையைச் செலுத்த உள்நுழையவும்",
		AlreadyPaid:  "இந்த நிலுவைத்தொகை ஏற்கனவே செலுத்தப்பட்டது அல்லது தள்ளுபடி செய்யப்பட்டது.",
	},
	"kn-IN": {
		Lang:         "kn",
		Title:        "ಬಾಡಿಗೆ ಪಾವತಿಸಿ",
		MetaDesc:     "ಬಾಡಿಗೆ ಬಾಕಿ",
		PayText:      "ಪಾವತಿಸಬೇಕಾದವರು:",
		DueCodeLabel: "ಬಾಕಿ ಕೋಡ್",
		ExpiresLabel: "ಮುಕ್ತಾಯ",
		KYCPolicy:    "ಕಡ್ಡಾಯ KYC ನೀತಿ: RBI ನಿಯಮಗಳು ಮತ್ತು ಪ್ಲಾಟ್‌ಫಾರ್ಮ್ ಭದ್ರತಾ ಮಾನದಂಡಗಳ ಅನುಸಾರವಾಗಿ, ಪಾವತಿ ಮಾಡುವ ಮೊದಲು ಬಾಡಿಗೆದಾರರ ಗುರುತಿನ ಪರಿಶೀಲನೆ ಅಗತ್ಯವಿದೆ. ದಯವಿಟ್ಟು ಪರಿಶೀಲನೆ ಪೂರ್ಣಗೊಳಿಸಲು ಮತ್ತು UPI, ಕಾರ್ಡ್ ಅಥವಾ ನೆಟ್‌ಬ್ಯಾಂಕಿಂಗ್ ಮೂಲಕ ಸುರಕ್ಷಿತವಾಗಿ ಪಾವತಿಸಲು ಲಾಗಿನ್ ಆಗಿ.",
		PayButton:    "ಬಾಕಿ ಪಾವತಿಸಲು ಲಾಗಿನ್ ಆಗಿ",
		AlreadyPaid:  "ಈ ಬಾಕಿಯನ್ನು ಈಗಾಗಲೇ ಪಾವತಿಸಲಾಗಿದೆ ಅಥವಾ ಮನ್ನಾ ಮಾಡಲಾಗಿದೆ.",
	},
}

var paymentPageTmpl = template.Must(template.New("pay").Parse(`<!DOCTYPE html>
<html lang="{{.Lang}}">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.Title}} — {{.PropertyName}}</title>
  <meta property="og:type" content="website">
  <meta property="og:title" content="Pay ₹{{.AmountRupees}} — {{.PropertyName}}{{if .RoomNumber}} · Room {{.RoomNumber}}{{end}}">
  <meta property="og:description" content="{{.MetaDesc}} {{.PropertyName}}.">
  <style>
    body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:1.5rem;background:#f7f7f5;color:#1a1a1a}
    main{max-width:28rem;margin:2rem auto;background:#fff;padding:2rem;border-radius:14px;box-shadow:0 1px 3px rgba(0,0,0,0.05)}
    h1{font-size:1.4rem;margin:0 0 .5rem}
    .amt{font-size:2.25rem;font-weight:700;margin:1rem 0;color:#0f172a}
    .meta{color:#64748b;font-size:.9rem;margin:.25rem 0}
    .info{background:#f8fafc;border:1px solid #e2e8f0;padding:1rem;border-radius:10px;margin:1.25rem 0;font-size:.875rem;line-height:1.5;color:#334155}
    .row{display:flex;gap:.75rem;flex-wrap:wrap;margin:1.5rem 0 0}
    a.btn{appearance:none;border:0;background:#0f172a;color:#fff;padding:.75rem 1.25rem;border-radius:10px;font-size:1rem;font-weight:600;text-decoration:none;display:block;width:100%;text-align:center;box-sizing:border-box}
    a.btn:hover{background:#1e293b}
    .done{background:#f0fdf4;border:1px solid #bbf7d0;color:#166534;padding:1rem;border-radius:10px;font-size:.9rem}
  </style>
</head>
<body>
<main>
  <h1>{{.PropertyName}}</h1>
  <p class="meta">{{.PayText}} {{.OwnerName}}{{if .RoomNumber}} · Room {{.RoomNumber}}{{end}}</p>
  <p class="amt">₹{{.AmountRupees}}</p>
  <p class="meta">{{.DueCodeLabel}}: {{.DueCode}} · {{.ExpiresLabel}} {{.ExpiresAt}}</p>
  {{if .Payable}}
  <div class="info">
    <strong>{{.KYCPolicy}}</strong>
  </div>
  <div class="row">
    <a class="btn" href="/tenant/dues">{{.PayButton}}</a>
  </div>
  {{else}}
  <p class="done">{{.AlreadyPaid}}</p>
  {{end}}
</main>
</body>
</html>`))

type paymentPageData struct {
	Lang         string
	Title        string
	MetaDesc     string
	PayText      string
	DueCodeLabel string
	ExpiresLabel string
	KYCPolicy    string
	PayButton    string
	AlreadyPaid  string

	PropertyName string
	OwnerName    string
	RoomNumber   *string
	AmountRupees string
	DueCode      string
	ExpiresAt    string
	Payable      bool
}

// PaymentPage serves GET /p/:token.
// It displays due metadata and directs the tenant to the authenticated app for mandatory KYC and payment.
// Crucially, it does not create a Cashfree order on GET (protecting against WhatsApp link crawlers)
// and does not expose unauthenticated personal UPI QR codes.
func (h *Handlers) PaymentPage(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")

	if h.MagicLink == nil {
		c.String(http.StatusServiceUnavailable, "Payment links are unavailable.")
		return
	}
	view, err := h.MagicLink.ResolveToken(c.Request.Context(), c.Param("token"))
	if err != nil {
		status := http.StatusNotFound
		switch {
		case errors.Is(err, magiclink.ErrTokenExpired):
			status = http.StatusGone
		case errors.Is(err, magiclink.ErrTokenUsed):
			status = http.StatusGone
		}
		c.String(status, "This payment link is invalid or expired.")
		return
	}

	rawLang := strings.TrimSpace(c.Query("lang"))
	var queryLang *string
	if rawLang != "" {
		lower := strings.ToLower(rawLang)
		switch {
		case strings.HasPrefix(lower, "te"):
			norm := "te-IN"
			queryLang = &norm
		case strings.HasPrefix(lower, "ta"):
			norm := "ta-IN"
			queryLang = &norm
		case strings.HasPrefix(lower, "kn"):
			norm := "kn-IN"
			queryLang = &norm
		case strings.HasPrefix(lower, "en"):
			norm := "en-IN"
			queryLang = &norm
		default:
			queryLang = &rawLang
		}
	}
	locale := localization.ResolveLocale(queryLang, c.Request)
	i18n, ok := paymentPageLocales[locale]
	if !ok {
		i18n = paymentPageLocales["en-IN"]
	}

	payable := view.Due.Status == domain.DueStatusPending || view.Due.Status == domain.DueStatusPartial
	accept := c.GetHeader("Accept")
	if strings.Contains(accept, "application/json") {
		c.JSON(http.StatusOK, gin.H{
			"property_name": view.PropertyName,
			"owner_name":    view.OwnerName,
			"room_number":   view.RoomNumber,
			"amount_paise":  view.AmountPaise,
			"due_code":      view.Due.DueCode,
			"payable":       payable,
			"redirect_url":  "/tenant/dues",
			"locale":        locale,
		})
		return
	}

	data := paymentPageData{
		Lang:         i18n.Lang,
		Title:        i18n.Title,
		MetaDesc:     i18n.MetaDesc,
		PayText:      i18n.PayText,
		DueCodeLabel: i18n.DueCodeLabel,
		ExpiresLabel: i18n.ExpiresLabel,
		KYCPolicy:    i18n.KYCPolicy,
		PayButton:    i18n.PayButton,
		AlreadyPaid:  i18n.AlreadyPaid,

		PropertyName: view.PropertyName,
		OwnerName:    view.OwnerName,
		RoomNumber:   view.RoomNumber,
		AmountRupees: cashfree.FormatPaiseToRupees(view.AmountPaise),
		DueCode:      view.Due.DueCode,
		ExpiresAt:    view.ExpiresAt.Format("02 Jan 2006 15:04 MST"),
		Payable:      payable,
	}

	c.Header("Content-Type", "text/html; charset=utf-8")
	_ = paymentPageTmpl.Execute(c.Writer, data)
}

type pushSubBody struct {
	Endpoint string `json:"endpoint" binding:"required"`
	Keys     struct {
		P256dh string `json:"p256dh" binding:"required"`
		Auth   string `json:"auth" binding:"required"`
	} `json:"keys" binding:"required"`
}

// otpEndpointDisabledMsg is returned by the deprecated custom phone-OTP login
// routes. Per docs/specs/auth-frontend-backend-contract.md §1.1, Firebase
// Phone Auth is the single front door; this path is a Gate C.4 deprecation,
// not a 404 — 410 Gone signals "this existed and is intentionally retired"
// to any client/integration still pointed at it.
const otpEndpointDisabledMsg = "custom phone OTP login is disabled; use Firebase authentication"

// OTPRequest handled POST /auth/otp/request. Disabled per ticket C.4: the
// legacy path silently downgraded phone-login verification to email whenever
// no SMS gateway was configured (always true — see internal/app/channels.go),
// bypassing Firebase's device attestation and fraud checks entirely. It no
// longer calls into auth.Service at all, so re-wiring it back on requires a
// deliberate code change, not a config flip.
func (h *Handlers) OTPRequest(c *gin.Context) {
	apierr.RespondClientErr(c, http.StatusGone, otpEndpointDisabledMsg, apierr.CodeAuthEndpointDisabled)
}

// OTPVerify handled POST /auth/otp/verify. Disabled alongside OTPRequest —
// see ticket C.4 and the comment on OTPRequest.
func (h *Handlers) OTPVerify(c *gin.Context) {
	apierr.RespondClientErr(c, http.StatusGone, otpEndpointDisabledMsg, apierr.CodeAuthEndpointDisabled)
}

// authAuditReason maps authentication errors to stable, non-sensitive audit labels.
// Never include raw Firebase tokens, refresh tokens, OTPs, phone numbers, or emails
// in security audit logs.
func authAuditReason(err error) string {
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, auth.ErrFirebaseNotConfigured):
		return "firebase_not_configured"
	case errors.Is(err, auth.ErrEmailNotVerified):
		return "email_not_verified"
	case errors.Is(err, auth.ErrNoAccount):
		return "account_not_found"
	case errors.Is(err, auth.ErrInvalidInvite):
		return "invalid_invite"
	case errors.Is(err, auth.ErrTenantVacated):
		return "tenant_vacated"
	case errors.Is(err, auth.ErrAccessRevoked):
		return "account_disabled"
	case errors.Is(err, auth.ErrAccountReLinkDenied):
		return "identity_relink_denied"
	case errors.Is(err, auth.ErrIdentityMergeRequired):
		return "identity_merge_required"
	case errors.Is(err, auth.ErrReplayDetected):
		return "refresh_replay_detected"
	case errors.Is(err, auth.ErrInvalidToken):
		return "invalid_token"
	case errors.Is(err, auth.ErrRefreshTokenExpired):
		return "refresh_token_expired"
	default:
		return "authentication_failed"
	}
}

// RevokeSessions handles POST /auth/revoke-sessions.
// Revokes all active sessions for the user EXCEPT the caller's current session.
// Note: We deliberately do not bump users.token_version here, as that would invalidate
// the caller's own access token immediately. Global token_version bumps are reserved
// for administrative account freezes / deactivations.
// AuthAuditPolicy classifies whether an authentication audit event must be durably
// persisted before granting a session or privilege elevation.
type AuthAuditPolicy int

const (
	AuditBestEffort AuthAuditPolicy = iota
	AuditRequired
)

func (p AuthAuditPolicy) String() string {
	if p == AuditRequired {
		return "required"
	}
	return "best_effort"
}

var ErrAuthAuditUnavailable = errors.New("auth audit unavailable")

const CodeAuthAuditUnavailable apierr.Code = "auth.audit_unavailable"

func (h *Handlers) recordAuthAudit(c *gin.Context, ev postgres.AuthAuditEvent) {
	_ = h.recordAuthAuditWithPolicy(c, ev, AuditBestEffort)
}

func (h *Handlers) recordAuthAuditWithPolicy(c *gin.Context, ev postgres.AuthAuditEvent, policy AuthAuditPolicy) error {
	if h.AuthAudit == nil {
		RecordAuthAuditRepoMissing()
		if policy == AuditRequired && (h.AppEnv == "production" || h.AppEnv == "staging" || h.AuthAuditOutbox != nil) {
			RecordAuthAuditTotalLoss()
			if h.AuthAuditReadiness != nil {
				h.AuthAuditReadiness.MarkDegraded("auth_audit_repo_missing")
			}
			slog.Error("CRITICAL: security.auth.audit_total_loss",
				"event", ev.EventType,
				"outcome", ev.Outcome,
				"policy", policy.String(),
				"reason", "auth_audit_repo_missing",
				"environment", h.AppEnv,
			)
			return ErrAuthAuditUnavailable
		}
		slog.Error("security.auth.audit_repo_missing",
			"event", ev.EventType,
			"outcome", ev.Outcome,
			"environment", h.AppEnv,
		)
		return nil
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if ev.ClientIPFingerprint == "" && h.AuthAuditHMAC != "" && c != nil {
		ev.ClientIPFingerprint = postgres.AuthAuditFingerprint(h.AuthAuditHMAC, "client_ip", c.ClientIP())
	}
	if ev.RequestID == nil && c != nil {
		reqIDStr := ""
		if c.Request != nil {
			reqIDStr = RequestIDFromContext(c.Request.Context())
		}
		if reqIDStr == "" {
			reqIDStr = strings.TrimSpace(c.GetHeader("X-Request-ID"))
		}
		if rid, err := uuid.Parse(reqIDStr); err == nil {
			ev.RequestID = &rid
		}
	}
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	if err := h.AuthAudit.Record(ctx, ev); err != nil {
		RecordAuthAuditWriteFailure()
		slog.Error("security.auth.audit_write_failed",
			"event", ev.EventType,
			"outcome", ev.Outcome,
			"err", err,
		)
		var outboxErr error
		if h.AuthAuditOutbox != nil {
			outboxErr = h.AuthAuditOutbox.Enqueue(ev)
			if outboxErr == nil {
				if h.AuthAuditReadiness != nil {
					h.AuthAuditReadiness.MarkHealthy("spool")
				}
				return nil
			}
			slog.Error("security.auth.audit_outbox_enqueue_failed",
				"event", ev.EventType,
				"outcome", ev.Outcome,
				"err", outboxErr,
			)
		} else {
			outboxErr = errors.New("auth audit outbox is nil")
		}
		RecordAuthAuditTotalLoss()
		if h.AuthAuditReadiness != nil {
			h.AuthAuditReadiness.MarkDegraded("total_audit_loss")
		}
		slog.Error("CRITICAL: security.auth.audit_total_loss",
			"event", ev.EventType,
			"outcome", ev.Outcome,
			"policy", policy.String(),
			"db_err", err,
			"outbox_err", outboxErr,
		)
		if policy == AuditRequired {
			return ErrAuthAuditUnavailable
		}
		return nil
	}
	RecordAuthAuditEvent(ev.EventType, ev.Outcome)
	if h.AuthAuditReadiness != nil {
		h.AuthAuditReadiness.MarkHealthy("db")
	}
	return nil
}

func (h *Handlers) authServiceOwnsAudit() bool {
	_, ok := h.Auth.(*auth.Service)
	return ok
}

func (h *Handlers) userIdentityFingerprint(user *domain.User) string {
	if user == nil || h.AuthAuditHMAC == "" {
		return ""
	}
	if strings.TrimSpace(user.Phone) != "" {
		return postgres.AuthAuditFingerprint(h.AuthAuditHMAC, "phone", user.Phone)
	}
	if strings.TrimSpace(user.Email) != "" {
		return postgres.AuthAuditFingerprint(h.AuthAuditHMAC, "email", user.Email)
	}
	return ""
}

func (h *Handlers) RevokeSessions(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		return
	}
	if h.Auth == nil {
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
		return
	}
	cookie, _ := c.Cookie(RefreshCookieName)
	if err := h.Auth.RevokeOtherSessions(c.Request.Context(), claims.UserID, claims.FamilyID, cookie); err != nil {
		reason := "service_error"
		if errors.Is(err, auth.ErrNoCurrentSession) {
			reason = "current_session_unavailable"
		}
		slog.Warn("security.auth.sessions_revoke_others",
			"event", "auth.sessions.revoke_others",
			"outcome", "failure",
			"reason", reason,
			"actor_user_id", claims.UserID,
		)
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.sessions.revoke_others",
			Outcome:         "failure",
			ReasonCode:      reason,
			ActorID:         &claims.UserID,
			SubjectUserID:   &claims.UserID,
			PropertyID:      claims.PropertyID,
			SessionFamilyID: claims.FamilyID,
		})
		if errors.Is(err, auth.ErrNoCurrentSession) {
			apierr.RespondClientErr(c, http.StatusBadRequest, "cannot identify current session", apierr.CodeRequestInvalidBody)
			return
		}
		respondErr(c, err)
		return
	}
	slog.Info("security.auth.sessions_revoke_others",
		"event", "auth.sessions.revoke_others",
		"outcome", "success",
		"actor_user_id", claims.UserID,
	)
	if !h.authServiceOwnsAudit() {
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.sessions.revoke_others",
			Outcome:         "success",
			ActorID:         &claims.UserID,
			SubjectUserID:   &claims.UserID,
			PropertyID:      claims.PropertyID,
			SessionFamilyID: claims.FamilyID,
		})
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type firebaseAuthBody struct {
	IDToken    string `json:"id_token" binding:"required"`
	InviteCode string `json:"invite_code"`
}

// FirebaseAuth handles POST /auth/firebase — exchange Firebase ID token for app JWT.
func (h *Handlers) FirebaseAuth(c *gin.Context) {
	var body firebaseAuthBody
	if err := c.ShouldBindJSON(&body); err != nil {
		apierr.RespondBindErr(c, "id_token required", apierr.CodeRequestInvalidBody)
		return
	}
	_, user, err := h.Auth.VerifyFirebaseAndIssueToken(c.Request.Context(), body.IDToken, body.InviteCode)
	if err != nil {
		reason := authAuditReason(err)
		slog.Warn("security.auth.login",
			"event", "auth.login",
			"outcome", "failure",
			"method", "firebase",
			"reason", reason,
		)
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:  "auth.login",
			Outcome:    "failure",
			ReasonCode: reason,
			AuthMethod: "firebase",
		})
		status := http.StatusUnauthorized
		msg := "authentication failed"
		code := apierr.CodeAuthInvalidFirebaseToken
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			status = http.StatusTooManyRequests
			msg = "too many requests"
			code = apierr.CodeAuthRateLimited
		case errors.Is(err, auth.ErrRateLimiterUnavailable):
			status = http.StatusServiceUnavailable
			msg = "service temporarily unavailable"
			code = apierr.Code("service.unavailable")
		case errors.Is(err, auth.ErrFirebaseNotConfigured):
			status = http.StatusServiceUnavailable
			msg = "firebase auth not configured"
			code = apierr.CodeAuthFirebaseNotConfigured
		case errors.Is(err, auth.ErrEmailNotVerified):
			status = http.StatusForbidden
			msg = "email is not verified with Google — please verify your email or use phone OTP"
			code = apierr.CodeAuthEmailNotVerified
		case errors.Is(err, auth.ErrNoAccount):
			status = http.StatusNotFound
			msg = "unable to complete sign-in with this account — try your existing sign-in method or contact your owner"
			code = apierr.CodeAuthNoAccount
		case errors.Is(err, auth.ErrInvalidInvite):
			status = http.StatusNotFound
			msg = "get the PG invite code from your owner"
			code = apierr.CodeAuthInvalidInvite
		case errors.Is(err, auth.ErrTenantVacated):
			status = http.StatusForbidden
			msg = "access revoked"
			code = apierr.CodeAuthAccessRevoked
		case errors.Is(err, auth.ErrAccessRevoked):
			status = http.StatusForbidden
			msg = "access revoked: account disabled"
			code = apierr.CodeAuthAccessRevoked
		case errors.Is(err, auth.ErrAccountReLinkDenied):
			status = http.StatusForbidden
			msg = "account re-link denied: requires verified Google email match"
			code = apierr.CodeAuthForbidden
		case errors.Is(err, auth.ErrIdentityMergeRequired):
			status = http.StatusConflict
			msg = "unable to complete sign-in with this account — try your existing sign-in method or contact your owner"
			code = apierr.CodeAuthIdentityMergeRequired
		}
		respondErr(c, clientErrWithCode(status, msg, code))
		return
	}
	if user != nil && user.Role == domain.RoleTenant && user.TenantID == nil && user.PropertyID != nil && h.Joins != nil {
		var slotInviteID *uuid.UUID
		if h.InviteResolver != nil && body.InviteCode != "" {
			if res, err := h.InviteResolver.Resolve(c.Request.Context(), body.InviteCode); err == nil {
				if res.SlotInvite != nil && res.SlotInvite.BoundPhone != "" &&
					auth.NormalizePhone(user.Phone) != auth.NormalizePhone(res.SlotInvite.BoundPhone) {
					slog.Warn("security.auth.login",
						"event", "auth.login",
						"outcome", "failure",
						"method", "firebase",
						"reason", "invite_phone_mismatch",
						"user_id", user.ID,
					)
					h.recordAuthAudit(c, postgres.AuthAuditEvent{
						EventType:           "auth.login",
						Outcome:             "failure",
						ReasonCode:          "invite_phone_mismatch",
						ActorID:             &user.ID,
						SubjectUserID:       &user.ID,
						PropertyID:          user.PropertyID,
						AuthMethod:          "firebase",
						IdentityFingerprint: h.userIdentityFingerprint(user),
					})
					respondErr(c, clientErrWithCode(http.StatusNotFound, "get the PG invite code from your owner", apierr.CodeAuthInvalidInvite))
					return
				}
				slotInviteID = res.SlotInviteID
			}
		}
		if _, err := h.Joins.EnsurePending(c.Request.Context(), user, *user.PropertyID, slotInviteID); err != nil {
			slog.Error("security.auth.login",
				"event", "auth.login",
				"outcome", "failure",
				"method", "firebase",
				"reason", "join_initialization_failed",
				"user_id", user.ID,
			)
			h.recordAuthAudit(c, postgres.AuthAuditEvent{
				EventType:           "auth.login",
				Outcome:             "failure",
				ReasonCode:          "join_initialization_failed",
				ActorID:             &user.ID,
				SubjectUserID:       &user.ID,
				PropertyID:          user.PropertyID,
				AuthMethod:          "firebase",
				IdentityFingerprint: h.userIdentityFingerprint(user),
			})
			c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "join queue failed"})
			return
		}
	}
	h.attachUserLocale(c.Request.Context(), c.Request, user)
	accToken, refToken, err := h.Auth.IssueSessionWithClient(c.Request.Context(), user, c.Request.UserAgent(), c.ClientIP())
	if err != nil || refToken == "" {
		if errors.Is(err, auth.ErrAtomicAuditUnavailable) {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
		slog.Error("security.auth.login",
			"event", "auth.login",
			"outcome", "failure",
			"method", "firebase",
			"reason", "session_creation_failed",
			"user_id", user.ID,
		)
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:           "auth.login",
			Outcome:             "failure",
			ReasonCode:          "session_creation_failed",
			ActorID:             &user.ID,
			SubjectUserID:       &user.ID,
			PropertyID:          user.PropertyID,
			AuthMethod:          "firebase",
			IdentityFingerprint: h.userIdentityFingerprint(user),
		})
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{
			Error: "session creation failed",
		})
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
			EventType:           "auth.login",
			Outcome:             "success",
			ActorID:             &user.ID,
			SubjectUserID:       &user.ID,
			PropertyID:          user.PropertyID,
			AuthMethod:          "firebase",
			IdentityFingerprint: h.userIdentityFingerprint(user),
			Metadata:            map[string]any{"role": string(user.Role)},
		}, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	h.setRefreshCookie(c, refToken, time.Now().Add(auth.RefreshTokenTTL))
	slog.Info("security.auth.login",
		"event", "auth.login",
		"outcome", "success",
		"method", "firebase",
		"user_id", user.ID,
		"role", user.Role,
	)
	mfaRequired := auth.IsPrivilegedRole(user.Role)
	c.JSON(http.StatusOK, gin.H{
		"token":        accToken,
		"user":         user,
		"mfa_required": mfaRequired,
		"mfa_verified": !mfaRequired,
	})
}

// AuthRefresh handles POST /auth/refresh.
// Reads the HttpOnly refresh token cookie, rotates the token in its family, and issues a fresh 15-minute access token.
func (h *Handlers) AuthRefresh(c *gin.Context) {
	cookie, err := c.Cookie(RefreshCookieName)
	if err != nil || strings.TrimSpace(cookie) == "" {
		c.JSON(http.StatusUnauthorized, apierr.ErrorEnvelope{
			Error: "missing refresh token",
			Code:  apierr.CodeAuthUnauthorized,
		})
		return
	}

	newAccessToken, newRefreshToken, user, err := h.Auth.RotateRefreshTokenWithClient(c.Request.Context(), cookie, c.Request.UserAgent(), c.ClientIP())
	if err != nil {
		if errors.Is(err, auth.ErrReplayDetected) {
			slog.Warn("security.auth.refresh_replay_detected",
				"event", "auth.refresh_replay_detected",
				"outcome", "blocked",
			)
			var lost *postgres.ReplayAuditLostError
			if errors.As(err, &lost) {
				h.recordAuthAudit(c, lost.Event)
			} else if !h.authServiceOwnsAudit() {
				h.recordAuthAudit(c, postgres.AuthAuditEvent{
					EventType:  "auth.refresh_replay",
					Outcome:    "blocked",
					ReasonCode: "replay_detected",
					AuthMethod: "refresh",
				})
			}
		} else {
			h.recordAuthAudit(c, postgres.AuthAuditEvent{
				EventType:  "auth.refresh",
				Outcome:    "failure",
				ReasonCode: authAuditReason(err),
				AuthMethod: "refresh",
			})
		}
		// Only clear the session cookie for definitive, permanent auth failures.
		// Transient errors (DB timeouts, network blips) must not destroy the session.
		isDefinitiveFailure := errors.Is(err, auth.ErrInvalidToken) ||
			errors.Is(err, auth.ErrRefreshTokenExpired) ||
			errors.Is(err, auth.ErrReplayDetected) ||
			errors.Is(err, auth.ErrTenantVacated) ||
			errors.Is(err, auth.ErrAccessRevoked)

		if isDefinitiveFailure {
			h.clearRefreshCookie(c)
		}

		code := apierr.CodeAuthUnauthorized
		msg := "invalid or expired refresh token"
		status := http.StatusUnauthorized

		switch {
		case errors.Is(err, auth.ErrReplayDetected):
			code = apierr.CodeAuthAccessRevoked
			msg = "refresh token replay detected: session family revoked"
		case errors.Is(err, auth.ErrTenantVacated):
			code = apierr.CodeAuthAccessRevoked
			msg = "tenant vacated"
			status = http.StatusForbidden
		case errors.Is(err, auth.ErrAccessRevoked):
			code = apierr.CodeAuthAccessRevoked
			msg = "account disabled"
			status = http.StatusForbidden
		case errors.Is(err, auth.ErrAtomicAuditUnavailable):
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		case !isDefinitiveFailure:
			// Transient server-side failure: client must retry, session is intact.
			c.JSON(http.StatusServiceUnavailable, apierr.ErrorEnvelope{
				Error: "refresh temporarily unavailable, please retry",
			})
			return
		}

		c.JSON(status, apierr.ErrorEnvelope{
			Error: msg,
			Code:  code,
		})
		return
	}

	// Set the refresh cookie whenever the service returns a successor token (normal rotation
	// or AEAD-recovered grace-window retry after a lost Set-Cookie response). If
	// newRefreshToken is empty (e.g., grace material expired), leave the cookie untouched.
	if newRefreshToken != "" {
		if user != nil {
			if !h.authServiceOwnsAudit() {
				if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
					EventType:     "auth.refresh",
					Outcome:       "success",
					ActorID:       &user.ID,
					SubjectUserID: &user.ID,
					PropertyID:    user.PropertyID,
					AuthMethod:    "refresh",
					Metadata:      map[string]any{"role": string(user.Role)},
				}, AuditRequired); err != nil {
					apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
					return
				}
			}
			slog.Info("security.auth.refresh_rotated",
				"event", "auth.refresh_rotated",
				"outcome", "success",
				"user_id", user.ID,
				"role", user.Role,
			)
		}
		h.setRefreshCookie(c, newRefreshToken, time.Now().Add(auth.RefreshTokenTTL))
	}
	h.attachUserLocale(c.Request.Context(), c.Request, user)
	resp := gin.H{"token": newAccessToken, "user": user}
	if claims, err := auth.VerifyToken(h.JWTSecret, newAccessToken); err == nil {
		resp["mfa_required"] = claims.MFARequired
		resp["mfa_verified"] = claims.MFAVerified
	}
	c.JSON(http.StatusOK, resp)
}

// AuthLogout handles POST /auth/logout.
// It prefers the refresh cookie and uses a verified access token only when the cookie is absent.
func (h *Handlers) AuthLogout(c *gin.Context) {
	cookie, cookieErr := c.Cookie(RefreshCookieName)
	cookiePresent := cookieErr == nil && strings.TrimSpace(cookie) != ""

	confirmed := false
	reasonCode := ""
	authMethod := "refresh"
	var actorID *uuid.UUID
	var familyID *uuid.UUID
	var revokeErr error

	if cookiePresent {
		if h.Auth == nil {
			revokeErr = errors.New("auth service unavailable")
		} else if detailed, ok := h.Auth.(AuthLogoutDetailService); ok {
			revoked, err := detailed.RevokeSessionWithDetails(c.Request.Context(), cookie)
			revokeErr = err
			if errors.Is(revokeErr, auth.ErrSessionNotFound) {
				revokeErr = nil
				reasonCode = "unknown_or_already_revoked"
			}
			if revoked != nil && revokeErr == nil {
				if revoked.UserID != uuid.Nil && revoked.FamilyID != uuid.Nil {
					confirmed = true
					actorID = &revoked.UserID
					familyID = &revoked.FamilyID
				} else {
					reasonCode = "invalid_revocation_result"
				}
			}
		} else {
			// The legacy method does not identify the affected family.
			// A nil error therefore cannot prove that a family was revoked.
			revokeErr = h.Auth.RevokeSession(c.Request.Context(), cookie)
			if errors.Is(revokeErr, auth.ErrSessionNotFound) {
				revokeErr = nil
				reasonCode = "unknown_or_already_revoked"
			}
		}
		if !confirmed && reasonCode == "" && revokeErr == nil {
			reasonCode = "unknown_or_already_revoked"
		}
	} else {
		authMethod = "bearer"
		rawToken, headerPresent := bearerTokenFromRequest(c)
		switch {
		case !headerPresent:
			reasonCode = "no_session_credentials"
		case rawToken == "":
			reasonCode = "invalid_bearer_token"
		default:
			claims, err := auth.VerifyToken(h.JWTSecret, rawToken)
			switch {
			case err != nil:
				reasonCode = "invalid_bearer_token"
			case claims.UserID == uuid.Nil || claims.Subject != claims.UserID.String():
				reasonCode = "invalid_bearer_claims"
			case claims.FamilyID == nil || *claims.FamilyID == uuid.Nil:
				reasonCode = "missing_family_id"
			case h.Auth == nil:
				revokeErr = errors.New("auth service unavailable")
			default:
				actorID = &claims.UserID
				familyID = claims.FamilyID
				revokeErr = h.Auth.RevokeDeviceSession(c.Request.Context(), claims.UserID, *claims.FamilyID)
				if errors.Is(revokeErr, auth.ErrSessionNotFound) {
					revokeErr = nil
					reasonCode = "unknown_or_already_revoked"
				} else if revokeErr == nil {
					confirmed = true
				}
			}
		}
	}

	if revokeErr != nil {
		// Keep a presented refresh cookie so the browser can retry after an outage.
		slog.Error("security.auth.logout",
			"event", "auth.logout",
			"outcome", "failure",
			"reason", "session_revocation_failed",
		)
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.logout",
			Outcome:         "failure",
			ReasonCode:      "session_revocation_failed",
			ActorID:         actorID,
			SubjectUserID:   actorID,
			SessionFamilyID: familyID,
			AuthMethod:      authMethod,
			Metadata:        map[string]any{"refresh_cookie_present": cookiePresent},
		})
		c.JSON(http.StatusServiceUnavailable, apierr.ErrorEnvelope{
			Error: "remote session revocation is pending; retry logout",
		})
		return
	}

	h.clearRefreshCookie(c)
	if confirmed {
		slog.Info("security.auth.logout",
			"event", "auth.logout",
			"outcome", "success",
			"method", authMethod,
			"refresh_cookie_present", cookiePresent,
			"actor_user_id", actorID,
			"session_family_id", familyID,
		)
	} else {
		if reasonCode == "" {
			reasonCode = "unknown_or_already_revoked"
		}
		slog.Info("security.auth.logout",
			"event", "auth.logout",
			"outcome", "not_confirmed",
			"method", authMethod,
			"refresh_cookie_present", cookiePresent,
			"reason", reasonCode,
		)
	}

	// The auth service records successful family revocations transactionally.
	// The handler records unknown, already-revoked, and invalid-token outcomes.
	if !confirmed || !h.authServiceOwnsAudit() {
		outcome := "success"
		if !confirmed {
			outcome = "not_found"
			if reasonCode != "unknown_or_already_revoked" && reasonCode != "no_session_credentials" {
				outcome = "blocked"
			}
		}
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.logout",
			Outcome:         outcome,
			ReasonCode:      reasonCode,
			ActorID:         actorID,
			SubjectUserID:   actorID,
			SessionFamilyID: familyID,
			AuthMethod:      authMethod,
			Metadata: map[string]any{
				"refresh_cookie_present": cookiePresent,
				"revoked":                confirmed,
			},
		})
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "revoked": confirmed})
}

func bearerTokenFromRequest(c *gin.Context) (token string, headerPresent bool) {
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if header == "" {
		return "", false
	}
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", true
	}
	return parts[1], true
}

// GetActiveSessions handles GET /auth/sessions.
// Returns list of active device sessions for the authenticated user.
func (h *Handlers) GetActiveSessions(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		return
	}
	if h.Auth == nil {
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
		return
	}
	cookie, _ := c.Cookie(RefreshCookieName)
	sessions, err := h.Auth.ListSessions(c.Request.Context(), claims.UserID, claims.FamilyID, cookie)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"sessions": sessions})
}

// DeleteSession handles DELETE /auth/sessions/:id.
// Revokes an individual active device session belonging to the authenticated user.
func (h *Handlers) DeleteSession(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		return
	}
	sessionID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		apierr.RespondBindErr(c, "invalid session id", apierr.CodeRequestInvalidBody)
		return
	}
	if h.Auth == nil {
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
		return
	}
	if err := h.Auth.RevokeDeviceSession(c.Request.Context(), claims.UserID, sessionID); err != nil {
		if errors.Is(err, auth.ErrSessionNotFound) {
			slog.Warn("security.auth.session_revoke",
				"event", "auth.session.revoke",
				"outcome", "not_found",
				"actor_user_id", claims.UserID,
				"target_family_id", sessionID,
			)
			h.recordAuthAudit(c, postgres.AuthAuditEvent{
				EventType:       "auth.session.revoke",
				Outcome:         "not_found",
				ReasonCode:      "session_not_found",
				ActorID:         &claims.UserID,
				SubjectUserID:   &claims.UserID,
				PropertyID:      claims.PropertyID,
				SessionFamilyID: &sessionID,
			})
			apierr.RespondClientErr(c, http.StatusNotFound, "session not found", apierr.CodeRequestNotFound)
			return
		}
		slog.Error("security.auth.session_revoke",
			"event", "auth.session.revoke",
			"outcome", "failure",
			"reason", "service_error",
			"actor_user_id", claims.UserID,
			"target_family_id", sessionID,
		)
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.session.revoke",
			Outcome:         "failure",
			ReasonCode:      "service_error",
			ActorID:         &claims.UserID,
			SubjectUserID:   &claims.UserID,
			PropertyID:      claims.PropertyID,
			SessionFamilyID: &sessionID,
		})
		respondErr(c, err)
		return
	}
	slog.Info("security.auth.session_revoke",
		"event", "auth.session.revoke",
		"outcome", "success",
		"actor_user_id", claims.UserID,
		"target_family_id", sessionID,
	)
	if !h.authServiceOwnsAudit() {
		h.recordAuthAudit(c, postgres.AuthAuditEvent{
			EventType:       "auth.session.revoke",
			Outcome:         "success",
			ActorID:         &claims.UserID,
			SubjectUserID:   &claims.UserID,
			PropertyID:      claims.PropertyID,
			SessionFamilyID: &sessionID,
		})
	}
	// If the user revoked their currently active session, clear the refresh cookie
	if claims.FamilyID != nil && *claims.FamilyID == sessionID {
		h.clearRefreshCookie(c)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type authIdentityService interface {
	ListIdentities(ctx context.Context, userID uuid.UUID) ([]auth.UserIdentity, error)
	LinkIdentity(ctx context.Context, userID uuid.UUID, idToken string) error
	MergeIdentity(ctx context.Context, currentUserID uuid.UUID, currentFreshIDToken, secondaryIDToken string) error
}

// ListAuthIdentities handles GET /api/auth/identities.
func (h *Handlers) ListAuthIdentities(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.RespondClientErr(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	svc, ok := h.Auth.(authIdentityService)
	if !ok || svc == nil {
		c.JSON(http.StatusOK, gin.H{"identities": []auth.UserIdentity{}})
		return
	}
	identities, err := svc.ListIdentities(c.Request.Context(), claims.UserID)
	if err != nil {
		respondErr(c, err)
		return
	}
	if identities == nil {
		identities = []auth.UserIdentity{}
	}
	c.JSON(http.StatusOK, gin.H{"identities": identities})
}

type linkIdentityBody struct {
	IDToken string `json:"id_token" binding:"required"`
}

// LinkAuthIdentity handles POST /api/auth/identities/link.
func (h *Handlers) LinkAuthIdentity(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.RespondClientErr(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	var body linkIdentityBody
	if err := c.ShouldBindJSON(&body); err != nil {
		apierr.RespondBindErr(c, "id_token required", apierr.CodeRequestInvalidBody)
		return
	}
	svc, ok := h.Auth.(authIdentityService)
	if !ok || svc == nil {
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
		return
	}
	if err := svc.LinkIdentity(c.Request.Context(), claims.UserID, body.IDToken); err != nil {
		switch {
		case errors.Is(err, auth.ErrIdentityAlreadyLinked):
			respondErr(c, clientErrWithCode(http.StatusConflict, "this sign-in method is already linked to another account", apierr.CodeAuthIdentityAlreadyLinked))
		case errors.Is(err, auth.ErrInvalidFirebaseToken):
			respondErr(c, clientErrWithCode(http.StatusUnauthorized, "invalid firebase token", apierr.CodeAuthInvalidFirebaseToken))
		case errors.Is(err, auth.ErrFirebaseNotConfigured):
			respondErr(c, clientErrWithCode(http.StatusServiceUnavailable, "firebase auth not configured", apierr.CodeAuthFirebaseNotConfigured))
		case errors.Is(err, auth.ErrAtomicAuditUnavailable):
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
		default:
			respondErr(c, err)
		}
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
			EventType:     "auth.identity.link",
			Outcome:       "success",
			ActorID:       &claims.UserID,
			SubjectUserID: &claims.UserID,
			PropertyID:    claims.PropertyID,
			AuthMethod:    "firebase",
		}, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type mergeIdentityBody struct {
	CurrentIDToken   string `json:"current_id_token" binding:"required"`
	SecondaryIDToken string `json:"secondary_id_token" binding:"required"`
}

// MergeAuthIdentity handles POST /api/auth/identities/merge.
func (h *Handlers) MergeAuthIdentity(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.RespondClientErr(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	var body mergeIdentityBody
	if err := c.ShouldBindJSON(&body); err != nil {
		apierr.RespondBindErr(c, "current_id_token and secondary_id_token required", apierr.CodeRequestInvalidBody)
		return
	}
	svc, ok := h.Auth.(authIdentityService)
	if !ok || svc == nil {
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
		return
	}
	if err := svc.MergeIdentity(c.Request.Context(), claims.UserID, body.CurrentIDToken, body.SecondaryIDToken); err != nil {
		switch {
		case errors.Is(err, auth.ErrIdentityAlreadyLinked):
			respondErr(c, clientErrWithCode(http.StatusConflict, "this sign-in method is already linked to another account", apierr.CodeAuthIdentityAlreadyLinked))
		case errors.Is(err, auth.ErrStaleAuthToken):
			respondErr(c, clientErrWithCode(http.StatusUnauthorized, "recent authentication required for both accounts", apierr.CodeAuthInvalidFirebaseToken))
		case errors.Is(err, auth.ErrInvalidFirebaseToken):
			respondErr(c, clientErrWithCode(http.StatusUnauthorized, "invalid firebase token", apierr.CodeAuthInvalidFirebaseToken))
		case errors.Is(err, auth.ErrFirebaseNotConfigured):
			respondErr(c, clientErrWithCode(http.StatusServiceUnavailable, "firebase auth not configured", apierr.CodeAuthFirebaseNotConfigured))
		case errors.Is(err, auth.ErrAtomicAuditUnavailable):
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
		default:
			respondErr(c, err)
		}
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
			EventType:     "auth.identity.merge",
			Outcome:       "success",
			ActorID:       &claims.UserID,
			SubjectUserID: &claims.UserID,
			PropertyID:    claims.PropertyID,
			AuthMethod:    "firebase",
		}, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) attachUserLocale(ctx context.Context, r *http.Request, user *domain.User) {
	if user == nil {
		return
	}
	if h.PreferencesStore != nil {
		if pref, err := h.PreferencesStore.GetByUserID(ctx, user.ID); err == nil && pref != nil {
			user.Locale = pref.Locale
			user.HasSavedPreference = true
			user.Theme = pref.Theme
			user.HasSavedTheme = pref.Theme != nil
			return
		}
	}
	if loc := localization.FromContext(ctx); loc != localization.DefaultLocale {
		user.Locale = loc
	} else {
		user.Locale = localization.ResolveLocale(nil, r)
	}
	user.HasSavedPreference = false
	user.Theme = nil
	user.HasSavedTheme = false
}

func propertyIDFromClaims(c *gin.Context) (uuid.UUID, bool) {
	if pid, hasScope := requestscope.PropertyIDFromContext(c.Request.Context()); hasScope && pid != uuid.Nil {
		return pid, true
	}
	claims, ok := auth.ClaimsFromContext(c)
	if !ok || claims.PropertyID == nil {
		apierr.RespondClientErr(c, http.StatusForbidden, "no property scope", apierr.CodeAuthNoPropertyScope)
		return uuid.Nil, false
	}
	c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), *claims.PropertyID))
	return *claims.PropertyID, true
}

func userIDFromClaims(c *gin.Context) (uuid.UUID, bool) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.RespondClientErr(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return uuid.Nil, false
	}
	return claims.UserID, true
}
