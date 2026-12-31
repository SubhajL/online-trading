package orders

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"router/internal/binance"
	"router/internal/storage"
)

// clientOrderIDSeq provides a monotonically increasing counter to guarantee
// uniqueness even when consecutive calls land in the same nanosecond.
var clientOrderIDSeq atomic.Uint64

// Manager manages order lifecycle with idempotency
type Manager struct {
	spotClient    *binance.Client
	futuresClient *binance.Client

	// Order tracking
	orders         map[string]*BracketOrder // bracket order ID -> order
	ordersByClient map[string]string        // client order ID -> bracket order ID
	mu             sync.RWMutex

	// Event emitter
	eventEmitter EventEmitter

	spotReconciler spotOrderTracker

	// Durable reservation store; nil keeps in-memory-only idempotency
	bracketStore         BracketStore
	singleOrderStore     SingleOrderStore
	singleOrderCompleter SingleOrderCompleter
	requireDurableStore  bool
	executionGate        ExecutionGate
	emergencyConfig      EmergencyConfig

	// Defer TP/SL placement until the entry fills (requires the bracket
	// store: planned legs must survive a crash)
	legsOnFill     bool // futures, armed by the user-data leg armer
	spotLegsOnFill bool // spot, armed by the entry-fill watcher via OCO

	// Logger
	logger zerolog.Logger
}

// EventEmitter defines interface for emitting order events
type EventEmitter interface {
	EmitOrderUpdate(ctx context.Context, update *OrderUpdate) error
}

// BracketStore persists bracket reservations and leg state so idempotency
// and replay repair survive router restarts.
type BracketStore interface {
	Reserve(ctx context.Context, rec storage.BracketRecord) (*storage.BracketRecord, bool, error)
	UpdateBracketStatus(ctx context.Context, bracketID uuid.UUID, status string) error
	UpdateBracketStatusIf(ctx context.Context, bracketID uuid.UUID, expected, status string) (bool, error)
	UpdateLegStatus(ctx context.Context, bracketID uuid.UUID, clientOrderID, status string, exchangeOrderID int64) error
}

type ExecutionGate interface {
	AcquirePlacement(ctx context.Context) (state string, release func() error, err error)
	AcquireEmergency(ctx context.Context) (state string, release func() error, err error)
}

// SetBracketStore installs the durable reservation store.
func (m *Manager) SetBracketStore(store BracketStore) {
	m.bracketStore = store
}

// SetSingleOrderStore installs the durable single-order reservation store.
func (m *Manager) SetSingleOrderStore(store SingleOrderStore) {
	m.singleOrderStore = store
}

// SetSingleOrderCompleter installs the atomic single-order ledger/outbox completer.
func (m *Manager) SetSingleOrderCompleter(completer SingleOrderCompleter) {
	m.singleOrderCompleter = completer
}

func (m *Manager) RequireDurableStore() {
	m.requireDurableStore = true
}

func (m *Manager) SetExecutionGate(gate ExecutionGate) {
	m.executionGate = gate
}

// SetLegsOnFill defers futures protective legs until the entry fills.
func (m *Manager) SetLegsOnFill(enabled bool) {
	m.legsOnFill = enabled
}

// SetSpotLegsOnFill defers spot exits (as OCO pairs) until the entry fills.
func (m *Manager) SetSpotLegsOnFill(enabled bool) {
	m.spotLegsOnFill = enabled
}

// futuresLegsDeferred reports whether this request's exit legs are placed by
// the leg armer on entry fill instead of synchronously.
func (m *Manager) futuresLegsDeferred(req *PlaceBracketRequest) bool {
	return m.legsOnFill &&
		m.bracketStore != nil &&
		req.IsFutures &&
		req.ClientOrderIDs != nil &&
		req.ClientOrderIDs.Main != ""
}

// spotLegsDeferred reports whether this request's exits are placed as OCO
// pairs by the entry-fill watcher instead of synchronously (which
// double-reserves the base asset across the resting TP and SL).
func (m *Manager) spotLegsDeferred(req *PlaceBracketRequest) bool {
	return m.spotLegsOnFill &&
		m.bracketStore != nil &&
		!req.IsFutures &&
		req.ClientOrderIDs != nil &&
		req.ClientOrderIDs.Main != ""
}

