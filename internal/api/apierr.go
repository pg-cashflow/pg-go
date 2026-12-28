package api

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// ClientError is the only error type whose message is ever written to an HTTP
// response body. All handler error paths must go through respondErr — raw
// err.Error() must never reach a gin.H{"error": ...} response directly.
//
// See ADR-2, Batch 2: "typed-error matching, not status-code cutoff".
type ClientError struct {
	HTTPStatus int
	Message    string
	Code       apierr.Code
}

// checkoutClientErr maps only known, user-safe checkout state conflicts to a
// stable API contract. All other errors remain internal and are logged by
// respondErr without exposing provider or database details.
func checkoutClientErr(err error) error {
	switch {
	case errors.Is(err, postgres.ErrPaymentIntentQuarantinePending), errors.Is(err, collector.ErrCashfreeOrderPending):
		return clientErrWithCode(http.StatusConflict, "A previous payment attempt is being checked. Please try again shortly.", apierr.CodePaymentCheckoutPending)
	case errors.Is(err, collector.ErrCashfreeOrderExpired):
		return clientErrWithCode(http.StatusConflict, "The previous payment session has ended. Retry to start a new payment.", apierr.CodePaymentCheckoutExpired)
	case errors.Is(err, collector.ErrAmountBelowMinimum):
		return clientErr(http.StatusUnprocessableEntity, "Amount must be at least ₹1 (100 paise) for online payment.")
	case errors.Is(err, collector.ErrInvalidCustomerPhone):
		return clientErr(http.StatusUnprocessableEntity, "A valid phone number is required for online payment.")
	default:
		return err
	}
}

func (e *ClientError) Error() string { return e.Message }

// clientErr constructs a ClientError for explicit 4xx business-logic responses.
// Use this whenever a service call fails with a known, user-safe message.
func clientErr(status int, msg string) *ClientError {
	return &ClientError{HTTPStatus: status, Message: msg}
}

// clientErrWithCode constructs a ClientError with an additive machine-readable error code.
func clientErrWithCode(status int, msg string, code apierr.Code) *ClientError {
	return &ClientError{HTTPStatus: status, Message: msg, Code: code}
}

// respondErr is the single function all handlers must use to write error
// responses. It guarantees:
//   - Only explicitly-typed ClientErrors reach the client response body.
//   - Everything else produces {"error": "internal error"} with a server-side log.
//   - Raw err.Error() from DB drivers, pgx, or internal services never leaks.
func typedClientErr(status int, err error, known ...error) error {
	for _, k := range known {
		if errors.Is(err, k) {
			return clientErr(status, err.Error())
		}
	}
	return err
}

func paymentClientErr(err error) error {
	switch {
	case errors.Is(err, payment.ErrDuplicateTxn):
		return clientErrWithCode(http.StatusConflict, err.Error(), apierr.CodePaymentDuplicateTxn)
	case errors.Is(err, payment.ErrCashPartialNotAllowed):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentCashPartialNotAllowed)
	case errors.Is(err, payment.ErrDueNotOpen):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentDueNotOpen)
	case errors.Is(err, payment.ErrNoDepositDue):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentNoDepositDue)
	case errors.Is(err, payment.ErrEmptyTxnID):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentEmptyTxnId)
	case errors.Is(err, payment.ErrAmbiguous):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentAmbiguousMatch)
	case errors.Is(err, payment.ErrNoMatch):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentNoMatch)
	case errors.Is(err, payment.ErrInvalidAmount), errors.Is(err, postgres.ErrInvalidRefundAmount):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentInvalidAmount)
	case errors.Is(err, postgres.ErrDepositAlreadySettled):
		return clientErrWithCode(http.StatusConflict, err.Error(), apierr.CodePaymentDuplicateTxn)
	case errors.Is(err, postgres.ErrDueNotPaidDeposit):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodePaymentDueNotOpen)
	case errors.Is(err, payment.ErrPropertyMismatch):
		return clientErr(http.StatusNotFound, "payment not found for property")
	case errors.Is(err, payment.ErrPaymentAlreadyCorrected), errors.Is(err, payment.ErrPaymentHasRefunds):
		return clientErr(http.StatusConflict, err.Error())
	case errors.Is(err, payment.ErrCorrectionIneligible):
		return clientErr(http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrInsufficientCredit):
		return clientErr(http.StatusConflict, "insufficient tenant credit balance to apply adjustment")
	case errors.Is(err, domain.ErrTenantNotFound):
		return clientErr(http.StatusNotFound, "tenant not found")
	default:
		return err
	}
}

