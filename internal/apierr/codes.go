package apierr

import "github.com/gin-gonic/gin"

// Code represents a machine-readable, domain-qualified error identifier.
type Code string

const (
	// Auth
	CodeAuthMissingToken          Code = "auth.missingToken" // #nosec G101
	CodeAuthInvalidToken          Code = "auth.invalidToken" // #nosec G101
	CodeAuthAccessRevoked         Code = "auth.accessRevoked"
	CodeAuthProfileIncomplete     Code = "auth.profileIncomplete"
	CodeAuthForbidden             Code = "auth.forbidden"
	CodeAuthCapabilityDenied      Code = "auth.capabilityDenied"
	CodeAuthAlreadyActivated      Code = "auth.alreadyActivated"
	CodeAuthInvalidOtp            Code = "auth.invalidOtp"
	CodeAuthOtpExpired            Code = "auth.otpExpired"
	CodeAuthOtpLocked             Code = "auth.otpLocked"
	CodeAuthRateLimited           Code = "auth.rateLimited"
	CodeAuthNoAccount             Code = "auth.noAccount"
	CodeAuthInvalidInvite         Code = "auth.invalidInvite"
	CodeAuthFirebaseNotConfigured Code = "auth.firebaseNotConfigured"
	CodeAuthEmailNotVerified      Code = "auth.emailNotVerified"
	CodeAuthInvalidFirebaseToken  Code = "auth.invalidFirebaseToken" // #nosec G101
	CodeAuthUnauthorized          Code = "auth.unauthorized"
	CodeAuthNoPropertyScope       Code = "auth.noPropertyScope"
	CodeAuthNoDeliveryChannel     Code = "auth.noDeliveryChannel"
	CodeAuthEndpointDisabled      Code = "auth.endpointDisabled"
	CodeAuthIdentityMergeRequired Code = "auth.identityMergeRequired"
	CodeAuthIdentityAlreadyLinked Code = "auth.identityAlreadyLinked"
	CodeAuthMFARequired           Code = "auth.mfaRequired"
	CodeAuthMFAInvalid            Code = "auth.mfaInvalid"
	CodeAuthMFALocked             Code = "auth.mfaLocked"
	CodeAuthMFAAlreadyEnrolled    Code = "auth.mfaAlreadyEnrolled"

	// Join
	CodeJoinInvalidInvite         Code = "join.invalidInvite"
	CodeJoinNoPendingRequest      Code = "join.noPendingRequest"
	CodeJoinNotFound              Code = "join.notFound"
	CodeJoinAlreadyOnboarded      Code = "join.alreadyOnboarded"
	CodeJoinAlreadyActive         Code = "join.alreadyActive"
	CodeJoinNameRequired          Code = "join.nameRequired"
	CodeJoinConsentRequired       Code = "join.consentRequired"
	CodeJoinPhotoRequired         Code = "join.photoRequired"
	CodeJoinProfileIncomplete     Code = "join.profileIncomplete"
	CodeJoinRequestNotPending     Code = "join.requestNotPending"
	CodeJoinNotAwaitingAssignment Code = "join.notAwaitingAssignment"

	CodeSlotRoomFull                Code = "slot.roomFull"
	CodeOnboardingRoomMasterMissing Code = "onboarding.roomMasterMissing"
	CodeOnboardingSettingsInvalid   Code = "onboarding.settingsInvalid"
	CodeSlotInviteNotOpen           Code = "slot.inviteNotOpen"
	CodeWaitlistDisabled            Code = "waitlist.disabled"
	CodeWaitlistRoomOpen            Code = "waitlist.roomOpen"
	CodeWaitlistDuplicate           Code = "waitlist.duplicate"
	CodeSlotBoundPhone              Code = "slot.boundPhoneMismatch"

	// Payment
	CodePaymentDuplicateTxn          Code = "payment.duplicateTxn"
	CodePaymentCashPartialNotAllowed Code = "payment.cashPartialNotAllowed"
	CodePaymentDueNotOpen            Code = "payment.dueNotOpen"
	CodePaymentNoDepositDue          Code = "payment.noDepositDue"
	CodePaymentEmptyTxnId            Code = "payment.emptyTxnId"
	CodePaymentAmbiguousMatch        Code = "payment.ambiguousMatch"
	CodePaymentNoMatch               Code = "payment.noMatch"
	CodePaymentInvalidAmount         Code = "payment.invalidAmount"
	CodePaymentRefundShortfall       Code = "payment.refundShortfall"
	CodePaymentRefundExceedsBalance  Code = "payment.refundExceedsBalance"
	CodePaymentRefundInFlight        Code = "payment.refundInFlight"
	CodePaymentRefundNotEligible     Code = "payment.refundNotEligible"
	CodePaymentCheckoutPending       Code = "payment.checkoutPending"
	CodePaymentCheckoutExpired       Code = "payment.checkoutExpired"

	// Bulk Mark-Paid (ADR-038)
	CodePaymentBulkInvalidRequest        Code = "payment.bulkInvalidRequest"
	CodePaymentBulkInvalidDueCount       Code = "payment.bulkInvalidDueCount"
	CodePaymentBulkInvalidDueID          Code = "payment.bulkInvalidDueID"
	CodePaymentBulkDuplicateDue          Code = "payment.bulkDuplicateDue"
	CodePaymentBulkInvalidDueSelection   Code = "payment.bulkInvalidDueSelection"
	CodePaymentBulkBatchNotFound         Code = "payment.bulkBatchNotFound"
	CodePaymentBulkStalePreview          Code = "payment.bulkStalePreview"
	CodePaymentBulkGatewayIntentInFlight Code = "payment.bulkGatewayIntentInFlight"
	CodePaymentBulkIdempotencyConflict   Code = "payment.bulkIdempotencyConflict"
	CodePaymentBulkBatchAlreadyConfirmed Code = "payment.bulkBatchAlreadyConfirmed"
	CodePaymentBulkPreviewExpired        Code = "payment.bulkPreviewExpired"

	// Finance
	CodeFinanceDuplicateRequest    Code = "finance.duplicateRequest"
	CodeFinanceIdempotencyRequired Code = "finance.idempotencyRequired"
	CodeFinanceInvalidAmount       Code = "finance.invalidAmount"
	CodeFinanceInvalidKind         Code = "finance.invalidKind"
	CodeFinanceOverpay             Code = "finance.overpay"
	CodeFinanceExpenseNotPayable   Code = "finance.expenseNotPayable"
	CodeFinancePolicyExceeded      Code = "finance.policyExceeded"
	CodeFinanceApprovalRequired    Code = "finance.approvalRequired"
	CodeFinancePeriodNotCloseable  Code = "finance.periodNotCloseable"
	CodeFinancePeriodNotReopenable Code = "finance.periodNotReopenable"
	CodeFinancePeriodClosed        Code = "finance.periodClosed"
	CodeFinanceNotFound            Code = "finance.notFound"
	CodeFinanceForbidden           Code = "finance.forbidden"
	CodeFinanceDisabled            Code = "finance.disabled"
	CodeFinanceExpenseNotVoidable  Code = "finance.expenseNotVoidable"
	CodeFinanceExpenseStateChanged Code = "finance.expenseStateChanged"
	CodeFinanceReasonRequired      Code = "finance.reasonRequired"
	CodeFinanceDateOutOfRange      Code = "finance.dateOutOfRange"
	CodeFinanceInvalidSettings     Code = "finance.invalidSettings"

	// Refund
	CodeRefundReasonLength                   Code = "payment.refundReasonLength"
	CodeRefundReasonCharacters               Code = "payment.refundReasonCharacters"
	CodeRefundManagerLimitExceeded           Code = "payment.refundManagerLimitExceeded"
	CodeRefundMakerCannotApprove             Code = "payment.refundMakerCannotApprove"
	CodeRefundDuplicateApprover              Code = "payment.refundDuplicateApprover"
	CodeRefundStaleApproval                  Code = "payment.refundStaleApproval"
	CodeRefundDualControlRequired            Code = "payment.refundDualControlRequired"
	CodePaymentRefundCancellationUnsupported Code = "payment.refundCancellationUnsupported"
	CodeBankAccountInvalid                   Code = "payment.bankAccountInvalid"
	CodeBankNameMismatch                     Code = "payment.bankNameMismatch"
	CodeBankVerifierUnavailable              Code = "payment.bankVerifierUnavailable"

	// Request & Bind
	CodeRequestInvalidBody     Code = "request.invalidBody"
	CodeRequestInvalidId       Code = "request.invalidId"
	CodeRequestNotFound        Code = "request.notFound"
	CodeRequestDueDayInvalid   Code = "request.dueDayInvalid"
	CodeRequestImageTooLarge   Code = "request.imageTooLarge"
	CodeRequestImageReadFailed Code = "request.imageReadFailed"

	// Preferences
	CodePreferencesLocaleRequired Code = "preferences.localeRequired"
	CodePreferencesInvalidLocale  Code = "preferences.invalidLocale"
	CodePreferencesInvalidTheme   Code = "preferences.invalidTheme"
	CodePreferencesNoFields       Code = "preferences.noFields"

	// Push
	CodePushEndpointInvalid  Code = "push.endpointInvalid"
	CodePushEndpointConflict Code = "push.endpointConflict"
)