// NewManager creates a new order manager
func NewManager(spotClient, futuresClient *binance.Client, eventEmitter EventEmitter, logger zerolog.Logger) *Manager {
	return &Manager{
		spotClient:      spotClient,
		futuresClient:   futuresClient,
		orders:          make(map[string]*BracketOrder),
		ordersByClient:  make(map[string]string),
		eventEmitter:    eventEmitter,
		logger:          logger,
		emergencyConfig: defaultEmergencyConfig(),
	}
}

func (m *Manager) SetSpotReconciler(reconciler spotOrderTracker) {
	m.spotReconciler = reconciler
}

func (m *Manager) trackSpotPlacementLeg(leg *binance.OrderResponse) {
	if m == nil || m.spotReconciler == nil || leg == nil {
		return
	}
	status := normalizeOrderStatus(leg.Status)
	if isTerminalOrderStatus(status) {
		return
	}
	m.spotReconciler.Track(SpotReconcileRequest{
		Symbol:        leg.Symbol,
		OrderID:       leg.OrderID,
		ClientOrderID: leg.ClientOrderID,
		Side:          leg.Side,
		OrderType:     leg.Type,
		Quantity:      leg.OrigQty,
		Price:         leg.Price,
		InitialStatus: status,
		ExecutedQty:   leg.ExecutedQty,
	})
}

func (m *Manager) trackSpotPlacementLegs(placement *bracketPlacementResult) {
	if m == nil || m.spotReconciler == nil || placement == nil {
		return
	}
	m.trackSpotPlacementLeg(placement.Main)
	for _, takeProfit := range placement.TakeProfits {
		m.trackSpotPlacementLeg(takeProfit)
	}
	m.trackSpotPlacementLeg(placement.StopLoss)
}

func (m *Manager) CancelOpenOrders(
	ctx context.Context,
	req *CancelOpenOrdersRequest,
) (*CancelOpenOrdersResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	if req.Scope != EmergencyScopeAll && req.Scope != EmergencyScopeSpot && req.Scope != EmergencyScopeFutures {
		return nil, fmt.Errorf("invalid scope: %s", req.Scope)
	}

	resp := &CancelOpenOrdersResponse{CanceledOrders: 0, Errors: nil}

	cancelForClient := func(client *binance.Client, symbols []string) {
		if client == nil {
			resp.Errors = append(resp.Errors, "client not configured")
			return
		}
		for _, symbol := range symbols {
			openOrders, err := client.GetOpenOrders(ctx, symbol)
			if err != nil {
				resp.Errors = append(resp.Errors, fmt.Sprintf("%s: list open orders failed: %v", symbol, err))
				continue
			}
			for _, order := range openOrders {
				if _, err := client.CancelOrder(ctx, symbol, order.OrderID); err != nil {
					resp.Errors = append(resp.Errors, fmt.Sprintf("%s: cancel order %d failed: %v", symbol, order.OrderID, err))
					continue
				}
				resp.CanceledOrders += 1
			}
		}
	}

	switch req.Scope {
	case EmergencyScopeSpot:
		cancelForClient(m.spotClient, req.Symbols)
	case EmergencyScopeFutures:
		cancelForClient(m.futuresClient, req.Symbols)
	case EmergencyScopeAll:
		cancelForClient(m.spotClient, req.Symbols)
		cancelForClient(m.futuresClient, req.Symbols)
	}

	return resp, nil
}

