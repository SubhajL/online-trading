package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

const (
	SingleOrderStatePrepared     = "PREPARED"
	SingleOrderStateSubmitting   = "SUBMITTING"
	SingleOrderStateAmbiguous    = "AMBIGUOUS"
	SingleOrderStateAcknowledged = "ACKNOWLEDGED"
	SingleOrderStateCompleted    = "COMPLETED"
	SingleOrderStateRejected     = "REJECTED"
)

type SingleOrderReservation struct {
	ReservationID   uuid.UUID
	Venue           string
	ClientOrderID   string
	RequestHash     string
	RequestPayload  json.RawMessage
	Symbol          string
	Side            string
	OrderType       string
	RoundedQuantity decimal.Decimal
	ReferencePrice  decimal.Decimal
	DecisionID      *uuid.UUID
	State           string
	ExchangeOrderID *int64
	ObservedAt      *time.Time
	ResponsePayload json.RawMessage
	LastError       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type SingleOrderRepo struct {
	pool *pgxpool.Pool
}

func NewSingleOrderRepo(pool *pgxpool.Pool) *SingleOrderRepo {
	return &SingleOrderRepo{pool: pool}
}

const singleOrderSelectCols = `
	reservation_id, venue, client_order_id, request_hash, request_payload::text,
	symbol, side, order_type, rounded_quantity, reference_price, decision_id,
	state, exchange_order_id, observed_at, response_payload::text, COALESCE(last_error, ''),
	created_at, updated_at`

func scanSingleOrderReservation(row pgx.Row) (*SingleOrderReservation, error) {
	var (
		rec             SingleOrderReservation
		reqPayloadText  string
		respPayloadText *string
	)
	if err := row.Scan(
		&rec.ReservationID,
		&rec.Venue,
		&rec.ClientOrderID,
		&rec.RequestHash,
		&reqPayloadText,
		&rec.Symbol,
		&rec.Side,
		&rec.OrderType,
		&rec.RoundedQuantity,
		&rec.ReferencePrice,
		&rec.DecisionID,
		&rec.State,
		&rec.ExchangeOrderID,
		&rec.ObservedAt,
		&respPayloadText,
		&rec.LastError,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	); err != nil {
		return nil, err
	}
	rec.RequestPayload = json.RawMessage(reqPayloadText)
	if respPayloadText != nil {
		rec.ResponsePayload = json.RawMessage(*respPayloadText)
	}
	return &rec, nil
}

// ClientOrderIDExistsInOrdersOrBrackets checks whether client_order_id is already
// owned by an existing orders row or bracket reservation/leg, preventing cross-path
// client_order_id collision and ledger overwrite. Fails closed on any schema/DB error.
func (r *SingleOrderRepo) ClientOrderIDExistsInOrdersOrBrackets(
	ctx context.Context,
	venue string,
	clientOrderID string,
) (bool, error) {
	if r == nil || r.pool == nil {
		return false, fmt.Errorf("single order repo pool is unavailable")
	}
	var exists bool
	if err := r.pool.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM orders WHERE venue = $1 AND client_order_id = $2)`,
		venue,
		clientOrderID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check orders client_order_id collision: %w", err)
	}
	if exists {
		return true, nil
	}

	if err := r.pool.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM bracket_legs WHERE client_order_id = $1)`,
		clientOrderID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check bracket_legs client_order_id collision: %w", err)
	}
	if exists {
		return true, nil
	}

	if err := r.pool.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM brackets WHERE entry_client_order_id = $1)`,
		clientOrderID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check brackets client_order_id collision: %w", err)
	}
	if exists {
		return true, nil
	}

	return false, nil
}

// DecisionExists checks whether a referenced trading_decisions row exists before
// exchange submission so FK fk_orders_trading_decision cannot fail post-fill.
// Fails closed on any schema/DB error.
func (r *SingleOrderRepo) DecisionExists(ctx context.Context, decisionID uuid.UUID) (bool, error) {
	if r == nil || r.pool == nil {
		return false, fmt.Errorf("single order repo pool is unavailable")
	}
	var exists bool
	err := r.pool.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM trading_decisions WHERE decision_id = $1)`,
		decisionID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check trading_decisions existence: %w", err)
	}
	return exists, nil
}