// AllCodes is the canonical slice of every error code.
var AllCodes = []Code{
	CodeAuthMissingToken,
	CodeAuthInvalidToken,
	CodeAuthAccessRevoked,
	CodeAuthProfileIncomplete,
	CodeAuthForbidden,
	CodeAuthCapabilityDenied,
	CodeAuthAlreadyActivated,
	CodeAuthInvalidOtp,
	CodeAuthOtpExpired,
	CodeAuthOtpLocked,
	CodeAuthRateLimited,
	CodeAuthNoAccount,
	CodeAuthInvalidInvite,
	CodeAuthFirebaseNotConfigured,
	CodeAuthEmailNotVerified,
	CodeAuthInvalidFirebaseToken,
	CodeAuthUnauthorized,
	CodeAuthNoPropertyScope,
	CodeAuthNoDeliveryChannel,
	CodeAuthEndpointDisabled,
	CodeAuthIdentityMergeRequired,
	CodeAuthIdentityAlreadyLinked,
	CodeAuthMFARequired,
	CodeAuthMFAInvalid,
	CodeAuthMFALocked,
	CodeAuthMFAAlreadyEnrolled,

	CodeJoinInvalidInvite,
	CodeJoinNoPendingRequest,
	CodeJoinNotFound,
	CodeJoinAlreadyOnboarded,
	CodeJoinAlreadyActive,
	CodeJoinNameRequired,
	CodeJoinConsentRequired,
	CodeJoinPhotoRequired,
	CodeJoinProfileIncomplete,
	CodeJoinRequestNotPending,
	CodeJoinNotAwaitingAssignment,

	CodeSlotRoomFull,
	CodeOnboardingRoomMasterMissing,
	CodeOnboardingSettingsInvalid,
	CodeSlotInviteNotOpen,
	CodeWaitlistDisabled,
	CodeWaitlistRoomOpen,
	CodeWaitlistDuplicate,
	CodeSlotBoundPhone,

	CodePaymentDuplicateTxn,
	CodePaymentCashPartialNotAllowed,
	CodePaymentDueNotOpen,
	CodePaymentNoDepositDue,
	CodePaymentEmptyTxnId,
	CodePaymentAmbiguousMatch,
	CodePaymentNoMatch,
	CodePaymentInvalidAmount,
	CodePaymentRefundShortfall,
	CodePaymentRefundExceedsBalance,
	CodePaymentRefundInFlight,
	CodePaymentRefundNotEligible,
	CodePaymentCheckoutPending,
	CodePaymentCheckoutExpired,
	CodePaymentBulkInvalidRequest,
	CodePaymentBulkInvalidDueCount,
	CodePaymentBulkInvalidDueID,
	CodePaymentBulkDuplicateDue,
	CodePaymentBulkInvalidDueSelection,
	CodePaymentBulkBatchNotFound,
	CodePaymentBulkStalePreview,
	CodePaymentBulkGatewayIntentInFlight,
	CodePaymentBulkIdempotencyConflict,
	CodePaymentBulkBatchAlreadyConfirmed,
	CodePaymentBulkPreviewExpired,

	CodeFinanceDuplicateRequest,
	CodeFinanceIdempotencyRequired,
	CodeFinanceInvalidAmount,
	CodeFinanceInvalidKind,
	CodeFinanceOverpay,
	CodeFinanceExpenseNotPayable,
	CodeFinancePolicyExceeded,
	CodeFinanceApprovalRequired,
	CodeFinancePeriodNotCloseable,
	CodeFinancePeriodNotReopenable,
	CodeFinancePeriodClosed,
	CodeFinanceNotFound,
	CodeFinanceForbidden,
	CodeFinanceDisabled,
	CodeFinanceExpenseNotVoidable,
	CodeFinanceExpenseStateChanged,
	CodeFinanceReasonRequired,
	CodeFinanceDateOutOfRange,
	CodeFinanceInvalidSettings,

	CodeRequestInvalidBody,
	CodeRequestInvalidId,
	CodeRequestNotFound,
	CodeRequestDueDayInvalid,
	CodeRequestImageTooLarge,
	CodeRequestImageReadFailed,

	CodePreferencesLocaleRequired,
	CodePreferencesInvalidLocale,
	CodePreferencesInvalidTheme,
	CodePreferencesNoFields,

	CodePushEndpointInvalid,
	CodePushEndpointConflict,

	CodeRefundReasonLength,
	CodeRefundReasonCharacters,
	CodeRefundManagerLimitExceeded,
	CodeRefundMakerCannotApprove,
	CodeRefundDuplicateApprover,
	CodeRefundStaleApproval,
	CodeRefundDualControlRequired,
	CodePaymentRefundCancellationUnsupported,
	CodeBankAccountInvalid,
	CodeBankNameMismatch,
	CodeBankVerifierUnavailable,
}

// ErrorEnvelope is the standard JSON envelope emitted for client-facing errors.
type ErrorEnvelope struct {
	Error string `json:"error"`
	Code  Code   `json:"code,omitempty"`
}

// Abort aborts the Gin context with the given status and writes an ErrorEnvelope.
func Abort(c *gin.Context, status int, msg string, code Code) {
	c.AbortWithStatusJSON(status, ErrorEnvelope{
		Error: msg,
		Code:  code,
	})
}

// RespondBindErr responds with HTTP 400 Bad Request and an ErrorEnvelope.
func RespondBindErr(c *gin.Context, msg string, code Code) {
	c.JSON(400, ErrorEnvelope{
		Error: msg,
		Code:  code,
	})
}

// RespondClientErr responds with the specified status and an ErrorEnvelope.
func RespondClientErr(c *gin.Context, status int, msg string, code Code) {
	c.JSON(status, ErrorEnvelope{
		Error: msg,
		Code:  code,
	})
}