func (m *Manager) ClosePositions(
	ctx context.Context,
	req *ClosePositionsRequest,
) (*ClosePositionsResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	if req.Scope != EmergencyScopeAll && req.Scope != EmergencyScopeSpot && req.Scope != EmergencyScopeFutures {
		return nil, fmt.Errorf("invalid scope: %s", req.Scope)
	}

	resp := &ClosePositionsResponse{ClosedPositions: 0, Errors: nil}

	if req.Scope == EmergencyScopeSpot {
		resp.Errors = append(resp.Errors, "spot position closing not supported")
		return resp, nil
	}

	if m.futuresClient == nil {
		resp.Errors = append(resp.Errors, "futures client not configured")
		return resp, nil
	}

	account, err := m.futuresClient.GetFuturesAccountInfo(ctx)
	if err != nil {
		resp.Errors = append(resp.Errors, fmt.Sprintf("get futures account failed: %v", err))
		return resp, nil
	}

	allowedSymbols := map[string]struct{}{}
	if len(req.Symbols) > 0 {
		for _, s := range req.Symbols {
			allowedSymbols[s] = struct{}{}
		}
	}

	for _, p := range account.Positions {
		if p.PositionAmt.IsZero() {
			continue
		}
		if len(allowedSymbols) > 0 {
			if _, ok := allowedSymbols[p.Symbol]; !ok {
				continue
			}
		}

		side := "SELL"
		if p.PositionAmt.IsNegative() {
			side = "BUY"
		}

		_, placeErr := m.futuresClient.PlaceFuturesOrder(ctx, binance.FuturesOrderRequest{
			Symbol:        p.Symbol,
			Side:          side,
			Type:          "MARKET",
			Quantity:      decimal.Zero,
			ReduceOnly:    true,
			ClosePosition: true,
		})
		if placeErr != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: close position failed: %v", p.Symbol, placeErr))
			continue
		}

		resp.ClosedPositions += 1
	}

	return resp, nil
}

// PlaceBracketOrder places a bracket order with idempotency
func (m *Manager) PlaceBracketOrder(ctx context.Context, req *PlaceBracketRequest) (*PlaceBracketResponse, error) {
	if m.executionGate == nil {
		if m.requireDurableStore {
			return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("execution control is not configured")}
		}
		return m.placeBracketOrder(ctx, req)
	}
	state, release, err := m.executionGate.AcquirePlacement(ctx)
	if err != nil {
		return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("execution-control permit failed: %w", err)}
	}
	if release == nil {
		return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("execution-control permit has no release")}
	}
	if state != storage.ExecutionStateRunning {
		if releaseErr := release(); releaseErr != nil {
			return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("release halted placement permit: %w", releaseErr)}
		}
		return nil, ErrExecutionHalted
	}
	response, placementErr := m.placeBracketOrder(ctx, req)
	if releaseErr := release(); releaseErr != nil && placementErr == nil {
		return response, &ExecutionDurabilityError{Cause: fmt.Errorf("release placement permit: %w", releaseErr)}
	}
	return response, placementErr
}

