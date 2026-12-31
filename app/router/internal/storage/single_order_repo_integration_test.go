package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const singleOrderReservationsContractDDL = `
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE IF NOT EXISTS router_single_order_reservations (
    reservation_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    venue TEXT NOT NULL CHECK (venue IN ('SPOT')),
    client_order_id TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    request_payload JSONB NOT NULL,
    symbol TEXT NOT NULL,
    side TEXT NOT NULL CHECK (side IN ('BUY', 'SELL')),
    order_type TEXT NOT NULL CHECK (order_type IN ('MARKET')),
    rounded_quantity NUMERIC(18,8) NOT NULL CHECK (rounded_quantity > 0),
    reference_price NUMERIC(18,8) NOT NULL CHECK (reference_price > 0),
    decision_id UUID NULL,
    state TEXT NOT NULL CHECK (state IN ('PREPARED','SUBMITTING','AMBIGUOUS','ACKNOWLEDGED','COMPLETED','REJECTED')),
    exchange_order_id BIGINT NULL,
    observed_at TIMESTAMPTZ NULL,
    response_payload JSONB NULL,
    last_error TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_router_single_order_res UNIQUE (venue, client_order_id)
);`

func newSingleOrderTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	pool, err := NewPostgresPool(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, err = pool.Exec(ctx, singleOrderReservationsContractDDL)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM router_single_order_reservations WHERE client_order_id LIKE 't2-it-%'`)
	})
	return pool, ctx
}

func TestSingleOrderRepoConcurrencyAndStateMachine(t *testing.T) {
	pool, ctx := newSingleOrderTestPool(t)
	repoA := NewSingleOrderRepo(pool)
	repoB := NewSingleOrderRepo(pool)

	cid := "t2-it-conc-" + uuid.NewString()[:8]
	decisionID := uuid.New()
	req := SingleOrderReservation{
		Venue:           "SPOT",
		ClientOrderID:   cid,
		RequestHash:     "sha256:aaa",
		RequestPayload:  json.RawMessage(`{"symbol":"BTCUSDT","quantity":"0.15"}`),
		Symbol:          "BTCUSDT",
		Side:            "BUY",
		OrderType:       "MARKET",
		RoundedQuantity: decimal.RequireFromString("0.15"),
		ReferencePrice:  decimal.RequireFromString("65000"),
		DecisionID:      &decisionID,
		State:           SingleOrderStatePrepared,
	}

	// Concurrent Reserve across two independent repos -> exactly one wins insert.
	var wg sync.WaitGroup
	var insertedCount int
	var mu sync.Mutex
	var firstID uuid.UUID

	for _, r := range []*SingleOrderRepo{repoA, repoB} {
		wg.Add(1)
		go func(repo *SingleOrderRepo) {
			defer wg.Done()
			res, inserted, err := repo.Reserve(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, res)
			mu.Lock()
			if inserted {
				insertedCount++
				firstID = res.ReservationID
			}
			mu.Unlock()
		}(r)
	}
	wg.Wait()
	require.Equal(t, 1, insertedCount)
	require.NotEqual(t, uuid.Nil, firstID)

	// Conflicting quantity must NOT mutate the original reservation.
	conflictReq := req
	conflictReq.RequestHash = "sha256:bbb"
	conflictReq.RoundedQuantity = decimal.RequireFromString("0.99")
	existing, inserted, err := repoB.Reserve(ctx, conflictReq)
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, "sha256:aaa", existing.RequestHash)
	assert.True(t, existing.RoundedQuantity.Equal(decimal.RequireFromString("0.15")))

	// Concurrent ClaimSubmitting -> exactly one wins PREPARED -> SUBMITTING.
	var claimedCount int
	for _, r := range []*SingleOrderRepo{repoA, repoB} {
		wg.Add(1)
		go func(repo *SingleOrderRepo) {
			defer wg.Done()
			claimed, claimErr := repo.ClaimSubmitting(ctx, firstID, decimal.RequireFromString("0.14"))
			require.NoError(t, claimErr)
			mu.Lock()
			if claimed {
				claimedCount++
			}
			mu.Unlock()
		}(r)
	}
	wg.Wait()
	require.Equal(t, 1, claimedCount)

	// State transitions: SUBMITTING -> AMBIGUOUS -> ACKNOWLEDGED -> COMPLETED.
	require.NoError(t, repoA.MarkAmbiguous(ctx, firstID, "timeout -1007"))
	recoverable, err := repoB.ListRecoverable(ctx)
	require.NoError(t, err)
	foundRecoverable := false
	for _, r := range recoverable {
		if r.ReservationID == firstID {
			foundRecoverable = true
			assert.Equal(t, SingleOrderStateAmbiguous, r.State)
		}
	}
	assert.True(t, foundRecoverable)

	obs := time.Date(2026, 4, 1, 0, 0, 5, 0, time.UTC)
	require.NoError(t, repoA.MarkAcknowledged(ctx, firstID, 987654, obs))

	respPayload := json.RawMessage(`{"order_id":987654,"status":"FILLED"}`)
	require.NoError(t, RunInTx(ctx, pool, func(tx pgx.Tx) error {
		return repoA.MarkCompletedTx(ctx, tx, firstID, 987654, obs, respPayload)
	}))

	finalRec, found, err := repoB.GetByClientOrderID(ctx, "SPOT", cid)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, SingleOrderStateCompleted, finalRec.State)
	require.NotNil(t, finalRec.ExchangeOrderID)
	assert.Equal(t, int64(987654), *finalRec.ExchangeOrderID)
	assert.JSONEq(t, string(respPayload), string(finalRec.ResponsePayload))

	// Completed row must no longer appear in ListRecoverable.
	recoverableAfter, err := repoB.ListRecoverable(ctx)
	require.NoError(t, err)
	for _, r := range recoverableAfter {
		assert.NotEqual(t, firstID, r.ReservationID)
	}

	// Guard C1/H1/M2: MarkRejectedIfPrepared cannot clobber SUBMITTING; MarkAcknowledged
	// cannot overwrite immutable exchange_order_id; MarkRejected transitions ACKNOWLEDGED -> REJECTED.
	cid2 := "t2-it-guard-" + uuid.NewString()[:8]
	res2, ins2, err := repoA.Reserve(ctx, SingleOrderReservation{
		Venue: "SPOT", ClientOrderID: cid2, RequestHash: "h2", RequestPayload: json.RawMessage(`{}`),
		Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
		RoundedQuantity: decimal.RequireFromString("0.1"), ReferencePrice: decimal.RequireFromString("65000"),
		State: SingleOrderStatePrepared,
	})
	require.NoError(t, err)
	require.True(t, ins2)
	claimed, err := repoA.ClaimSubmitting(ctx, res2.ReservationID, decimal.RequireFromString("0.1"))
	require.NoError(t, err)
	require.True(t, claimed)

	// Stale PREPARED reject must NOT clobber SUBMITTING!
	clobbered, err := repoB.MarkRejectedIfPrepared(ctx, res2.ReservationID, "stale filter err")
	require.NoError(t, err)
	assert.False(t, clobbered)

	// Immutable exchange_order_id: 100 succeeds, 200 fails.
	require.NoError(t, repoA.MarkAcknowledged(ctx, res2.ReservationID, 100, obs))
	require.Error(t, repoA.MarkAcknowledged(ctx, res2.ReservationID, 200, obs))

	// R3 HIGH-3: MarkRejected MUST enforce exchange_order_id SQL guard when ACKNOWLEDGED.
	id100 := int64(100)
	id200 := int64(200)
	// Nil expectedExchangeOrderID cannot overwrite an ACKNOWLEDGED order.
	transitioned, err := repoA.MarkRejected(ctx, res2.ReservationID, nil, "stale pre-ack reject")
	require.NoError(t, err)
	assert.False(t, transitioned)
	// Mismatched exchange_order_id (200 != 100) cannot overwrite order 100.
	transitioned, err = repoA.MarkRejected(ctx, res2.ReservationID, &id200, "stale order B reject")
	require.NoError(t, err)
	assert.False(t, transitioned)
	stillAck, found, err := repoB.GetByClientOrderID(ctx, "SPOT", cid2)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, SingleOrderStateAcknowledged, stillAck.State)
	require.NotNil(t, stillAck.ExchangeOrderID)
	assert.Equal(t, int64(100), *stillAck.ExchangeOrderID)

	// Matching exchange_order_id (100) transitions ACKNOWLEDGED -> REJECTED cleanly.
	transitioned, err = repoA.MarkRejected(ctx, res2.ReservationID, &id100, "exchange rejected")
	require.NoError(t, err)
	assert.True(t, transitioned)
	rejRec, found, err := repoB.GetByClientOrderID(ctx, "SPOT", cid2)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, SingleOrderStateRejected, rejRec.State)
}

func TestSingleOrderRepoPreconditionsFailClosedOnMissingSchema(t *testing.T) {
	pool, ctx := newSingleOrderTestPool(t)
	dsn := os.Getenv("TEST_DATABASE_URL")

	isolatedSchema := "s2_prog_" + uuid.NewString()[:8]
	_, err := pool.Exec(ctx, "CREATE SCHEMA "+isolatedSchema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, "DROP SCHEMA IF EXISTS "+isolatedSchema+" CASCADE")
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = isolatedSchema

	isolatedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(isolatedPool.Close)

	isolatedRepo := NewSingleOrderRepo(isolatedPool)

	assertUndefinedTable := func(t *testing.T, err error, expectedRelation string) {
		t.Helper()
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "expected *pgconn.PgError, got %T (%v)", err, err)
		assert.Equal(t, "42P01", pgErr.Code)
		assert.Contains(t, err.Error(), expectedRelation)
	}

	// Stage 1: Empty schema -> missing orders and missing trading_decisions fail closed with 42P01.
	_, err = isolatedRepo.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", "t2-missing-orders")
	assertUndefinedTable(t, err, "orders")

	_, err = isolatedRepo.DecisionExists(ctx, uuid.New())
	assertUndefinedTable(t, err, "trading_decisions")

	// Stage 2: Create orders only -> missing bracket_legs fails closed with 42P01.
	_, err = isolatedPool.Exec(ctx, `CREATE TABLE orders (venue TEXT NOT NULL, client_order_id TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = isolatedRepo.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", "t2-missing-legs")
	assertUndefinedTable(t, err, "bracket_legs")

	// Stage 3: Create bracket_legs -> missing brackets fails closed with 42P01.
	_, err = isolatedPool.Exec(ctx, `CREATE TABLE bracket_legs (client_order_id TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = isolatedRepo.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", "t2-missing-brackets")
	assertUndefinedTable(t, err, "brackets")

	// Stage 4: Create brackets & trading_decisions -> all 4 prerequisite queries succeed.
	_, err = isolatedPool.Exec(ctx, `CREATE TABLE brackets (entry_client_order_id TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = isolatedPool.Exec(ctx, `CREATE TABLE trading_decisions (decision_id UUID NOT NULL)`)
	require.NoError(t, err)

	exists, err := isolatedRepo.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", "t2-all-present")
	require.NoError(t, err)
	assert.False(t, exists)

	decExists, err := isolatedRepo.DecisionExists(ctx, uuid.New())
	require.NoError(t, err)
	assert.False(t, decExists)
}

func TestOrderRepoDecisionIDAndSummaryAndExpiredInMatch(t *testing.T) {
	pool, ctx := newSingleOrderTestPool(t)
	orderRepo := NewOrderRepo()
	posRepo := NewPositionRepo()

	decisionID := uuid.New()
	cid := "t2-it-ord-" + uuid.NewString()[:8]

	require.NoError(t, RunInTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			CREATE TEMP TABLE orders (
				order_id UUID NOT NULL DEFAULT gen_random_uuid(),
				client_order_id TEXT NOT NULL,
				venue TEXT NOT NULL,
				symbol TEXT NOT NULL,
				side TEXT NOT NULL,
				type TEXT NOT NULL,
				quantity NUMERIC(18,8) NOT NULL,
				price NUMERIC(18,8),
				stop_price NUMERIC(18,8),
				time_in_force TEXT NOT NULL DEFAULT 'GTC' CHECK (time_in_force IN ('GTC','IOC','FOK','GTX')),
				status TEXT NOT NULL CHECK (status IN ('NEW','PARTIALLY_FILLED','FILLED','CANCELED','REJECTED','EXPIRED')),
				filled_quantity NUMERIC(18,8) NOT NULL DEFAULT 0,
				average_fill_price NUMERIC(18,8),
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ,
				decision_id UUID,
				exchange_order_id TEXT,
				last_update_time TIMESTAMPTZ,
				commission NUMERIC(18,8) NOT NULL DEFAULT 0,
				commission_asset TEXT,
				reduce_only BOOLEAN NOT NULL DEFAULT FALSE,
				close_position BOOLEAN NOT NULL DEFAULT FALSE,
				requested_price NUMERIC(18,8),
				total_commission NUMERIC(18,8) NOT NULL DEFAULT 0,
				total_slippage NUMERIC(18,8) NOT NULL DEFAULT 0,
				signal_id TEXT,
				decision_ts TIMESTAMPTZ,
				expected_price NUMERIC(20,8),
				router_received_ts TIMESTAMPTZ,
				router_sent_ts TIMESTAMPTZ,
				exchange_ack_ts TIMESTAMPTZ,
				first_fill_ts TIMESTAMPTZ,
				filled_ts TIMESTAMPTZ,
				timeframe TEXT,
				zone JSONB,
				CONSTRAINT uq_orders_client_order_id UNIQUE (venue, client_order_id)
			) ON COMMIT DROP
		`)
		require.NoError(t, err)

		require.NoError(t, posRepo.LockSymbolTx(ctx, tx, "SPOT", "BTCUSDT"))

		_, err = orderRepo.UpsertOrderIntent(ctx, tx, OrderIntent{
			Venue:          "SPOT",
			Symbol:         "BTCUSDT",
			ClientOrderID:  cid,
			Side:           "BUY",
			Type:           "MARKET",
			TimeInForce:    "GTC",
			Quantity:       decimal.RequireFromString("0.15"),
			RequestedPrice: decimal.RequireFromString("65000"),
			DecisionID:     &decisionID,
		})
		require.NoError(t, err)

		// Normalize EXPIRED_IN_MATCH -> EXPIRED so DB CHECK passes.
		_, found, err := orderRepo.ApplyFillUpdate(ctx, tx, "SPOT", cid, OrderFillUpdate{
			Status:           "EXPIRED_IN_MATCH",
			FilledQuantity:   decimal.RequireFromString("0.10"),
			AverageFillPrice: decimal.RequireFromString("65010"),
			ExchangeOrderID:  "991122",
			LastUpdateTime:   time.Date(2026, 4, 1, 0, 0, 5, 0, time.UTC),
		})
		require.NoError(t, err)
		require.True(t, found)

		summary, ok, err := orderRepo.GetSummaryByClientOrderID(ctx, tx, "SPOT", cid)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotNil(t, summary.DecisionID)
		assert.Equal(t, decisionID, *summary.DecisionID)
		assert.Equal(t, "EXPIRED", summary.Status)
		assert.True(t, summary.FilledQuantity.Equal(decimal.RequireFromString("0.10")))
		assert.True(t, summary.AverageFillPrice.Equal(decimal.RequireFromString("65010")))
		return nil
	}))
}
