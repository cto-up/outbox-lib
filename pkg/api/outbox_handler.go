package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/cto-up/core-lib/api/helpers"
	"github.com/cto-up/core-lib/pkg/shared/auth"
	api "github.com/cto-up/outbox-lib/api/openapi"
	"github.com/cto-up/outbox-lib/pkg/db"
	"github.com/cto-up/outbox-lib/pkg/db/repository"
	"github.com/cto-up/outbox-lib/pkg/service"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oapi-codegen/runtime/types"
)

// RetryTrigger is an optional callback fired after a message has been reset
// for retry. The dispatcher (in the host app) supplies this so a manual
// "retry now" actually delivers immediately instead of waiting for the next
// poll tick. Implementations must be safe to invoke from a goroutine.
type RetryTrigger func(ctx context.Context)

type OutboxHandler struct {
	store   *db.Store
	onRetry RetryTrigger
}

func NewOutboxHandler(store *db.Store, onRetry RetryTrigger) *OutboxHandler {
	return &OutboxHandler{store: store, onRetry: onRetry}
}

func RegisterHandler(store *db.Store, options api.GinServerOptions, router *gin.Engine, onRetry RetryTrigger) {
	h := NewOutboxHandler(store, onRetry)
	api.RegisterHandlersWithOptions(router, h, options)
}

// ListOutboxMessages implements api.ServerInterface.
// SUPER_ADMIN sees all tenants; ADMIN sees only their own.
func (h *OutboxHandler) ListOutboxMessages(c *gin.Context, params api.ListOutboxMessagesParams) {

	tenantFilter := tenantScope(c)
	if !tenantFilter.Valid && params.TenantId != nil && *params.TenantId != "" {
		tenantFilter = pgtype.Text{String: *params.TenantId, Valid: true}
	}

	statusFilter := pgtype.Text{}
	if params.Status != nil {
		statusFilter = pgtype.Text{String: string(*params.Status), Valid: true}
	}

	eventTypeFilter := pgtype.Text{}
	if params.EventType != nil && *params.EventType != "" {
		eventTypeFilter = pgtype.Text{String: *params.EventType, Valid: true}
	}

	page := 1
	if params.Page != nil && *params.Page > 0 {
		page = *params.Page
	}
	pageSize := 50
	if params.PageSize != nil && *params.PageSize > 0 {
		pageSize = min(*params.PageSize, maxPageSize)
	}
	page = min(page, math.MaxInt32/pageSize)
	offset := (page - 1) * pageSize

	rows, err := h.store.ListOutboxMessages(c, repository.ListOutboxMessagesParams{
		TenantID:  tenantFilter,
		Status:    statusFilter,
		EventType: eventTypeFilter,
		Limit:     int32(pageSize),
		Offset:    int32(offset),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, helpers.ErrorResponse(err))
		return
	}

	result := make([]api.OutboxMessage, len(rows))
	for i, row := range rows {
		result[i] = mapToDTO(row)
	}
	c.JSON(http.StatusOK, result)
}

// RetryOutboxMessage implements api.ServerInterface.
func (h *OutboxHandler) RetryOutboxMessage(c *gin.Context, id types.UUID) {
	row, err := h.store.ResetOutboxMessage(c, repository.ResetOutboxMessageParams{
		ID: id, TenantID: tenantScope(c), More: service.AttemptsPerRetry, Limit: service.MaxAttempts,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			scope := tenantScope(c)
			if msg, gerr := h.store.GetOutboxMessageByID(c, id); gerr == nil && (!scope.Valid || scope == msg.TenantID) {
				c.JSON(http.StatusConflict, gin.H{"code": "too_many_attempts", "message": fmt.Sprintf(
					"this message had %d attempts; the limit is %d, retries included. It was not sent again.", msg.Attempts, service.MaxAttempts)})
				return
			}
			c.JSON(http.StatusNotFound, helpers.ErrorResponse(errNotFound))
			return
		}
		c.JSON(http.StatusInternalServerError, helpers.ErrorResponse(err))
		return
	}

	// Kick the dispatcher so the message goes out immediately rather than
	// waiting for the next poll tick. Detached from the request context so
	// it survives after the HTTP response is sent.
	if h.onRetry != nil {
		go h.onRetry(context.Background())
	}

	c.JSON(http.StatusOK, mapToDTO(row))
}

// DeleteOutboxMessage implements api.ServerInterface.
func (h *OutboxHandler) DeleteOutboxMessage(c *gin.Context, id types.UUID) {
	n, err := h.store.DeleteOutboxMessage(c, repository.DeleteOutboxMessageParams{ID: id, TenantID: tenantScope(c)})
	if err != nil {
		c.JSON(http.StatusInternalServerError, helpers.ErrorResponse(err))
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, helpers.ErrorResponse(errNotFound))
		return
	}
	c.Status(http.StatusNoContent)
}

// ── helpers ───────────────────────────────────────────────────────────────────

const maxPageSize = 100

var errNotFound = errors.New("outbox message not found")

// tenantScope is the tenant a caller is confined to; not valid (no filter) for
// a SUPER_ADMIN, who reaches every message, those without a tenant included.
func tenantScope(c *gin.Context) pgtype.Text {
	if auth.IsSuperAdmin(c) {
		return pgtype.Text{}
	}
	return pgtype.Text{String: c.GetString(auth.AUTH_TENANT_ID_KEY), Valid: true}
}

func mapToDTO(row repository.OutbOutboxMessage) api.OutboxMessage {
	dto := api.OutboxMessage{
		Id:          row.ID,
		EventType:   row.EventType,
		TargetUrl:   row.TargetUrl,
		Status:      api.OutboxMessageStatus(row.Status),
		Attempts:    int(row.Attempts),
		MaxAttempts: int(row.MaxAttempts),
		NextRetryAt: row.NextRetryAt,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
	if row.LastError.Valid {
		dto.LastError = &row.LastError.String
	}
	if row.SentAt.Valid {
		t := row.SentAt.Time
		dto.SentAt = &t
	}
	if row.TenantID.Valid {
		dto.TenantId = &row.TenantID.String
	}
	if row.CreatedBy.Valid {
		dto.CreatedBy = &row.CreatedBy.String
	}
	return dto
}