func (m *Manager) placeBracketOrder(ctx context.Context, req *PlaceBracketRequest) (*PlaceBracketResponse, error) {
	// Validate request
	if err := m.validateBracketRequest(req); err != nil {
		return nil, fmt.Errorf("invalid bracket request: %w", err)
	}
	if req.IsFutures && m.futuresClient == nil {
		return nil, fmt.Errorf("futures exchange client is not configured")
	}
	if !req.IsFutures && m.spotClient == nil {
		return nil, fmt.Errorf("spot exchange client is not configured")
	}
	if m.requireDurableStore && m.bracketStore == nil {
		return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("bracket store is not configured")}
	}

	if m.bracketStore == nil && req.ClientOrderIDs != nil && req.ClientOrderIDs.Main != "" {
		// Check-and-reserve under one write lock: with a read-lock check two
		// concurrent identical requests both miss and both POST to Binance.
		m.mu.Lock()
		bracketID, exists := m.ordersByClient[req.ClientOrderIDs.Main]
		var existing *BracketOrder
		if exists {
			existing = m.orders[bracketID]
		} else {
			m.ordersByClient[req.ClientOrderIDs.Main] = ""
		}
		m.mu.Unlock()

		if exists && existing == nil {
			return nil, fmt.Errorf("bracket for client order id %s is being placed", req.ClientOrderIDs.Main)
		}

		if !exists {
			// Release the reservation on any failure path; success overwrites
			// the placeholder with the real bracket id.
			mainID := req.ClientOrderIDs.Main
			defer func() {
				m.mu.Lock()
				if id, ok := m.ordersByClient[mainID]; ok && id == "" {
					delete(m.ordersByClient, mainID)
				}
				m.mu.Unlock()
			}()
		}

		if exists && existing != nil {
			return &PlaceBracketResponse{
				BracketOrderID:     bracketID,
				ClientOrderIDs:     existing.ClientOrderIDs,
				Symbol:             existing.Symbol,
				Side:               existing.Side,
				Quantity:           existing.Quantity,
				StopLossLimitPrice: existing.StopLossLimitPrice,
				CreatedAt:          existing.CreatedAt,
				Errors:             []string{},
			}, nil
		}
	}

	// Select client
	client := m.spotClient
	orderType := OrderTypeSpot
	if req.IsFutures {
		client = m.futuresClient
		orderType = OrderTypeFutures
	}

	// Round prices and quantities BEFORE reserving: the durable record is
	// what the leg armer later POSTs from, so it must hold exchange-valid
	// (tick-aligned) values or deferred legs get PRICE_FILTER-rejected at
	// the exact moment a position opens.
	roundedQty, err := client.RoundQuantity(ctx, req.Symbol, req.Quantity)
	if err != nil {
		return nil, fmt.Errorf("failed to round quantity: %w", err)
	}
	req.Quantity = roundedQty

	if !req.EntryPrice.IsZero() {
		roundedPrice, err := client.RoundPrice(ctx, req.Symbol, req.EntryPrice)
		if err != nil {
			return nil, fmt.Errorf("failed to round entry price: %w", err)
		}
		req.EntryPrice = roundedPrice
	}

	// Round TP away from entry and SL away from entry so tick rounding can
	// never collapse the validated TP > entry > SL (or mirrored) relation.
	tpDir, slDir := binance.RoundUp, binance.RoundDown
	if req.Side == "SELL" {
		tpDir, slDir = binance.RoundDown, binance.RoundUp
	}
	for i, tp := range req.TakeProfitPrices {
		rounded, err := client.RoundPriceDirection(ctx, req.Symbol, tp, tpDir)
		if err != nil {
			return nil, fmt.Errorf("failed to round TP price %d: %w", i, err)
		}
		req.TakeProfitPrices[i] = rounded
	}

	roundedSL, err := client.RoundPriceDirection(ctx, req.Symbol, req.StopLossPrice, slDir)
	if err != nil {
		return nil, fmt.Errorf("failed to round SL price: %w", err)
	}
	req.StopLossPrice = roundedSL

	// Validate notional
	if err := client.ValidateNotional(ctx, req.Symbol, req.EntryPrice, req.Quantity); err != nil {
		return nil, fmt.Errorf("notional validation failed: %w", err)
	}

	// Durable check-and-reserve: survives restarts, and on replay the entry
	// is verified against the exchange so it is adopted, never re-POSTed.
	var reservedBracketID uuid.UUID
	var adoptedEntry *binance.OrderResponse
	legsDeferred := m.futuresLegsDeferred(req) || m.spotLegsDeferred(req)
	if m.bracketStore != nil && req.ClientOrderIDs != nil && req.ClientOrderIDs.Main != "" {
		record, inserted, reserveErr := m.bracketStore.Reserve(ctx, bracketRecordFromRequest(req, legsDeferred))
		switch {
		case reserveErr != nil:
			return nil, &ExecutionDurabilityError{Cause: fmt.Errorf("bracket reservation failed: %w", reserveErr)}
		case inserted:
			reservedBracketID = record.BracketID
		default:
			if divergeErr := validateReplayMatchesReservation(record, req); divergeErr != nil {
				return nil, divergeErr
			}
			reservedBracketID = record.BracketID
			entry, replayErr := m.replayEntryState(ctx, client, req.Symbol, record.EntryClientOrderID)
			if replayErr != nil {
				return nil, replayErr
			}
			adoptedEntry = entry
			if adoptedEntry != nil && req.IsFutures &&
				(isTerminalOrderStatus(normalizeOrderStatus(adoptedEntry.Status)) ||
					adoptedEntry.ExecutedQty.IsPositive()) {
				// The futures fill event was consumed (or lost) in a previous
				// process life and will never arrive again — place exit legs
				// now. A position exists, so ReduceOnly cannot -2022.
				// Spot stays deferred: its trigger is the polling watcher (no
				// event to lose), and the synchronous spot path would
				// double-reserve the base asset and fail closed by
				// market-selling a healthy position.
				legsDeferred = false
			}
		}
	}

	// Generate bracket order ID (reuse the durable reservation's id so the
	// in-memory bracket and the brackets row stay correlated)
	bracketID := uuid.New().String()
	if reservedBracketID != uuid.Nil {
		bracketID = reservedBracketID.String()
	}

	// Create bracket order
	bracket := &BracketOrder{
		ID:               bracketID,
		Symbol:           req.Symbol,
		Type:             orderType,
		Side:             req.Side,
		Quantity:         req.Quantity,
		EntryPrice:       req.EntryPrice,
		TakeProfitPrices: req.TakeProfitPrices,
		StopLossPrice:    req.StopLossPrice,
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
	}

	// Pre-check algo order count to avoid Binance MAX_NUM_ALGO_ORDERS rejection.
	// Binance allows 5 algo orders per symbol. A synchronous bracket needs 1
	// SL slot; deferred spot exits need one STOP_LOSS_LIMIT per OCO slice.
	requiredAlgoSlots := 1
	if legsDeferred && !req.IsFutures && len(req.TakeProfitPrices) > 1 {
		requiredAlgoSlots = len(req.TakeProfitPrices)
	}
	algoCount, algoErr := countAlgoOrders(ctx, client, req.Symbol)
	if algoErr != nil {
		m.logger.Warn().Err(algoErr).Str("symbol", req.Symbol).
			Msg("Algo order count check failed; proceeding with placement")
	} else if algoCount+requiredAlgoSlots > 5 {
		return nil, fmt.Errorf("too many open algo orders for %s: %d/5 with %d slots needed",
			req.Symbol, algoCount, requiredAlgoSlots)
	}

	// Place the bracket orders
	response := &PlaceBracketResponse{
		BracketOrderID: bracketID,
		Symbol:         req.Symbol,
		Side:           req.Side,
		Quantity:       req.Quantity,
		CreatedAt:      bracket.CreatedAt,
		Errors:         []string{},
	}

	var placement *bracketPlacementResult
	if req.IsFutures {
		placement, err = m.placeFuturesBracket(ctx, client, req, bracketID, adoptedEntry, legsDeferred)
	} else {
		placement, err = m.placeSpotBracket(ctx, client, req, bracketID, adoptedEntry, legsDeferred)
	}
	response.LegsPendingTrigger = legsDeferred && err == nil
	if placement != nil {
		bracket.ClientOrderIDs = placement.IDs
		bracket.StopLossLimitPrice = placement.StopLossLimitPrice
	}

	response.ClientOrderIDs = bracket.ClientOrderIDs
	response.StopLossLimitPrice = bracket.StopLossLimitPrice

	// Handle bracket order errors
	var criticalPlacementErr error
	if err != nil {
		if bracketErr, ok := err.(*BracketOrderError); ok {
			// Check if main order failed (critical error)
			if bracketErr.HasCriticalError() {
				criticalPlacementErr = fmt.Errorf("failed to place bracket order: %w", err)
			}
			// Main order succeeded but some orders failed
			response.PartialFailure = true
			for _, orderErr := range bracketErr.Errors {
				response.Errors = append(response.Errors, fmt.Sprintf("%s: %v", orderErr.OrderType, orderErr.Error))
			}
		} else {
			// Non-bracket error
			return nil, fmt.Errorf("failed to place bracket order: %w", err)
		}
	}

	if persistErr := m.persistPlacementOutcome(
		ctx,
		reservedBracketID,
		placement,
		criticalPlacementErr != nil,
		legsDeferred,
	); persistErr != nil {
		return response, &ExecutionDurabilityError{Cause: persistErr}
	}

	// Store order (only store successfully placed order IDs)
	m.mu.Lock()
	m.orders[bracketID] = bracket
	if bracket.ClientOrderIDs.Main != "" {
		m.ordersByClient[bracket.ClientOrderIDs.Main] = bracketID
	}
	for _, tpID := range bracket.ClientOrderIDs.TakeProfits {
		if tpID != "" {
			m.ordersByClient[tpID] = bracketID
		}
	}
	if bracket.ClientOrderIDs.StopLoss != "" {
		m.ordersByClient[bracket.ClientOrderIDs.StopLoss] = bracketID
	}
	m.mu.Unlock()

	// Emit order update
	venue := "SPOT"
	if req.IsFutures {
		venue = "USD_M"
	}

	if placement != nil && placement.Main != nil {
		initialUpdate := &OrderUpdate{
			EventType:        "order_update.v1",
			Venue:            venue,
			Symbol:           req.Symbol,
			OrderID:          placement.Main.OrderID,
			ClientOrderID:    bracket.ClientOrderIDs.Main,
			Status:           normalizeOrderStatus(placement.Main.Status),
			Side:             placement.Main.Side,
			OrderType:        placement.Main.Type,
			Price:            initialOrderUpdatePrice(req, placement.Main),
			Quantity:         orderUpdateQuantity(req.Quantity, placement.Main.OrigQty),
			ExecutedQty:      placement.Main.ExecutedQty,
			AverageFillPrice: placement.Main.AverageFillPrice,
			UpdateTime:       orderUpdateTimeFromMillis(placement.Main.TransactTime),
		}
		response.SpotExecutionSnapshots = append(response.SpotExecutionSnapshots, spotExecutionSnapshotFromOrderResponse(initialUpdate, placement.Main))
		if !m.requireDurableStore {
			m.emitOrderUpdateWithLogging(ctx, initialUpdate)
		}

		if !req.IsFutures && m.spotReconciler != nil {
			m.trackSpotPlacementLegs(placement)
		}
	}
	if !req.IsFutures && placement != nil && placement.FailsafeClose != nil {
		closeUpdate := &OrderUpdate{
			EventType:        "order_update.v1",
			Venue:            "SPOT",
			Symbol:           placement.FailsafeClose.Symbol,
			OrderID:          placement.FailsafeClose.OrderID,
			ClientOrderID:    placement.FailsafeClose.ClientOrderID,
			Status:           normalizeOrderStatus(placement.FailsafeClose.Status),
			Side:             placement.FailsafeClose.Side,
			OrderType:        placement.FailsafeClose.Type,
			Price:            placement.FailsafeClose.Price,
			Quantity:         orderUpdateQuantity(req.Quantity, placement.FailsafeClose.OrigQty),
			ExecutedQty:      placement.FailsafeClose.ExecutedQty,
			AverageFillPrice: placement.FailsafeClose.AverageFillPrice,
			UpdateTime:       orderUpdateTimeFromMillis(placement.FailsafeClose.TransactTime),
		}
		response.SpotExecutionSnapshots = append(response.SpotExecutionSnapshots, spotExecutionSnapshotFromOrderResponse(closeUpdate, placement.FailsafeClose))
		if !m.requireDurableStore {
			m.emitOrderUpdateWithLogging(ctx, closeUpdate)
		}
	}

	return response, criticalPlacementErr
}

