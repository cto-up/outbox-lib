package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"

	"github.com/cto-up/core-lib/pkg/shared/inputlimit"
	"github.com/cto-up/outbox-lib/pkg/db"
	"github.com/cto-up/outbox-lib/pkg/db/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Limits of a message. Texts are counted in characters, the payload in bytes.
const (
	defaultMaxAttempts = 5
	// AttemptsPerRetry is how many more a manual retry gives.
	AttemptsPerRetry = defaultMaxAttempts
	// MaxAttempts counts every attempt to send a message, manual retries included.
	MaxAttempts  = 20
	maxEventType = 128
	maxTargetURL = 2_000
	maxPayload   = 256 * 1024
	maxTenantID  = 64
	maxCreatedBy = 128
)

// Message is the caller-facing type for enqueuing an outbound HTTP call.
// Payload accepts any JSON-serialisable value; it is marshalled internally.
type Message struct {
	// EventType is a free-form label identifying what this call represents,
	// e.g. "trainer_session_feedback". Used for filtering in the admin UI.
	EventType string

	// TargetURL is the HTTP endpoint that will receive a POST with the payload.
	// It is persisted at enqueue time so retries are independent of config changes.
	// https:// on a public host, or an address registered with AllowTargets.
	TargetURL string

	// Payload is any JSON-serialisable value, 256 KB at most. It will be stored as jsonb.
	Payload any

	// TenantID is optional — used for filtering in the admin UI.
	TenantID string

	// CreatedBy is the user ID that triggered the outbound call (optional).
	CreatedBy string

	// MaxAttempts overrides the default of 5. Zero means use the default;
	// at most 20.
	MaxAttempts int
}

// Service provides the Enqueue / EnqueueTx surface for any module that needs
// reliable outbound HTTP delivery.
type Service struct {
	store   *db.Store
	targets *targets
}

func NewService(store *db.Store, opts ...Option) *Service {
	return &Service{store: store, targets: newTargets(opts)}
}

// Enqueue persists a new outbox message outside any caller transaction.
// The message will be delivered asynchronously by the background dispatcher.
func (s *Service) Enqueue(ctx context.Context, msg Message) error {
	payload, err := marshalPayload(msg.Payload)
	if err != nil {
		return fmt.Errorf("outbox.Enqueue: marshal payload: %w", err)
	}
	if err := s.check(msg, payload); err != nil {
		return fmt.Errorf("outbox.Enqueue: %w", err)
	}
	_, err = s.store.CreateOutboxMessage(ctx, buildParams(msg, payload))
	return err
}

// EnqueueTx persists a new outbox message inside an existing pgx.Tx.
// Use this for atomic "write your data + enqueue the webhook in one transaction".
func (s *Service) EnqueueTx(ctx context.Context, tx pgx.Tx, msg Message) error {
	payload, err := marshalPayload(msg.Payload)
	if err != nil {
		return fmt.Errorf("outbox.EnqueueTx: marshal payload: %w", err)
	}
	if err := s.check(msg, payload); err != nil {
		return fmt.Errorf("outbox.EnqueueTx: %w", err)
	}
	qtx := s.store.Queries.WithTx(tx)
	_, err = qtx.CreateOutboxMessage(ctx, buildParams(msg, payload))
	return err
}

// ── helpers ───────────────────────────────────────────────────────────────────

// escapedNUL is a \u0000 that jsonb refuses; after an odd number of
// backslashes it is the text "\u0000" instead.
var escapedNUL = regexp.MustCompile(`(?:^|[^\\])(?:\\\\)*\\u0000`)

// check refuses a message before the insert, which would fail the caller's
// whole transaction.
func (s *Service) check(msg Message, payload []byte) error {
	for _, t := range []struct {
		field, text string
		limit       int
	}{
		{"event_type", msg.EventType, maxEventType},
		{"target_url", msg.TargetURL, maxTargetURL},
		{"tenant_id", msg.TenantID, maxTenantID},
		{"created_by", msg.CreatedBy, maxCreatedBy},
	} {
		if err := inputlimit.Text(t.field, t.text, t.limit); err != nil {
			return err
		}
	}
	if err := inputlimit.NoHidden(msg.EventType, msg.TargetURL, msg.TenantID, msg.CreatedBy); err != nil {
		return err
	}
	if msg.MaxAttempts > MaxAttempts {
		return fmt.Errorf("max_attempts is %d; the limit is %d. Nothing was saved", msg.MaxAttempts, MaxAttempts)
	}
	if len(payload) > maxPayload {
		return fmt.Errorf("payload is %s bytes; the limit is %s. Nothing was saved. Send an id the receiver can read it with",
			inputlimit.Thousands(len(payload)), inputlimit.Thousands(maxPayload))
	}
	if !json.Valid(payload) {
		return inputlimit.InvalidFormatError{Field: "payload", Rule: "must be JSON"}
	}
	if escapedNUL.Match(payload) {
		return inputlimit.ErrInvalidText
	}
	u, err := url.Parse(msg.TargetURL)
	if err != nil {
		return inputlimit.InvalidFormatError{Field: "target_url", Rule: "must be a valid address"}
	}
	return s.targets.check(u)
}

func marshalPayload(v any) ([]byte, error) {
	if v == nil {
		return []byte("{}"), nil
	}
	switch p := v.(type) {
	case []byte:
		return p, nil
	case json.RawMessage:
		return p, nil
	default:
		return json.Marshal(v)
	}
}

func buildParams(msg Message, payload []byte) repository.CreateOutboxMessageParams {
	max := int32(msg.MaxAttempts)
	if max <= 0 {
		max = defaultMaxAttempts
	}
	return repository.CreateOutboxMessageParams{
		EventType:   msg.EventType,
		TargetUrl:   msg.TargetURL,
		Payload:     payload,
		MaxAttempts: max,
		TenantID:    pgtype.Text{String: msg.TenantID, Valid: msg.TenantID != ""},
		CreatedBy:   pgtype.Text{String: msg.CreatedBy, Valid: msg.CreatedBy != ""},
	}
}
