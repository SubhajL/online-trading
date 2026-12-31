package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"router/internal/binance"
	"router/internal/rest"
	"router/internal/storage"
)

const defaultPerReservationRecoveryTimeout = 5 * time.Second

type RecoverySummary struct {
	Swept     int
	Completed int
	Rejected  int
	Pending   int
	Errors    int
}

type SingleOrderRecoveryWorker struct {
	store                 SingleOrderStore
	spotClient            *binance.Client
	completer             SingleOrderCompleter
	pollInterval          time.Duration
	perReservationTimeout time.Duration
	logger                zerolog.Logger

	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

func NewSingleOrderRecoveryWorker(
	store SingleOrderStore,
	spotClient *binance.Client,
	completer SingleOrderCompleter,
	pollInterval time.Duration,
	logger zerolog.Logger,
) *SingleOrderRecoveryWorker {
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	return &SingleOrderRecoveryWorker{
		store:                 store,
		spotClient:            spotClient,
		completer:             completer,
		pollInterval:          pollInterval,
		perReservationTimeout: defaultPerReservationRecoveryTimeout,
		logger:                logger,
	}
}

func isUndefinedTableError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// SweepOnce reconciles all SUBMITTING, AMBIGUOUS, and ACKNOWLEDGED single-order
// reservations against the exchange without re-POSTing MARKET orders.
func (w *SingleOrderRecoveryWorker) SweepOnce(ctx context.Context) (RecoverySummary, error) {
	if w == nil || w.store == nil {
		return RecoverySummary{}, fmt.Errorf("single-order recovery store is unavailable")
	}
	if w.spotClient == nil || w.completer == nil {
		return RecoverySummary{}, fmt.Errorf("single-order recovery spot client and completer are required")
	}
	rows, err := w.store.ListRecoverable(ctx)
	if err != nil {
		if isUndefinedTableError(err) {
			w.logger.Warn().Msg("router_single_order_reservations table not yet migrated; skipping single-order recovery sweep")
			return RecoverySummary{}, nil
		}
		return RecoverySummary{}, err
	}

	perTimeout := w.perReservationTimeout
	if perTimeout <= 0 {
		perTimeout = defaultPerReservationRecoveryTimeout
	}

	var summary RecoverySummary
	for i := range rows {
		if ctx.Err() != nil {
			break
		}
		res := rows[i]
		summary.Swept++

		var req PlaceOrderRequest
		if len(res.RequestPayload) > 0 {
			if unmarshalErr := json.Unmarshal(res.RequestPayload, &req); unmarshalErr != nil {
				w.logger.Error().Err(unmarshalErr).Str("client_order_id", res.ClientOrderID).
					Msg("Failed to decode single-order reservation payload during recovery")
				summary.Errors++
				summary.Pending++
				continue
			}
		}
		if req.ClientOrderID == "" {
			req.ClientOrderID = res.ClientOrderID
		}
		if req.Symbol == "" {
			req.Symbol = res.Symbol
		}
		if req.Side == "" {
			req.Side = res.Side
		}
		if req.Type == "" {
			req.Type = res.OrderType
		}
		if !req.Quantity.IsPositive() {
			req.Quantity = res.RoundedQuantity
		}
		if !req.ReferencePrice.IsPositive() {
			req.ReferencePrice = res.ReferencePrice
		}

		resCtx, resCancel := context.WithTimeout(ctx, perTimeout)
		orderResp, queryErr := w.spotClient.GetOrderByClientID(resCtx, res.Symbol, res.ClientOrderID)
		if queryErr != nil {
			if rest.IsOrderNotFound(queryErr) {
				if res.State == storage.SingleOrderStateSubmitting {
					_ = w.store.MarkAmbiguous(resCtx, res.ReservationID, queryErr.Error())
				}
				resCancel()
				summary.Pending++
				continue
			}
			resCancel()
			w.logger.Warn().Err(queryErr).Str("client_order_id", res.ClientOrderID).
				Msg("Single-order recovery lookup failed")
			summary.Errors++
			summary.Pending++
			continue
		}

		authorizedQty := res.RoundedQuantity
		if idErr := validateExchangeOrderIdentity(&req, authorizedQty, res.ExchangeOrderID, orderResp); idErr != nil {
			resCancel()
			w.logger.Error().Err(idErr).Str("client_order_id", res.ClientOrderID).
				Msg("Single-order recovery identity check failed")
			summary.Errors++
			summary.Pending++
			continue
		}

		status := normalizeSingleOrderStatus(orderResp.Status)
		if status == "REJECTED" && !orderResp.ExecutedQty.IsPositive() {
			rejected, markErr := w.store.MarkRejected(resCtx, res.ReservationID, &orderResp.OrderID, "exchange reported REJECTED")
			if markErr != nil {
				resCancel()
				summary.Errors++
				summary.Pending++
				continue
			}
			if !rejected {
				reloaded, found, getErr := w.store.GetByClientOrderID(resCtx, res.Venue, res.ClientOrderID)
				resCancel()
				if getErr != nil || !found {
					summary.Errors++
					summary.Pending++
					continue
				}
				switch reloaded.State {
				case storage.SingleOrderStateCompleted:
					summary.Completed++
				case storage.SingleOrderStateRejected:
					summary.Rejected++
				default:
					w.logger.Warn().
						Str("client_order_id", res.ClientOrderID).
						Str("state", reloaded.State).
						Msg("Single-order recovery lost rejection CAS to concurrent state transition")
					summary.Errors++
					summary.Pending++
				}
				continue
			}
			resCancel()
			summary.Rejected++
			continue
		}

		_, compErr := completeExchangeSingleOrder(
			resCtx,
			w.spotClient,
			w.store,
			w.completer,
			res.ReservationID,
			res.ExchangeOrderID,
			&req,
			authorizedQty,
			res.DecisionID,
			orderResp,
			false,
		)
		resCancel()
		if compErr != nil {
			var durErr *SingleOrderDurabilityError
			if errors.As(compErr, &durErr) && durErr.Code == ErrCodeExecutionPendingReconciliation {
				summary.Pending++
				continue
			}
			w.logger.Error().Err(compErr).Str("client_order_id", res.ClientOrderID).
				Msg("Single-order recovery completion failed")
			summary.Errors++
			summary.Pending++
			continue
		}
		summary.Completed++
	}

	return summary, nil
}

// HasPendingUnsafe reports whether any single-order reservation remains in a non-terminal
// uncertain state (SUBMITTING, AMBIGUOUS, ACKNOWLEDGED) that must block execution resume.
// Fails closed on any database/schema error (including missing relation 42P01).
func (w *SingleOrderRecoveryWorker) HasPendingUnsafe(ctx context.Context) (bool, int, error) {
	if w == nil || w.store == nil {
		return true, 0, fmt.Errorf("single-order recovery store is unavailable")
	}
	return CheckPendingSingleOrders(ctx, w.store)
}

// CheckPendingSingleOrders inspects single-order reservations directly from durable storage
// independent of whether a Spot exchange client is configured. Fails closed on any error.
func CheckPendingSingleOrders(ctx context.Context, store SingleOrderStore) (bool, int, error) {
	if store == nil {
		return true, 0, fmt.Errorf("single-order store is unavailable")
	}
	rows, err := store.ListRecoverable(ctx)
	if err != nil {
		return true, 0, err
	}
	return len(rows) > 0, len(rows), nil
}

func (w *SingleOrderRecoveryWorker) Start(parent context.Context) {
	if w == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return
	}
	w.ctx, w.cancel = context.WithCancel(parent)
	w.started = true
	w.wg.Add(1)
	go func(ctx context.Context) {
		defer w.wg.Done()
		ticker := time.NewTicker(w.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				summary, err := w.SweepOnce(sweepCtx)
				cancel()
				if err != nil && ctx.Err() == nil {
					w.logger.Error().Err(err).Msg("Single-order recovery sweep failed")
				} else if summary.Swept > 0 {
					w.logger.Info().
						Int("swept", summary.Swept).
						Int("completed", summary.Completed).
						Int("rejected", summary.Rejected).
						Int("pending", summary.Pending).
						Int("errors", summary.Errors).
						Msg("Single-order recovery sweep finished")
				}
			}
		}
	}(w.ctx)
}

func (w *SingleOrderRecoveryWorker) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.started {
		w.mu.Unlock()
		return
	}
	cancel := w.cancel
	w.cancel = nil
	w.ctx = nil
	w.started = false
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}