// CancelOrder cancels an order
func (m *Manager) CancelOrder(ctx context.Context, req *CancelRequest) error {
	if req.Symbol == "" {
		return fmt.Errorf("symbol is required")
	}

	// For simplicity, try spot first, then futures.
	var (
		err   error
		venue string
	)
	if req.OrderID > 0 {
		if m.spotClient != nil {
			_, err = m.spotClient.CancelOrder(ctx, req.Symbol, req.OrderID)
			if err == nil {
				venue = "SPOT"
			}
		} else {
			err = fmt.Errorf("spot client not configured")
		}
		if err != nil && m.futuresClient != nil {
			// Try futures
			_, err = m.futuresClient.CancelOrder(ctx, req.Symbol, req.OrderID)
			if err == nil {
				venue = "USD_M"
			}
		}
	} else {
		return fmt.Errorf("order ID is required")
	}

	if err == nil {
		update := &OrderUpdate{
			EventType:     "order_update.v1",
			Venue:         venue,
			Symbol:        req.Symbol,
			OrderID:       req.OrderID,
			ClientOrderID: req.ClientOrderID,
			Status:        "CANCELED",
			UpdateTime:    time.Now(),
			Reason:        "User requested cancellation",
		}
		if m.eventEmitter == nil {
			if m.requireDurableStore {
				return &ExecutionDurabilityError{Cause: fmt.Errorf("order update outbox is not configured")}
			}
		} else if emitErr := m.eventEmitter.EmitOrderUpdate(ctx, update); emitErr != nil {
			return &ExecutionDurabilityError{Cause: fmt.Errorf("persist cancellation update: %w", emitErr)}
		}
	}

	return err
}