func financeClientErr(err error) error {
	switch {
	case errors.Is(err, finance.ErrDuplicateIdempotency):
		return clientErrWithCode(http.StatusConflict, "duplicate request", apierr.CodeFinanceDuplicateRequest)
	case errors.Is(err, finance.ErrIdempotencyRequired):
		return clientErrWithCode(http.StatusBadRequest, "Idempotency-Key required", apierr.CodeFinanceIdempotencyRequired)
	case errors.Is(err, finance.ErrInvalidAmount):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceInvalidAmount)
	case errors.Is(err, finance.ErrInvalidKind):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceInvalidKind)
	case errors.Is(err, finance.ErrOverpay):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceOverpay)
	case errors.Is(err, finance.ErrExpenseNotPayable):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceExpenseNotPayable)
	case errors.Is(err, finance.ErrPolicyExceeded):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinancePolicyExceeded)
	case errors.Is(err, finance.ErrApprovalRequired):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceApprovalRequired)
	case errors.Is(err, finance.ErrPeriodNotCloseable):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinancePeriodNotCloseable)
	case errors.Is(err, finance.ErrPeriodNotReopenable):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinancePeriodNotReopenable)
	case errors.Is(err, finance.ErrPeriodClosed):
		slog.Warn("closed period posting refused", "err", err)
		return clientErrWithCode(http.StatusConflict, "accounting period is closed", apierr.CodeFinancePeriodClosed)
	case errors.Is(err, finance.ErrNotFound):
		return clientErrWithCode(http.StatusNotFound, "not found", apierr.CodeFinanceNotFound)
	case errors.Is(err, finance.ErrForbidden), errors.Is(err, postgres.ErrCapabilityDenied), errors.Is(err, postgres.ErrManagerInactive):
		return clientErrWithCode(http.StatusForbidden, "forbidden", apierr.CodeFinanceForbidden)
	case errors.Is(err, finance.ErrExpenseNotVoidable):
		return clientErrWithCode(http.StatusConflict, err.Error(), apierr.CodeFinanceExpenseNotVoidable)
	case errors.Is(err, finance.ErrExpenseStateChanged):
		return clientErrWithCode(http.StatusConflict, err.Error(), apierr.CodeFinanceExpenseStateChanged)
	case errors.Is(err, finance.ErrReasonRequired):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceReasonRequired)
	case errors.Is(err, finance.ErrDateOutOfRange):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceDateOutOfRange)
	case errors.Is(err, finance.ErrInvalidSettings):
		return clientErrWithCode(http.StatusBadRequest, err.Error(), apierr.CodeFinanceInvalidSettings)
	case errors.Is(err, finance.ErrDisabled):
		return clientErrWithCode(http.StatusServiceUnavailable, "finance disabled", apierr.CodeFinanceDisabled)
	default:
		return err
	}
}

func respondErr(c *gin.Context, err error) {
	var ce *ClientError
	if errors.As(err, &ce) {
		apierr.RespondClientErr(c, ce.HTTPStatus, ce.Message, ce.Code)
		return
	}
	slog.Error("unhandled internal error", "request_id", RequestIDFromContext(c.Request.Context()), "path", c.FullPath(), "method", c.Request.Method, "err", err)
	c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "internal error"})
}

// isInternalInfraError detects database, network, and context errors that must
// never be exposed verbatim in 4xx client responses.
func isInternalInfraError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, pgx.ErrTxClosed) ||
		errors.Is(err, pgx.ErrTxCommitRollback) ||
		errors.Is(err, pgx.ErrNoRows) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE") ||
		strings.Contains(msg, "failed to connect") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "closed pool") ||
		strings.Contains(msg, "failed to acquire") ||
		strings.Contains(msg, "marshal ") ||
		strings.Contains(msg, "enqueue ") ||
		strings.Contains(msg, "update departure")
}

// gamificationClientErr wraps a user-facing gamification constraint error as a
// ClientError while allowing database/infrastructure errors to flow through
// respondErr as HTTP 500 without leaking internal details.
func gamificationClientErr(status int, err error) error {
	if isInternalInfraError(err) {
		return err
	}
	return &ClientError{HTTPStatus: status, Message: err.Error()}
}

// ParseUUIDParam parses a named Gin URL parameter as a UUID.
// On failure it responds 400 with code request.invalidId and returns uuid.Nil, false.
// The caller must return immediately when ok is false.
func ParseUUIDParam(c *gin.Context, param string) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(param))
	if err != nil {
		apierr.RespondClientErr(c, http.StatusBadRequest, "invalid id", apierr.CodeRequestInvalidId)
		return uuid.UUID{}, false
	}
	return id, true
}