func (r *SingleOrderRepo) GetByClientOrderID(
	ctx context.Context,
	venue string,
	clientOrderID string,
) (*SingleOrderReservation, bool, error) {
	if r == nil || r.pool == nil {
		return nil, false, fmt.Errorf("single order repo pool is unavailable")
	}
	if venue == "" || clientOrderID == "" {
		return nil, false, fmt.Errorf("venue and client_order_id are required")
	}

	row := r.pool.QueryRow(
		ctx,
		`SELECT `+singleOrderSelectCols+`
		   FROM router_single_order_reservations
		  WHERE venue = $1 AND client_order_id = $2`,
		venue,
		clientOrderID,
	)
	rec, err := scanSingleOrderReservation(row)
	if err == pgx.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("select single order reservation: %w", err)
	}
	return rec, true, nil
}

// GetForUpdateTx locks the reservation row inside an active transaction to serialize
// concurrent completion attempts.
func (r *SingleOrderRepo) GetForUpdateTx(
	ctx context.Context,
	tx pgx.Tx,
	reservationID uuid.UUID,
) (*SingleOrderReservation, error) {
	if tx == nil {
		return nil, fmt.Errorf("tx is required")
	}
	row := tx.QueryRow(
		ctx,
		`SELECT `+singleOrderSelectCols+`
		   FROM router_single_order_reservations
		  WHERE reservation_id = $1
		  FOR UPDATE`,
		reservationID,
	)
	rec, err := scanSingleOrderReservation(row)
	if err != nil {
		return nil, fmt.Errorf("lock single order reservation %s: %w", reservationID, err)
	}
	return rec, nil
}

// Reserve atomically inserts a new single-order reservation or returns the existing row
// without mutating it.
func (r *SingleOrderRepo) Reserve(
	ctx context.Context,
	rec SingleOrderReservation,
) (*SingleOrderReservation, bool, error) {
	if r == nil || r.pool == nil {
		return nil, false, fmt.Errorf("single order repo pool is unavailable")
	}
	if rec.Venue == "" || rec.ClientOrderID == "" || rec.RequestHash == "" {
		return nil, false, fmt.Errorf("venue, client_order_id, and request_hash are required")
	}
	if rec.State == "" {
		rec.State = SingleOrderStatePrepared
	}
	if len(rec.RequestPayload) == 0 {
		rec.RequestPayload = json.RawMessage(`{}`)
	}

	reservationID := rec.ReservationID
	if reservationID == uuid.Nil {
		reservationID = uuid.New()
	}

	row := r.pool.QueryRow(
		ctx,
		`INSERT INTO router_single_order_reservations (
			reservation_id, venue, client_order_id, request_hash, request_payload,
			symbol, side, order_type, rounded_quantity, reference_price, decision_id,
			state, last_error
		) VALUES (
			$1, $2, $3, $4, $5::jsonb,
			$6, $7, $8, $9, $10, $11,
			$12, NULLIF($13, '')
		)
		ON CONFLICT (venue, client_order_id) DO NOTHING
		RETURNING `+singleOrderSelectCols,
		reservationID,
		rec.Venue,
		rec.ClientOrderID,
		rec.RequestHash,
		string(rec.RequestPayload),
		rec.Symbol,
		rec.Side,
		rec.OrderType,
		rec.RoundedQuantity,
		rec.ReferencePrice,
		rec.DecisionID,
		rec.State,
		rec.LastError,
	)

	insertedRec, err := scanSingleOrderReservation(row)
	if err == nil {
		return insertedRec, true, nil
	}
	if err != pgx.ErrNoRows {
		return nil, false, fmt.Errorf("reserve single order: %w", err)
	}

	existing, found, err := r.GetByClientOrderID(ctx, rec.Venue, rec.ClientOrderID)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, fmt.Errorf("reservation conflict without visible row for %s:%s", rec.Venue, rec.ClientOrderID)
	}
	return existing, false, nil
}