// validateBracketRequest validates bracket order request
func (m *Manager) validateBracketRequest(req *PlaceBracketRequest) error {
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return fmt.Errorf("idempotency_key is required")
	}
	if len(req.IdempotencyKey) > 128 {
		return fmt.Errorf("idempotency_key too long: %d", len(req.IdempotencyKey))
	}
	if req.Symbol == "" {
		return fmt.Errorf("symbol is required")
	}
	if req.Side != "BUY" && req.Side != "SELL" {
		return fmt.Errorf("invalid side: %s", req.Side)
	}
	if req.Quantity.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("quantity must be positive")
	}
	if len(req.TakeProfitPrices) == 0 {
		return fmt.Errorf("at least one take profit price is required")
	}
	if req.StopLossPrice.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("stop loss price must be positive")
	}

	if req.ClientOrderIDs == nil {
		return fmt.Errorf("client_order_ids is required")
	}
	if req.ClientOrderIDs != nil {
		if req.ClientOrderIDs.Main == "" {
			return fmt.Errorf("client_order_ids.main is required")
		}
		if req.ClientOrderIDs.StopLoss == "" {
			return fmt.Errorf("client_order_ids.stop_loss is required")
		}
		if len(req.ClientOrderIDs.TakeProfits) != len(req.TakeProfitPrices) {
			return fmt.Errorf("client_order_ids.take_profits count must match take_profit_prices")
		}

		all := append([]string{req.ClientOrderIDs.Main, req.ClientOrderIDs.StopLoss}, req.ClientOrderIDs.TakeProfits...)
		seen := make(map[string]struct{}, len(all))
		for _, id := range all {
			if id == "" {
				return fmt.Errorf("client_order_ids values must be non-empty")
			}
			if len(id) > 36 {
				return fmt.Errorf("client_order_id too long: %d", len(id))
			}
			if _, ok := seen[id]; ok {
				return fmt.Errorf("duplicate client_order_id: %s", id)
			}
			seen[id] = struct{}{}
		}
	}

	// Validate price relationships
	if req.Side == "BUY" {
		// For buy orders: SL < entry < TP
		if !req.EntryPrice.IsZero() && req.StopLossPrice.GreaterThanOrEqual(req.EntryPrice) {
			return fmt.Errorf("stop loss must be below entry for buy orders")
		}
		for i, tp := range req.TakeProfitPrices {
			if !req.EntryPrice.IsZero() && tp.LessThanOrEqual(req.EntryPrice) {
				return fmt.Errorf("take profit %d must be above entry for buy orders", i+1)
			}
		}
	} else {
		// For sell orders: TP < entry < SL
		if !req.EntryPrice.IsZero() && req.StopLossPrice.LessThanOrEqual(req.EntryPrice) {
			return fmt.Errorf("stop loss must be above entry for sell orders")
		}
		for i, tp := range req.TakeProfitPrices {
			if !req.EntryPrice.IsZero() && tp.GreaterThanOrEqual(req.EntryPrice) {
				return fmt.Errorf("take profit %d must be below entry for sell orders", i+1)
			}
		}
	}

	return nil
}

