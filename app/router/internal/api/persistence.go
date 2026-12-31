package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"router/internal/execution"
	"router/internal/orders"
	"router/internal/storage"
)

type IntentPersister interface {
	PersistBracketIntent(
		ctx context.Context,
		req orders.PlaceBracketRequest,
		resp orders.PlaceBracketResponse,
	) error
}

type PostgresIntentPersister struct {
	pool   *pgxpool.Pool
	orders *storage.OrderRepo
	logger zerolog.Logger
}

func NewPostgresIntentPersister(pool *pgxpool.Pool, logger zerolog.Logger) *PostgresIntentPersister {
	return &PostgresIntentPersister{
		pool:   pool,
		orders: storage.NewOrderRepo(),
		logger: logger,
	}
}

func (p *PostgresIntentPersister) PersistBracketIntent(
	ctx context.Context,
	req orders.PlaceBracketRequest,
	resp orders.PlaceBracketResponse,
) error {
	if p.pool == nil {
		return fmt.Errorf("pool is required")
	}

	intents, err := buildBracketOrderIntents(req, resp)
	if err != nil {
		return err
	}

	return storage.RunInTx(ctx, p.pool, func(tx pgx.Tx) error {
		for _, intent := range intents {
			_, err := p.orders.UpsertOrderIntent(ctx, tx, intent)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// PostgresSingleOrderCompleter commits orders + fills + positions + reservation completion + outbox
// in a single atomic PostgreSQL transaction.
type PostgresSingleOrderCompleter struct {
	pool          *pgxpool.Pool
	orders        *storage.OrderRepo
	spotProcessor *execution.SpotTradeProcessor
	singleOrders  *storage.SingleOrderRepo
	outbox        *orders.PostgresOutboxStore
	logger        zerolog.Logger
}

func NewPostgresSingleOrderCompleter(
	pool *pgxpool.Pool,
	orderRepo *storage.OrderRepo,
	spotProcessor *execution.SpotTradeProcessor,
	singleOrderRepo *storage.SingleOrderRepo,
	outbox *orders.PostgresOutboxStore,
	logger zerolog.Logger,
) *PostgresSingleOrderCompleter {
	return &PostgresSingleOrderCompleter{
		pool:          pool,
		orders:        orderRepo,
		spotProcessor: spotProcessor,
		singleOrders:  singleOrderRepo,
		outbox:        outbox,
		logger:        logger,
	}
}

func (c *PostgresSingleOrderCompleter) CompleteSingleOrder(
	ctx context.Context,
	params orders.CompleteSingleOrderParams,
) (json.RawMessage, error) {
	if c == nil || c.pool == nil || c.orders == nil || c.spotProcessor == nil || c.singleOrders == nil || c.outbox == nil {
		return nil, fmt.Errorf("single-order completer dependencies are incomplete")
	}

	prov := extractProvenance(params.Request.Metadata)
	expectedPrice := prov.expectedPrice
	if expectedPrice.IsZero() {
		expectedPrice = params.Request.ReferencePrice
	}

	intent := storage.OrderIntent{
		Venue:          "SPOT",
		Symbol:         params.Request.Symbol,
		ClientOrderID:  params.Request.ClientOrderID,
		Side:           params.Request.Side,
		Type:           "MARKET",
		TimeInForce:    "GTC",
		Quantity:       params.RoundedQuantity,
		Price:          decimal.Zero,
		StopPrice:      decimal.Zero,
		ReduceOnly:     false,
		ClosePosition:  false,
		RequestedPrice: params.Request.ReferencePrice,
		SignalID:       prov.signalID,
		Timeframe:      prov.timeframe,
		Zone:           prov.zone,
		DecisionID:     params.DecisionID,
		DecisionTs:     prov.decisionTs,
		ExpectedPrice:  expectedPrice,
	}

	var canonicalPayload json.RawMessage
	err := storage.RunInTx(ctx, c.pool, func(tx pgx.Tx) error {
		locked, err := c.singleOrders.GetForUpdateTx(ctx, tx, params.ReservationID)
		if err != nil {
			return fmt.Errorf("lock single order reservation: %w", err)
		}
		if locked.State == storage.SingleOrderStateCompleted {
			if locked.ExchangeOrderID == nil || *locked.ExchangeOrderID != params.Response.OrderID {
				return fmt.Errorf(
					"completed reservation %s exchange_order_id mismatch: stored=%v incoming=%d",
					params.ReservationID, locked.ExchangeOrderID, params.Response.OrderID,
				)
			}
			if len(locked.ResponsePayload) == 0 {
				return fmt.Errorf("completed reservation %s missing stored response_payload", params.ReservationID)
			}
			// Already completed idempotently by a concurrent worker; return the stored
			// immutable response payload without overwriting ledger or outbox.
			canonicalPayload = append(json.RawMessage(nil), locked.ResponsePayload...)
			return nil
		}

		// Guard against clobbering an existing incompatible orders row (e.g. from bracket path).
		existingOrd, ordFound, err := c.orders.GetSummaryByClientOrderID(ctx, tx, "SPOT", params.Request.ClientOrderID)
		if err != nil {
			return fmt.Errorf("check existing order identity: %w", err)
		}
		if ordFound && existingOrd != nil {
			if existingOrd.Symbol != params.Request.Symbol ||
				existingOrd.Side != params.Request.Side ||
				existingOrd.Type != "MARKET" ||
				!existingOrd.Quantity.Equal(params.RoundedQuantity) {
				return fmt.Errorf(
					"existing order identity mismatch for %s: stored=(%s,%s,%s,%s) incoming=(%s,%s,MARKET,%s)",
					params.Request.ClientOrderID,
					existingOrd.Symbol, existingOrd.Side, existingOrd.Type, existingOrd.Quantity,
					params.Request.Symbol, params.Request.Side, params.RoundedQuantity,
				)
			}
		}

		if _, err := c.orders.UpsertOrderIntent(ctx, tx, intent); err != nil {
			return fmt.Errorf("upsert single order intent: %w", err)
		}
		if err := c.spotProcessor.PersistSpotExecutionTx(ctx, tx, params.Snapshot); err != nil {
			return fmt.Errorf("persist spot execution: %w", err)
		}
		if err := c.singleOrders.MarkCompletedTx(
			ctx,
			tx,
			params.ReservationID,
			params.Response.OrderID,
			params.ObservedAt,
			params.ResponsePayload,
		); err != nil {
			return fmt.Errorf("mark single order reservation completed: %w", err)
		}
		if err := c.outbox.EnqueueTx(ctx, tx, &params.OrderUpdate); err != nil {
			return fmt.Errorf("enqueue single order update: %w", err)
		}
		canonicalPayload = append(json.RawMessage(nil), params.ResponsePayload...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return canonicalPayload, nil
}

func buildBracketOrderIntents(
	req orders.PlaceBracketRequest,
	resp orders.PlaceBracketResponse,
) ([]storage.OrderIntent, error) {
	venue := "SPOT"
	if req.IsFutures {
		venue = "USD_M"
	}

	prov := extractProvenance(req.Metadata)

	if resp.ClientOrderIDs.Main == "" || resp.ClientOrderIDs.StopLoss == "" {
		return nil, fmt.Errorf("missing client order ids in response")
	}
	if len(resp.ClientOrderIDs.TakeProfits) != len(req.TakeProfitPrices) {
		return nil, fmt.Errorf("tp count mismatch")
	}

	timeInForce := "GTC"
	entryType := req.OrderType
	if entryType == "" {
		if req.EntryPrice.IsZero() {
			entryType = "MARKET"
		} else {
			entryType = "LIMIT"
		}
	}

	intents := make([]storage.OrderIntent, 0, 2+len(req.TakeProfitPrices))
	intents = append(intents, storage.OrderIntent{
		Venue:          venue,
		Symbol:         req.Symbol,
		ClientOrderID:  resp.ClientOrderIDs.Main,
		Side:           req.Side,
		Type:           entryType,
		TimeInForce:    timeInForce,
		Quantity:       req.Quantity,
		Price:          req.EntryPrice,
		StopPrice:      decimal.Zero,
		ReduceOnly:     false,
		ClosePosition:  false,
		RequestedPrice: req.EntryPrice,
		SignalID:       prov.signalID,
		Timeframe:      prov.timeframe,
		Zone:           prov.zone,
		DecisionTs:     prov.decisionTs,
		ExpectedPrice:  prov.expectedPrice,
	})

	tpCount := len(req.TakeProfitPrices)
	if tpCount > 0 {
		perTP := req.Quantity.Div(decimal.NewFromInt(int64(tpCount)))
		for i, tpPrice := range req.TakeProfitPrices {
			intents = append(intents, storage.OrderIntent{
				Venue:          venue,
				Symbol:         req.Symbol,
				ClientOrderID:  resp.ClientOrderIDs.TakeProfits[i],
				Side:           oppositeSide(req.Side),
				Type:           "LIMIT",
				TimeInForce:    timeInForce,
				Quantity:       perTP,
				Price:          tpPrice,
				StopPrice:      decimal.Zero,
				ReduceOnly:     req.IsFutures,
				ClosePosition:  false,
				RequestedPrice: tpPrice,
				SignalID:       prov.signalID,
				Timeframe:      prov.timeframe,
				Zone:           prov.zone,
				DecisionTs:     prov.decisionTs,
				ExpectedPrice:  tpPrice, // TP uses its own price as expected
			})
		}
	}

	slType := "STOP_LOSS_LIMIT"
	slPrice := resp.StopLossLimitPrice
	slStop := req.StopLossPrice
	reduceOnly := false
	closePosition := false
	if req.IsFutures {
		slType = "STOP_MARKET"
		slPrice = decimal.Zero
		reduceOnly = true
		closePosition = true
	}

	intents = append(intents, storage.OrderIntent{
		Venue:          venue,
		Symbol:         req.Symbol,
		ClientOrderID:  resp.ClientOrderIDs.StopLoss,
		Side:           oppositeSide(req.Side),
		Type:           slType,
		TimeInForce:    timeInForce,
		Quantity:       req.Quantity,
		Price:          slPrice,
		StopPrice:      slStop,
		ReduceOnly:     reduceOnly,
		ClosePosition:  closePosition,
		RequestedPrice: req.StopLossPrice,
		SignalID:       prov.signalID,
		Timeframe:      prov.timeframe,
		Zone:           prov.zone,
		DecisionTs:     prov.decisionTs,
		ExpectedPrice:  req.StopLossPrice, // SL uses its own price as expected
	})

	return intents, nil
}

func oppositeSide(side string) string {
	if side == "BUY" {
		return "SELL"
	}
	return "BUY"
}

type provenanceData struct {
	signalID      string
	timeframe     string
	zone          map[string]any
	decisionTs    *time.Time
	expectedPrice decimal.Decimal
}

func extractProvenance(metadata map[string]any) provenanceData {
	if metadata == nil {
		return provenanceData{}
	}

	var result provenanceData
	result.signalID, _ = metadata["signal_id"].(string)
	result.timeframe, _ = metadata["timeframe"].(string)

	if rawZone, ok := metadata["zone"].(map[string]any); ok {
		result.zone = rawZone
	}

	// Extract decision_ts for execution quality tracking
	if decisionTsStr, ok := metadata["decision_ts"].(string); ok && decisionTsStr != "" {
		if ts, err := time.Parse(time.RFC3339, decisionTsStr); err == nil {
			result.decisionTs = &ts
		}
	}

	// Extract expected_price for slippage calculation
	if priceStr, ok := metadata["expected_price"].(string); ok && priceStr != "" {
		if d, err := decimal.NewFromString(priceStr); err == nil {
			result.expectedPrice = d
		}
	}

	return result
}