// ClaimSubmitting atomically transitions a reservation from PREPARED -> SUBMITTING
// and records the exchange-rounded quantity. At most one caller can ever win this CAS.
func (r *SingleOrderRepo) ClaimSubmitting(
	ctx context.Context,
	reservationID uuid.UUID,
	roundedQty decimal.Decimal,
) (bool, error) {
	if r == nil || r.pool == nil {
		return false, fmt.Errorf("single order repo pool is unavailable")
	}
	if reservationID == uuid.Nil {
		return false, fmt.Errorf("reservation_id is required")
	}
	if !roundedQty.IsPositive() {
		return false, fmt.Errorf("rounded_quantity must be positive")
	}

	tag, err := r.pool.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        rounded_quantity = $3,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state = $4`,
		reservationID,
		SingleOrderStateSubmitting,
		roundedQty,
		SingleOrderStatePrepared,
	)
	if err != nil {
		return false, fmt.Errorf("claim submitting single order: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (r *SingleOrderRepo) MarkAmbiguous(ctx context.Context, reservationID uuid.UUID, reason string) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("single order repo pool is unavailable")
	}
	if reservationID == uuid.Nil {
		return fmt.Errorf("reservation_id is required")
	}
	_, err := r.pool.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        last_error = $3,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state IN ($4, $5)`,
		reservationID,
		SingleOrderStateAmbiguous,
		reason,
		SingleOrderStateSubmitting,
		SingleOrderStateAmbiguous,
	)
	if err != nil {
		return fmt.Errorf("mark single order ambiguous: %w", err)
	}
	return nil
}

// MarkAcknowledged records the verified exchange order ID and transitions to ACKNOWLEDGED.
// Once recorded, exchange_order_id is immutable in SQL so a mismatched order cannot replace it.
func (r *SingleOrderRepo) MarkAcknowledged(
	ctx context.Context,
	reservationID uuid.UUID,
	exchangeOrderID int64,
	observedAt time.Time,
) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("single order repo pool is unavailable")
	}
	if reservationID == uuid.Nil {
		return fmt.Errorf("reservation_id is required")
	}
	if exchangeOrderID <= 0 {
		return fmt.Errorf("exchange_order_id must be positive")
	}
	tag, err := r.pool.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        exchange_order_id = $3,
		        observed_at = $4,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state IN ($5, $6, $7)
		    AND (exchange_order_id IS NULL OR exchange_order_id = $3)`,
		reservationID,
		SingleOrderStateAcknowledged,
		exchangeOrderID,
		observedAt.UTC(),
		SingleOrderStateSubmitting,
		SingleOrderStateAmbiguous,
		SingleOrderStateAcknowledged,
	)
	if err != nil {
		return fmt.Errorf("mark single order acknowledged: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("single order reservation %s cannot transition to ACKNOWLEDGED with exchange_order_id=%d", reservationID, exchangeOrderID)
	}
	return nil
}

// MarkCompletedTx permits strictly one transition into COMPLETED for a matching
// exchange_order_id.
func (r *SingleOrderRepo) MarkCompletedTx(
	ctx context.Context,
	tx pgx.Tx,
	reservationID uuid.UUID,
	exchangeOrderID int64,
	observedAt time.Time,
	responsePayload json.RawMessage,
) error {
	if tx == nil {
		return fmt.Errorf("tx is required")
	}
	if reservationID == uuid.Nil {
		return fmt.Errorf("reservation_id is required")
	}
	if exchangeOrderID <= 0 {
		return fmt.Errorf("exchange_order_id must be positive")
	}
	tag, err := tx.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        exchange_order_id = $3,
		        observed_at = $4,
		        response_payload = $5::jsonb,
		        last_error = NULL,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state IN ($6, $7, $8)
		    AND (exchange_order_id IS NULL OR exchange_order_id = $3)`,
		reservationID,
		SingleOrderStateCompleted,
		exchangeOrderID,
		observedAt.UTC(),
		string(responsePayload),
		SingleOrderStateSubmitting,
		SingleOrderStateAmbiguous,
		SingleOrderStateAcknowledged,
	)
	if err != nil {
		return fmt.Errorf("mark single order completed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("single order reservation %s not in completable state", reservationID)
	}
	return nil
}