// generateClientOrderID generates a unique client order ID that fits within
// Binance's 36-character limit: ^[a-zA-Z0-9-_]{1,36}$
// Format: {bracket8}_{suffix4}_{seq6hex}_{nano10hex}  = 8+1+4+1+6+1+10 = 31 max.
func (m *Manager) generateClientOrderID(bracketID, orderType string) string {
	suffix := orderType
	if len(suffix) > 4 {
		suffix = suffix[:4]
	}
	seq := clientOrderIDSeq.Add(1)
	nano := uint64(time.Now().UnixNano())
	return fmt.Sprintf("%s_%s_%06x_%010x", bracketID[:8], suffix, seq%0xFFFFFF, nano%0xFFFFFFFFFF)
}

// algoOrderTypes are Binance order types that count towards the MAX_NUM_ALGO_ORDERS limit.
var algoOrderTypes = map[string]bool{
	"STOP_LOSS":         true,
	"STOP_LOSS_LIMIT":   true,
	"TAKE_PROFIT":       true,
	"TAKE_PROFIT_LIMIT": true,
}

// countAlgoOrders returns the number of open algo orders for the given symbol.
func countAlgoOrders(ctx context.Context, client *binance.Client, symbol string) (int, error) {
	orders, err := client.GetOpenOrders(ctx, symbol)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, o := range orders {
		if algoOrderTypes[o.Type] {
			count++
		}
	}
	return count, nil
}

// emitOrderUpdateWithLogging emits an order update and logs any errors.
// This ensures event emission failures are observable while not failing the order operation.
func (m *Manager) emitOrderUpdateWithLogging(ctx context.Context, update *OrderUpdate) {
	if m.eventEmitter == nil || update == nil {
		return
	}
	if err := m.eventEmitter.EmitOrderUpdate(ctx, update); err != nil {
		m.logger.Error().
			Err(err).
			Str("symbol", update.Symbol).
			Str("client_order_id", update.ClientOrderID).
			Str("event_type", update.EventType).
			Str("status", update.Status).
			Msg("failed to emit order update event")
	}
}

func initialOrderUpdatePrice(req *PlaceBracketRequest, response *binance.OrderResponse) decimal.Decimal {
	if response == nil {
		if req == nil {
			return decimal.Zero
		}
		return req.EntryPrice
	}

	if response.Price.GreaterThan(decimal.Zero) {
		return response.Price
	}
	if req != nil {
		return req.EntryPrice
	}
	return decimal.Zero
}

func spotExecutionSnapshotFromOrderResponse(update *OrderUpdate, response *binance.OrderResponse) SpotExecutionSnapshot {
	if update == nil || response == nil {
		return SpotExecutionSnapshot{}
	}

	snapshot := SpotExecutionSnapshot{
		Symbol:        response.Symbol,
		OrderID:       response.OrderID,
		ClientOrderID: response.ClientOrderID,
		Side:          response.Side,
		OrderType:     response.Type,
		Price:         update.Price,
		Quantity:      update.Quantity,
		ExecutedQty:   response.ExecutedQty,
		Status:        update.Status,
		UpdateTime:    update.UpdateTime,
	}
	if len(response.Fills) == 0 {
		return snapshot
	}

	snapshot.Trades = make([]SpotExecutionTrade, 0, len(response.Fills))
	for _, fill := range response.Fills {
		snapshot.Trades = append(snapshot.Trades, SpotExecutionTrade{
			TradeID:         fill.TradeID,
			Price:           fill.Price,
			Quantity:        fill.Qty,
			Commission:      fill.Commission,
			CommissionAsset: fill.CommissionAsset,
			Time:            update.UpdateTime,
		})
	}
	return snapshot
}

func orderUpdateQuantity(fallback, quantity decimal.Decimal) decimal.Decimal {
	if quantity.GreaterThan(decimal.Zero) {
		return quantity
	}
	return fallback
}