// MarkRejectedIfPrepared transitions strictly PREPARED -> REJECTED so a stale
// pre-submission caller can never clobber a concurrent SUBMITTING/AMBIGUOUS/ACKNOWLEDGED order.
func (r *SingleOrderRepo) MarkRejectedIfPrepared(
	ctx context.Context,
	reservationID uuid.UUID,
	reason string,
) (bool, error) {
	if r == nil || r.pool == nil {
		return false, fmt.Errorf("single order repo pool is unavailable")
	}
	if reservationID == uuid.Nil {
		return false, fmt.Errorf("reservation_id is required")
	}
	tag, err := r.pool.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        last_error = $3,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state = $4`,
		reservationID,
		SingleOrderStateRejected,
		reason,
		SingleOrderStatePrepared,
	)
	if err != nil {
		return false, fmt.Errorf("mark prepared single order rejected: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkRejected conditionally transitions an uncompleted reservation to REJECTED.
// When expectedExchangeOrderID is non-nil (exchange-derived zero-fill rejection),
// it permits SUBMITTING/AMBIGUOUS/ACKNOWLEDGED -> REJECTED strictly when
// (exchange_order_id IS NULL OR exchange_order_id = $4), preventing stale
// reconciliation from overwriting a different acknowledged exchange order.
// When expectedExchangeOrderID is nil (pre-ack definite POST rejection), it
// permits SUBMITTING/AMBIGUOUS -> REJECTED strictly when exchange_order_id IS NULL.
// Returns (true, nil) when the CAS transitioned a row, (false, nil) on lost CAS.
func (r *SingleOrderRepo) MarkRejected(
	ctx context.Context,
	reservationID uuid.UUID,
	expectedExchangeOrderID *int64,
	reason string,
) (bool, error) {
	if r == nil || r.pool == nil {
		return false, fmt.Errorf("single order repo pool is unavailable")
	}
	if reservationID == uuid.Nil {
		return false, fmt.Errorf("reservation_id is required")
	}
	if expectedExchangeOrderID != nil {
		if *expectedExchangeOrderID <= 0 {
			return false, fmt.Errorf("expected_exchange_order_id must be positive")
		}
		tag, err := r.pool.Exec(
			ctx,
			`UPDATE router_single_order_reservations
			    SET state = $2,
			        exchange_order_id = COALESCE(exchange_order_id, $4),
			        last_error = $3,
			        updated_at = CURRENT_TIMESTAMP
			  WHERE reservation_id = $1
			    AND state IN ($5, $6, $7)
			    AND (exchange_order_id IS NULL OR exchange_order_id = $4)`,
			reservationID,
			SingleOrderStateRejected,
			reason,
			*expectedExchangeOrderID,
			SingleOrderStateSubmitting,
			SingleOrderStateAmbiguous,
			SingleOrderStateAcknowledged,
		)
		if err != nil {
			return false, fmt.Errorf("mark single order rejected: %w", err)
		}
		return tag.RowsAffected() == 1, nil
	}

	tag, err := r.pool.Exec(
		ctx,
		`UPDATE router_single_order_reservations
		    SET state = $2,
		        last_error = $3,
		        updated_at = CURRENT_TIMESTAMP
		  WHERE reservation_id = $1
		    AND state IN ($4, $5)
		    AND exchange_order_id IS NULL`,
		reservationID,
		SingleOrderStateRejected,
		reason,
		SingleOrderStateSubmitting,
		SingleOrderStateAmbiguous,
	)
	if err != nil {
		return false, fmt.Errorf("mark single order rejected: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (r *SingleOrderRepo) ListRecoverable(ctx context.Context) ([]SingleOrderReservation, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("single order repo pool is unavailable")
	}
	rows, err := r.pool.Query(
		ctx,
		`SELECT `+singleOrderSelectCols+`
		   FROM router_single_order_reservations
		  WHERE state IN ($1, $2, $3)
		  ORDER BY created_at ASC`,
		SingleOrderStateSubmitting,
		SingleOrderStateAmbiguous,
		SingleOrderStateAcknowledged,
	)
	if err != nil {
		return nil, fmt.Errorf("list recoverable single orders: %w", err)
	}
	defer rows.Close()

	result := make([]SingleOrderReservation, 0)
	for rows.Next() {
		rec, err := scanSingleOrderReservation(rows)
		if err != nil {
			return nil, fmt.Errorf("scan recoverable single order: %w", err)
		}
		result = append(result, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recoverable single orders: %w", err)
	}
	return result, nil
}
