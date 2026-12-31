package orders

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"router/internal/binance"
	"router/internal/rest"
	"router/internal/storage"
)

const (
	ErrCodeExecutionAmbiguous             = "EXECUTION_AMBIGUOUS"
	ErrCodeExecutionPendingReconciliation = "EXECUTION_PENDING_RECONCILIATION"
	ErrCodeExecutionDurabilityUnavailable = "EXECUTION_DURABILITY_UNAVAILABLE"
)

var (
	validClientOrderIDPattern      = regexp.MustCompile(`^[a-zA-Z0-9-_]{1,36}$`)
	singleOrderInFlightPollDelay   = 25 * time.Millisecond
	singleOrderInFlightWaitTimeout = 2 * time.Second
)

// SingleOrderDurabilityError signals an uncertain or incomplete execution/durability
// outcome (HTTP 503) with a machine-readable error code.
type SingleOrderDurabilityError struct {
	Code  string
	Cause error
}

func (e *SingleOrderDurabilityError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %v", e.Code, e.Cause)
	}
	return fmt.Sprintf("%v: %v", ErrExecutionDurabilityUnavailable, e.Cause)
}

func (e *SingleOrderDurabilityError) Unwrap() error {
	return ErrExecutionDurabilityUnavailable
}

type SingleOrderStore interface {
	ClientOrderIDExistsInOrdersOrBrackets(ctx context.Context, venue, clientOrderID string) (bool, error)
	DecisionExists(ctx context.Context, decisionID uuid.UUID) (bool, error)
	GetByClientOrderID(ctx context.Context, venue, clientOrderID string) (*storage.SingleOrderReservation, bool, error)
	Reserve(ctx context.Context, rec storage.SingleOrderReservation) (*storage.SingleOrderReservation, bool, error)
	ClaimSubmitting(ctx context.Context, reservationID uuid.UUID, roundedQty decimal.Decimal) (bool, error)
	MarkAmbiguous(ctx context.Context, reservationID uuid.UUID, reason string) error
	MarkAcknowledged(ctx context.Context, reservationID uuid.UUID, exchangeOrderID int64, observedAt time.Time) error
	MarkRejectedIfPrepared(ctx context.Context, reservationID uuid.UUID, reason string) (bool, error)
	MarkRejected(ctx context.Context, reservationID uuid.UUID, expectedExchangeOrderID *int64, reason string) (bool, error)
	ListRecoverable(ctx context.Context) ([]storage.SingleOrderReservation, error)
}

type CompleteSingleOrderParams struct {
	ReservationID   uuid.UUID
	Request         PlaceOrderRequest
	RoundedQuantity decimal.Decimal
	DecisionID      *uuid.UUID
	Snapshot        SpotExecutionSnapshot
	Response        PlaceOrderResponse
	ResponsePayload json.RawMessage
	OrderUpdate     OrderUpdate
	ObservedAt      time.Time
}

type SingleOrderCompleter interface {
	CompleteSingleOrder(ctx context.Context, params CompleteSingleOrderParams) (json.RawMessage, error)
}

func validateSingleOrderRequest(req *PlaceOrderRequest) (*uuid.UUID, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	if req.IsFutures {
		return nil, fmt.Errorf("single-order /place_order supports Spot orders only (is_futures must be false)")
	}
	req.ClientOrderID = strings.TrimSpace(req.ClientOrderID)
	if !validClientOrderIDPattern.MatchString(req.ClientOrderID) {
		return nil, fmt.Errorf("client_order_id must match ^[a-zA-Z0-9-_]{1,36}$")
	}
	req.Symbol = strings.ToUpper(strings.TrimSpace(req.Symbol))
	if req.Symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	req.Side = strings.ToUpper(strings.TrimSpace(req.Side))
	if req.Side != "BUY" && req.Side != "SELL" {
		return nil, fmt.Errorf("invalid side: %s", req.Side)
	}
	req.Type = strings.ToUpper(strings.TrimSpace(req.Type))
	if req.Type != "MARKET" {
		return nil, fmt.Errorf("single-order /place_order supports MARKET orders only (got %s)", req.Type)
	}
	if !req.Quantity.IsPositive() {
		return nil, fmt.Errorf("quantity must be positive")
	}
	if !req.ReferencePrice.IsPositive() {
		return nil, fmt.Errorf("reference_price must be positive")
	}

	var decisionID *uuid.UUID
	if req.Metadata != nil {
		if rawDecision, exists := req.Metadata["decision_id"]; exists && rawDecision != nil {
			strDecision, ok := rawDecision.(string)
			if !ok || strings.TrimSpace(strDecision) == "" {
				return nil, fmt.Errorf("metadata.decision_id must be a valid UUID string")
			}
			parsed, err := uuid.Parse(strings.TrimSpace(strDecision))
			if err != nil {
				return nil, fmt.Errorf("invalid metadata.decision_id: %w", err)
			}
			decisionID = &parsed
		}
	}
	return decisionID, nil
}

func computeSingleOrderRequestHash(req *PlaceOrderRequest, decisionID *uuid.UUID) (string, json.RawMessage, error) {
	decStr := ""
	if decisionID != nil {
		decStr = decisionID.String()
	}
	var signalID, timeframe, expectedPrice string
	var zone any
	if req.Metadata != nil {
		if v, ok := req.Metadata["signal_id"].(string); ok {
			signalID = strings.TrimSpace(v)
		}
		if v, ok := req.Metadata["timeframe"].(string); ok {
			timeframe = strings.TrimSpace(v)
		}
		if v, ok := req.Metadata["expected_price"].(string); ok {
			expectedPrice = strings.TrimSpace(v)
		}
		if z, ok := req.Metadata["zone"]; ok {
			zone = z
		}
	}
	canonical := struct {
		Venue          string `json:"venue"`
		ClientOrderID  string `json:"client_order_id"`
		Symbol         string `json:"symbol"`
		Side           string `json:"side"`
		Type           string `json:"type"`
		Quantity       string `json:"quantity"`
		ReferencePrice string `json:"reference_price"`
		IsFutures      bool   `json:"is_futures"`
		DecisionID     string `json:"decision_id,omitempty"`
		SignalID       string `json:"signal_id,omitempty"`
		Timeframe      string `json:"timeframe,omitempty"`
		ExpectedPrice  string `json:"expected_price,omitempty"`
		Zone           any    `json:"zone,omitempty"`
	}{
		Venue:          "SPOT",
		ClientOrderID:  req.ClientOrderID,
		Symbol:         req.Symbol,
		Side:           req.Side,
		Type:           req.Type,
		Quantity:       req.Quantity.String(),
		ReferencePrice: req.ReferencePrice.String(),
		IsFutures:      req.IsFutures,
		DecisionID:     decStr,
		SignalID:       signalID,
		Timeframe:      timeframe,
		ExpectedPrice:  expectedPrice,
		Zone:           zone,
	}
	canonicalBytes, err := json.Marshal(canonical)
	if err != nil {
		return "", nil, fmt.Errorf("marshal canonical request: %w", err)
	}
	sum := sha256.Sum256(canonicalBytes)
	payloadBytes, err := json.Marshal(req)
	if err != nil {
		return "", nil, fmt.Errorf("marshal request payload: %w", err)
	}
	return hex.EncodeToString(sum[:]), payloadBytes, nil
}

func normalizeSingleOrderStatus(status string) string {
	return storage.NormalizeOrderStatusForDB(status)
}

func isAmbiguousSingleOrderSubmitErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, rest.ErrAmbiguousSubmit) ||
		errors.Is(err, errRetryDisallowedForInstant) ||
		rest.IsAmbiguousBinanceError(err) ||
		rest.IsDuplicateClientOrderID(err) {
		return true
	}
	var binanceErr *rest.BinanceError
	if errors.As(err, &binanceErr) {
		// Definite exchange client/order rejection (e.g. -2010, -1013, -1021, -2015, -1003).
		return binanceErr.IsAmbiguous()
	}
	// Unknown transport/client error after POST attempt fails closed as ambiguous.
	return true
}

func validateExchangeOrderIdentity(
	req *PlaceOrderRequest,
	authorizedQty decimal.Decimal,
	existingExchangeOrderID *int64,
	orderResp *binance.OrderResponse,
) error {
	if req == nil || orderResp == nil {
		return fmt.Errorf("request and order response are required")
	}
	if orderResp.OrderID <= 0 {
		return fmt.Errorf("exchange order_id must be positive")
	}
	if existingExchangeOrderID != nil && *existingExchangeOrderID > 0 && *existingExchangeOrderID != orderResp.OrderID {
		return fmt.Errorf(
			"exchange order_id mismatch: got %d want immutable %d",
			orderResp.OrderID, *existingExchangeOrderID,
		)
	}
	if !strings.EqualFold(orderResp.Symbol, req.Symbol) {
		return fmt.Errorf(
			"order response symbol mismatch: got %s want %s", orderResp.Symbol, req.Symbol,
		)
	}
	if orderResp.ClientOrderID != req.ClientOrderID {
		return fmt.Errorf(
			"order response client_order_id mismatch: got %s want %s", orderResp.ClientOrderID, req.ClientOrderID,
		)
	}
	if !strings.EqualFold(orderResp.Side, req.Side) {
		return fmt.Errorf(
			"order response side mismatch: got %s want %s", orderResp.Side, req.Side,
		)
	}
	if !strings.EqualFold(strings.TrimSpace(orderResp.Type), "MARKET") {
		return fmt.Errorf(
			"order response type must be MARKET (got %q)", orderResp.Type,
		)
	}
	if orderResp.ExecutedQty.IsNegative() {
		return fmt.Errorf("order response executed_qty cannot be negative: %s", orderResp.ExecutedQty)
	}
	if !orderResp.ExecutedQty.IsPositive() && len(orderResp.Fills) > 0 {
		return fmt.Errorf(
			"contradictory order response: non-positive executed_qty=%s with %d fill(s)",
			orderResp.ExecutedQty, len(orderResp.Fills),
		)
	}
	if authorizedQty.IsPositive() {
		if !orderResp.OrigQty.IsPositive() || !orderResp.OrigQty.Equal(authorizedQty) {
			return fmt.Errorf(
				"order response orig_qty mismatch: got %s want %s",
				orderResp.OrigQty, authorizedQty,
			)
		}
		if orderResp.ExecutedQty.GreaterThan(authorizedQty) {
			return fmt.Errorf(
				"order response executed_qty %s exceeds authorized quantity %s",
				orderResp.ExecutedQty, authorizedQty,
			)
		}
	} else if !orderResp.OrigQty.IsPositive() {
		return fmt.Errorf("order response orig_qty must be positive: got %s", orderResp.OrigQty)
	}
	return nil
}

// resolveSpotExecutionEvidence validates exchange order identity and collects complete
// fill/trade evidence (using POST FULL fills when complete, else GetMyTrades).
// Returns (snapshot, complete=true, nil) only when status/quantity invariants hold and
// either ExecutedQty == 0 (for CANCELED/EXPIRED) or sum(trade.Qty) == ExecutedQty.
func resolveSpotExecutionEvidence(
	ctx context.Context,
	client *binance.Client,
	req *PlaceOrderRequest,
	orderResp *binance.OrderResponse,
) (SpotExecutionSnapshot, bool, error) {
	authorizedQty := decimal.Zero
	if req != nil {
		authorizedQty = req.Quantity
	}
	return resolveSpotExecutionEvidenceWithAuthorizedQty(ctx, client, req, authorizedQty, nil, orderResp)
}

func resolveSpotExecutionEvidenceWithAuthorizedQty(
	ctx context.Context,
	client *binance.Client,
	req *PlaceOrderRequest,
	authorizedQty decimal.Decimal,
	existingExchangeOrderID *int64,
	orderResp *binance.OrderResponse,
) (SpotExecutionSnapshot, bool, error) {
	if err := validateExchangeOrderIdentity(req, authorizedQty, existingExchangeOrderID, orderResp); err != nil {
		return SpotExecutionSnapshot{}, false, err
	}

	status := normalizeSingleOrderStatus(orderResp.Status)
	updateTime := orderUpdateTimeFromMillis(orderResp.TransactTime).UTC()
	qty := authorizedQty
	if !qty.IsPositive() && orderResp.OrigQty.IsPositive() {
		qty = orderResp.OrigQty
	}

	// Status-specific execution invariants.
	if status == "FILLED" {
		if !orderResp.ExecutedQty.IsPositive() {
			return SpotExecutionSnapshot{}, false, fmt.Errorf("FILLED order %d reported non-positive executed_qty=%s", orderResp.OrderID, orderResp.ExecutedQty)
		}
		if qty.IsPositive() && !orderResp.ExecutedQty.Equal(qty) {
			return SpotExecutionSnapshot{}, false, fmt.Errorf("FILLED order %d executed_qty=%s != authorized_qty=%s", orderResp.OrderID, orderResp.ExecutedQty, qty)
		}
	}

	snapshot := SpotExecutionSnapshot{
		Symbol:        req.Symbol,
		OrderID:       orderResp.OrderID,
		ClientOrderID: req.ClientOrderID,
		Side:          req.Side,
		OrderType:     "MARKET",
		Price:         orderResp.AverageFillPrice,
		Quantity:      qty,
		ExecutedQty:   orderResp.ExecutedQty,
		Status:        status,
		UpdateTime:    updateTime,
	}

	if !orderResp.ExecutedQty.IsPositive() {
		switch status {
		case "CANCELED", "EXPIRED":
			return snapshot, true, nil
		default:
			return snapshot, false, fmt.Errorf("zero executed_qty invalid for status %s", status)
		}
	}

	// First try complete POST newOrderRespType=FULL fills; any invalid/duplicate POST
	// fill falls back to authoritative GetMyTrades.
	if len(orderResp.Fills) > 0 {
		seenTradeIDs := make(map[int64]struct{}, len(orderResp.Fills))
		trades := make([]SpotExecutionTrade, 0, len(orderResp.Fills))
		totalQty := decimal.Zero
		totalQuote := decimal.Zero
		fillsValid := true
		for _, fill := range orderResp.Fills {
			if fill.TradeID <= 0 || !fill.Price.IsPositive() || !fill.Qty.IsPositive() || fill.Commission.IsNegative() {
				fillsValid = false
				break
			}
			if _, dup := seenTradeIDs[fill.TradeID]; dup {
				fillsValid = false
				break
			}
			seenTradeIDs[fill.TradeID] = struct{}{}
			trades = append(trades, SpotExecutionTrade{
				TradeID:         fill.TradeID,
				Price:           fill.Price,
				Quantity:        fill.Qty,
				Commission:      fill.Commission,
				CommissionAsset: fill.CommissionAsset,
				Time:            updateTime,
			})
			totalQty = totalQty.Add(fill.Qty)
			totalQuote = totalQuote.Add(fill.Price.Mul(fill.Qty))
		}
		if fillsValid && totalQty.Equal(orderResp.ExecutedQty) {
			snapshot.Trades = trades
			snapshot.Price = totalQuote.Div(totalQty).Round(8)
			return snapshot, true, nil
		}
	}

	// Fall back to GetMyTrades when FULL fills are missing, unusable, or incomplete.
	if client == nil {
		return SpotExecutionSnapshot{}, false, fmt.Errorf("spot client required to fetch trade evidence")
	}
	rawTrades, err := client.GetMyTrades(ctx, req.Symbol, orderResp.OrderID)
	if err != nil {
		return SpotExecutionSnapshot{}, false, fmt.Errorf("fetch spot trades for order %d: %w", orderResp.OrderID, err)
	}
	if len(rawTrades) == 0 {
		return snapshot, false, nil
	}

	expectBuyer := req.Side == "BUY"
	seenTradeIDs := make(map[int64]struct{}, len(rawTrades))
	trades := make([]SpotExecutionTrade, 0, len(rawTrades))
	totalQty := decimal.Zero
	totalQuote := decimal.Zero
	for _, trade := range rawTrades {
		if !strings.EqualFold(trade.Symbol, req.Symbol) {
			return SpotExecutionSnapshot{}, false, fmt.Errorf(
				"trade %d symbol mismatch: got %s want %s", trade.TradeID, trade.Symbol, req.Symbol,
			)
		}
		if trade.OrderID != orderResp.OrderID {
			return SpotExecutionSnapshot{}, false, fmt.Errorf(
				"trade %d foreign order_id: got %d want %d", trade.TradeID, trade.OrderID, orderResp.OrderID,
			)
		}
		if trade.IsBuyer != expectBuyer {
			return SpotExecutionSnapshot{}, false, fmt.Errorf(
				"trade %d side mismatch: isBuyer=%v want %v", trade.TradeID, trade.IsBuyer, expectBuyer,
			)
		}
		if trade.TradeID <= 0 || !trade.Price.IsPositive() || !trade.Qty.IsPositive() || trade.Commission.IsNegative() {
			return SpotExecutionSnapshot{}, false, fmt.Errorf("trade %d has invalid numeric fields", trade.TradeID)
		}
		if _, dup := seenTradeIDs[trade.TradeID]; dup {
			return SpotExecutionSnapshot{}, false, fmt.Errorf("duplicate trade_id %d in myTrades response", trade.TradeID)
		}
		seenTradeIDs[trade.TradeID] = struct{}{}

		tradeTime := trade.Time.UTC()
		if tradeTime.IsZero() {
			tradeTime = updateTime
		}
		trades = append(trades, SpotExecutionTrade{
			TradeID:         trade.TradeID,
			Price:           trade.Price,
			Quantity:        trade.Qty,
			Commission:      trade.Commission,
			CommissionAsset: trade.CommissionAsset,
			Time:            tradeTime,
		})
		totalQty = totalQty.Add(trade.Qty)
		totalQuote = totalQuote.Add(trade.Price.Mul(trade.Qty))
	}

	if !totalQty.Equal(orderResp.ExecutedQty) {
		return snapshot, false, nil
	}

	snapshot.Trades = trades
	snapshot.Price = totalQuote.Div(totalQty).Round(8)
	return snapshot, true, nil
}

// PlaceOrder places a bracketless single-leg Spot MARKET order with durable idempotency,
// execution gating, MARKET filter validation, ambiguity resolution, and atomic completion.
func (m *Manager) PlaceOrder(ctx context.Context, req *PlaceOrderRequest) (resp *PlaceOrderResponse, retErr error) {
	if req == nil {
		return nil, fmt.Errorf("invalid order request: request is required")
	}
	reqCopy := *req
	decisionID, err := validateSingleOrderRequest(&reqCopy)
	if err != nil {
		return nil, fmt.Errorf("invalid order request: %w", err)
	}
	if m.spotClient == nil {
		return nil, fmt.Errorf("spot exchange client is not configured")
	}
	if m.singleOrderStore == nil || m.singleOrderCompleter == nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("single-order durable store/completer is not configured"),
		}
	}

	reqHash, reqPayload, err := computeSingleOrderRequestHash(&reqCopy, decisionID)
	if err != nil {
		return nil, err
	}

	// Check immutable durable reservation BEFORE mutable exchange filter validation.
	existing, found, err := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", reqCopy.ClientOrderID)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("lookup single-order reservation: %w", err),
		}
	}
	if found {
		return m.handleExistingSingleOrder(ctx, &reqCopy, reqHash, decisionID, existing)
	}

	// Reject client_order_id already owned by existing orders or brackets before posting.
	collides, err := m.singleOrderStore.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", reqCopy.ClientOrderID)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("check client_order_id collision: %w", err),
		}
	}
	if collides {
		// Distinguish an external orders/brackets collision from a concurrent caller
		// that just created and completed this same single-order reservation.
		reloaded, reloadedFound, reloadErr := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", reqCopy.ClientOrderID)
		if reloadErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("reload single-order reservation after collision check: %w", reloadErr),
			}
		}
		if reloadedFound {
			return m.handleExistingSingleOrder(ctx, &reqCopy, reqHash, decisionID, reloaded)
		}
		return nil, &IdempotencyConflictError{IdempotencyKey: reqCopy.ClientOrderID}
	}

	// Validate referenced trading_decisions row exists before submitting to exchange.
	if decisionID != nil {
		decExists, decErr := m.singleOrderStore.DecisionExists(ctx, *decisionID)
		if decErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("verify decision_id: %w", decErr),
			}
		}
		if !decExists {
			return nil, fmt.Errorf("unknown metadata.decision_id: %s", decisionID.String())
		}
	}

	// Fresh submission: enforce ExecutionGate with defer release on all exit paths.
	releaseGate, err := m.acquireSingleOrderGate(ctx)
	if err != nil {
		return nil, err
	}
	releaseNow := func() error {
		if releaseGate == nil {
			return nil
		}
		fn := releaseGate
		releaseGate = nil
		return fn()
	}
	defer func() {
		if relErr := releaseNow(); relErr != nil && retErr == nil {
			resp = nil
			retErr = &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("release placement permit: %w", relErr),
			}
		}
	}()

	// Validate & prepare opaque token BEFORE Reserve/ClaimSubmitting so transient
	// exchangeInfo outages return 503 without burning client_order_id, filter
	// rejections return 400 cleanly, and submission performs zero second cache lookups.
	validatedOrder, err := m.spotClient.PrepareValidatedSpotMarketOrder(
		ctx,
		binance.SpotOrderRequest{
			Symbol:           reqCopy.Symbol,
			Side:             reqCopy.Side,
			Type:             "MARKET",
			Quantity:         reqCopy.Quantity,
			NewClientOrderID: reqCopy.ClientOrderID,
			NewOrderRespType: "FULL",
		},
		reqCopy.ReferencePrice,
	)
	if err != nil {
		if errors.Is(err, binance.ErrExchangeInfoUnavail) {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: err,
			}
		}
		return nil, fmt.Errorf("market order filter validation failed: %w", err)
	}
	roundedQty := validatedOrder.Quantity()

	reserved, inserted, err := m.singleOrderStore.Reserve(ctx, storage.SingleOrderReservation{
		Venue:           "SPOT",
		ClientOrderID:   reqCopy.ClientOrderID,
		RequestHash:     reqHash,
		RequestPayload:  reqPayload,
		Symbol:          reqCopy.Symbol,
		Side:            reqCopy.Side,
		OrderType:       reqCopy.Type,
		RoundedQuantity: roundedQty,
		ReferencePrice:  reqCopy.ReferencePrice,
		DecisionID:      decisionID,
		State:           storage.SingleOrderStatePrepared,
	})
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("reserve single order: %w", err),
		}
	}
	if !inserted {
		// Release placement permit BEFORE entering wait/reconciliation to avoid
		// holding or double-acquiring shared advisory locks across a halt.
		if relErr := releaseNow(); relErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("release placement permit before conflict handling: %w", relErr),
			}
		}
		return m.handleExistingSingleOrder(ctx, &reqCopy, reqHash, decisionID, reserved)
	}

	return m.submitPreparedSingleOrder(ctx, &reqCopy, reqHash, decisionID, reserved, validatedOrder, releaseNow)
}

func (m *Manager) acquireSingleOrderGate(ctx context.Context) (func() error, error) {
	if m.executionGate == nil {
		if m.requireDurableStore {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("execution control is not configured"),
			}
		}
		return nil, nil
	}
	state, release, err := m.executionGate.AcquirePlacement(ctx)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("execution-control permit failed: %w", err),
		}
	}
	if release == nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("execution-control permit has no release"),
		}
	}
	if state != storage.ExecutionStateRunning {
		if relErr := release(); relErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("release halted placement permit: %w", relErr),
			}
		}
		return nil, ErrExecutionHalted
	}
	return release, nil
}

func (m *Manager) submitPreparedSingleOrder(
	ctx context.Context,
	req *PlaceOrderRequest,
	reqHash string,
	decisionID *uuid.UUID,
	reserved *storage.SingleOrderReservation,
	validatedOrder binance.ValidatedSpotMarketOrder,
	releaseNow func() error,
) (*PlaceOrderResponse, error) {
	roundedQty := validatedOrder.Quantity()
	claimed, err := m.singleOrderStore.ClaimSubmitting(ctx, reserved.ReservationID, roundedQty)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("claim submitting reservation: %w", err),
		}
	}
	if !claimed {
		if releaseNow != nil {
			if relErr := releaseNow(); relErr != nil {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("release placement permit after claim miss: %w", relErr),
				}
			}
		}
		current, found, getErr := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", req.ClientOrderID)
		if getErr != nil || !found {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("reload single-order reservation after claim miss: %v", getErr),
			}
		}
		return m.handleExistingSingleOrder(ctx, req, reqHash, decisionID, current)
	}

	// Submit directly using the pre-validated token (zero second cache lookup, NEVER re-POST).
	orderResp, submitErr := m.spotClient.PlaceValidatedSpotMarketOrder(ctx, validatedOrder)
	if submitErr != nil {
		if isAmbiguousSingleOrderSubmitErr(submitErr) {
			adopted, queryErr := queryWithRepoll(ctx, m.spotClient, req.Symbol, req.ClientOrderID)
			if queryErr != nil {
				_ = m.singleOrderStore.MarkAmbiguous(ctx, reserved.ReservationID, submitErr.Error())
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionAmbiguous,
					Cause: fmt.Errorf("unresolved submit for %s (query failed: %v): %w", req.ClientOrderID, queryErr, submitErr),
				}
			}
			// Validate full exchange order identity BEFORE any state mutation.
			if idErr := validateExchangeOrderIdentity(req, roundedQty, nil, adopted); idErr != nil {
				_ = m.singleOrderStore.MarkAmbiguous(ctx, reserved.ReservationID, idErr.Error())
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionPendingReconciliation,
					Cause: fmt.Errorf("adopted order identity check failed: %w", idErr),
				}
			}
			adoptedStatus := normalizeSingleOrderStatus(adopted.Status)
			if adoptedStatus == "REJECTED" && !adopted.ExecutedQty.IsPositive() {
				return m.persistExchangeRejection(
					ctx,
					req,
					reserved.ReservationID,
					&adopted.OrderID,
					"exchange reported REJECTED with zero fills",
					nil,
					releaseNow,
				)
			}
			orderResp = adopted
		} else {
			return m.persistExchangeRejection(
				ctx,
				req,
				reserved.ReservationID,
				nil,
				submitErr.Error(),
				submitErr,
				releaseNow,
			)
		}
	}

	return completeExchangeSingleOrder(
		ctx,
		m.spotClient,
		m.singleOrderStore,
		m.singleOrderCompleter,
		reserved.ReservationID,
		nil,
		req,
		roundedQty,
		decisionID,
		orderResp,
		false,
	)
}

func (m *Manager) persistExchangeRejection(
	ctx context.Context,
	req *PlaceOrderRequest,
	reservationID uuid.UUID,
	expectedExchangeOrderID *int64,
	reason string,
	causeErr error,
	releaseNow func() error,
) (*PlaceOrderResponse, error) {
	rejected, rejErr := m.singleOrderStore.MarkRejected(ctx, reservationID, expectedExchangeOrderID, reason)
	if rejErr != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("persist single order rejection: %w", rejErr),
		}
	}
	if !rejected {
		if releaseNow != nil {
			if relErr := releaseNow(); relErr != nil {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("release placement permit after lost reject CAS: %w", relErr),
				}
			}
		}
		return reloadAfterLostRejectCAS(ctx, m.singleOrderStore, req.ClientOrderID)
	}
	if causeErr != nil {
		return nil, fmt.Errorf("failed to place spot order: %w", causeErr)
	}
	return nil, fmt.Errorf("order %s rejected on exchange", req.ClientOrderID)
}

func reloadAfterLostRejectCAS(
	ctx context.Context,
	store SingleOrderStore,
	clientOrderID string,
) (*PlaceOrderResponse, error) {
	current, found, getErr := store.GetByClientOrderID(ctx, "SPOT", clientOrderID)
	if getErr != nil || !found {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("reload single-order reservation after lost reject CAS: %v", getErr),
		}
	}
	switch current.State {
	case storage.SingleOrderStateCompleted:
		var saved PlaceOrderResponse
		if decErr := json.Unmarshal(current.ResponsePayload, &saved); decErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("decode completed reservation response: %w", decErr),
			}
		}
		saved.IdempotentReplay = true
		return &saved, nil
	case storage.SingleOrderStateRejected:
		msg := current.LastError
		if msg == "" {
			msg = "order previously rejected"
		}
		return nil, fmt.Errorf("order %s rejected: %s", clientOrderID, msg)
	default:
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("single order %s transitioned concurrently to %s", clientOrderID, current.State),
		}
	}
}

func (m *Manager) handleExistingSingleOrder(
	ctx context.Context,
	req *PlaceOrderRequest,
	reqHash string,
	decisionID *uuid.UUID,
	existing *storage.SingleOrderReservation,
) (resp *PlaceOrderResponse, retErr error) {
	if existing.RequestHash != reqHash {
		return nil, &IdempotencyConflictError{IdempotencyKey: req.ClientOrderID}
	}

	// Wait briefly if another caller currently owns an in-flight PREPARED/SUBMITTING reservation.
	if existing.State == storage.SingleOrderStatePrepared || existing.State == storage.SingleOrderStateSubmitting {
		deadline := time.Now().Add(singleOrderInFlightWaitTimeout)
		for time.Now().Before(deadline) {
			if ctx.Err() != nil {
				break
			}
			timer := time.NewTimer(singleOrderInFlightPollDelay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
			case <-timer.C:
			}
			refreshed, found, err := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", req.ClientOrderID)
			if err != nil || !found {
				break
			}
			existing = refreshed
			if existing.State != storage.SingleOrderStatePrepared && existing.State != storage.SingleOrderStateSubmitting {
				break
			}
		}
	}

	switch existing.State {
	case storage.SingleOrderStateCompleted:
		var saved PlaceOrderResponse
		if err := json.Unmarshal(existing.ResponsePayload, &saved); err != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("decode completed reservation response: %w", err),
			}
		}
		saved.IdempotentReplay = true
		return &saved, nil

	case storage.SingleOrderStateRejected:
		msg := existing.LastError
		if msg == "" {
			msg = "order previously rejected"
		}
		return nil, fmt.Errorf("order %s rejected: %s", req.ClientOrderID, msg)

	case storage.SingleOrderStatePrepared:
		// Previous owner likely crashed before ClaimSubmitting. Acquire gate and take over via CAS.
		releaseGate, err := m.acquireSingleOrderGate(ctx)
		if err != nil {
			return nil, err
		}
		releaseNow := func() error {
			if releaseGate == nil {
				return nil
			}
			fn := releaseGate
			releaseGate = nil
			return fn()
		}
		defer func() {
			if relErr := releaseNow(); relErr != nil && retErr == nil {
				resp = nil
				retErr = &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("release placement permit: %w", relErr),
				}
			}
		}()

		storedReq := reconstructStoredRequest(existing, req)
		effectiveDecisionID := existing.DecisionID
		if effectiveDecisionID == nil {
			effectiveDecisionID = decisionID
		}

		// Re-verify collision and decision preconditions before PREPARED takeover.
		collides, colErr := m.singleOrderStore.ClientOrderIDExistsInOrdersOrBrackets(ctx, "SPOT", storedReq.ClientOrderID)
		if colErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("check client_order_id collision on takeover: %w", colErr),
			}
		}
		if collides {
			// Distinguish an external collision from a concurrent worker that just
			// completed this same reservation into orders.
			current, found, getErr := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", storedReq.ClientOrderID)
			if getErr != nil || !found {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("reload reservation after takeover collision check: %v", getErr),
				}
			}
			if current.State != storage.SingleOrderStatePrepared {
				if relErr := releaseNow(); relErr != nil {
					return nil, &SingleOrderDurabilityError{
						Code:  ErrCodeExecutionDurabilityUnavailable,
						Cause: fmt.Errorf("release placement permit after concurrent completion: %w", relErr),
					}
				}
				return m.handleExistingSingleOrder(ctx, req, reqHash, decisionID, current)
			}
			return nil, &IdempotencyConflictError{IdempotencyKey: storedReq.ClientOrderID}
		}
		if effectiveDecisionID != nil {
			decExists, decErr := m.singleOrderStore.DecisionExists(ctx, *effectiveDecisionID)
			if decErr != nil {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("verify decision_id on takeover: %w", decErr),
				}
			}
			if !decExists {
				return nil, fmt.Errorf("unknown metadata.decision_id: %s", effectiveDecisionID.String())
			}
		}

		validatedOrder, valErr := m.spotClient.PrepareValidatedSpotMarketOrder(
			ctx,
			binance.SpotOrderRequest{
				Symbol:           storedReq.Symbol,
				Side:             storedReq.Side,
				Type:             "MARKET",
				Quantity:         storedReq.Quantity,
				NewClientOrderID: storedReq.ClientOrderID,
				NewOrderRespType: "FULL",
			},
			storedReq.ReferencePrice,
		)
		if valErr != nil {
			if errors.Is(valErr, binance.ErrExchangeInfoUnavail) {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: valErr,
				}
			}
			// Strictly conditional PREPARED -> REJECTED so we can never clobber a concurrent
			// caller that already transitioned this reservation to SUBMITTING.
			rejected, rejErr := m.singleOrderStore.MarkRejectedIfPrepared(ctx, existing.ReservationID, valErr.Error())
			if rejErr != nil {
				return nil, &SingleOrderDurabilityError{
					Code:  ErrCodeExecutionDurabilityUnavailable,
					Cause: fmt.Errorf("reject prepared reservation: %w", rejErr),
				}
			}
			if !rejected {
				if relErr := releaseNow(); relErr != nil {
					return nil, &SingleOrderDurabilityError{
						Code:  ErrCodeExecutionDurabilityUnavailable,
						Cause: fmt.Errorf("release placement permit after lost reject CAS: %w", relErr),
					}
				}
				reloaded, found, getErr := m.singleOrderStore.GetByClientOrderID(ctx, "SPOT", req.ClientOrderID)
				if getErr != nil || !found {
					return nil, &SingleOrderDurabilityError{
						Code:  ErrCodeExecutionDurabilityUnavailable,
						Cause: fmt.Errorf("reload reservation after lost reject CAS: %v", getErr),
					}
				}
				return m.handleExistingSingleOrder(ctx, req, reqHash, decisionID, reloaded)
			}
			return nil, fmt.Errorf("market order filter validation failed: %w", valErr)
		}

		return m.submitPreparedSingleOrder(ctx, &storedReq, reqHash, effectiveDecisionID, existing, validatedOrder, releaseNow)

	case storage.SingleOrderStateSubmitting, storage.SingleOrderStateAmbiguous, storage.SingleOrderStateAcknowledged:
		// Read-only reconciliation path using immutable stored request payload: NEVER re-POST.
		storedReq := reconstructStoredRequest(existing, req)
		return reconcileExistingSingleOrder(
			ctx,
			m.spotClient,
			m.singleOrderStore,
			m.singleOrderCompleter,
			&storedReq,
			existing,
			true,
		)

	default:
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("unknown single-order reservation state: %s", existing.State),
		}
	}
}

func reconstructStoredRequest(res *storage.SingleOrderReservation, fallback *PlaceOrderRequest) PlaceOrderRequest {
	var req PlaceOrderRequest
	if res != nil && len(res.RequestPayload) > 0 {
		if err := json.Unmarshal(res.RequestPayload, &req); err == nil && req.ClientOrderID != "" {
			req.Symbol = strings.ToUpper(strings.TrimSpace(req.Symbol))
			req.Side = strings.ToUpper(strings.TrimSpace(req.Side))
			req.Type = strings.ToUpper(strings.TrimSpace(req.Type))
			if req.Type == "" {
				req.Type = res.OrderType
			}
			return req
		}
	}
	if fallback != nil {
		return *fallback
	}
	if res != nil {
		return PlaceOrderRequest{
			ClientOrderID:  res.ClientOrderID,
			Symbol:         res.Symbol,
			Side:           res.Side,
			Type:           res.OrderType,
			Quantity:       res.RoundedQuantity,
			ReferencePrice: res.ReferencePrice,
		}
	}
	return PlaceOrderRequest{}
}

func reconcileExistingSingleOrder(
	ctx context.Context,
	spotClient *binance.Client,
	store SingleOrderStore,
	completer SingleOrderCompleter,
	req *PlaceOrderRequest,
	reservation *storage.SingleOrderReservation,
	idempotentReplay bool,
) (*PlaceOrderResponse, error) {
	if spotClient == nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("spot client unavailable for reconciliation"),
		}
	}
	orderResp, err := spotClient.GetOrderByClientID(ctx, reservation.Symbol, reservation.ClientOrderID)
	if err != nil {
		if reservation.State == storage.SingleOrderStateSubmitting {
			_ = store.MarkAmbiguous(ctx, reservation.ReservationID, err.Error())
		}
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionAmbiguous,
			Cause: fmt.Errorf("reconcile single order %s: %w", reservation.ClientOrderID, err),
		}
	}

	authorizedQty := reservation.RoundedQuantity
	if err := validateExchangeOrderIdentity(req, authorizedQty, reservation.ExchangeOrderID, orderResp); err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("reconcile order identity check failed: %w", err),
		}
	}

	status := normalizeSingleOrderStatus(orderResp.Status)
	if status == "REJECTED" && !orderResp.ExecutedQty.IsPositive() {
		rejected, rejErr := store.MarkRejected(ctx, reservation.ReservationID, &orderResp.OrderID, "exchange reported REJECTED with zero fills")
		if rejErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("persist exchange rejection: %w", rejErr),
			}
		}
		if !rejected {
			return reloadAfterLostRejectCAS(ctx, store, reservation.ClientOrderID)
		}
		return nil, fmt.Errorf("order %s rejected on exchange", reservation.ClientOrderID)
	}

	return completeExchangeSingleOrder(
		ctx,
		spotClient,
		store,
		completer,
		reservation.ReservationID,
		reservation.ExchangeOrderID,
		req,
		authorizedQty,
		reservation.DecisionID,
		orderResp,
		idempotentReplay,
	)
}

func completeExchangeSingleOrder(
	ctx context.Context,
	spotClient *binance.Client,
	store SingleOrderStore,
	completer SingleOrderCompleter,
	reservationID uuid.UUID,
	existingExchangeOrderID *int64,
	req *PlaceOrderRequest,
	authorizedQty decimal.Decimal,
	decisionID *uuid.UUID,
	orderResp *binance.OrderResponse,
	idempotentReplay bool,
) (*PlaceOrderResponse, error) {
	// Validate identity BEFORE mutating reservation state via MarkAcknowledged.
	if err := validateExchangeOrderIdentity(req, authorizedQty, existingExchangeOrderID, orderResp); err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("exchange order identity invalid: %w", err),
		}
	}

	status := normalizeSingleOrderStatus(orderResp.Status)
	observedAt := orderUpdateTimeFromMillis(orderResp.TransactTime).UTC()
	if err := store.MarkAcknowledged(ctx, reservationID, orderResp.OrderID, observedAt); err != nil {
		// If a concurrent worker already completed this exact exchange order, return
		// its stored immutable canonical response instead of surfacing a spurious error.
		if current, found, getErr := store.GetByClientOrderID(ctx, "SPOT", req.ClientOrderID); getErr == nil && found &&
			current.State == storage.SingleOrderStateCompleted &&
			current.ExchangeOrderID != nil && *current.ExchangeOrderID == orderResp.OrderID &&
			len(current.ResponsePayload) > 0 {
			var saved PlaceOrderResponse
			if decErr := json.Unmarshal(current.ResponsePayload, &saved); decErr == nil {
				saved.IdempotentReplay = idempotentReplay
				return &saved, nil
			}
		}
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("mark single order acknowledged: %w", err),
		}
	}

	if !isTerminalOrderStatus(status) {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("order %s is non-terminal (%s)", req.ClientOrderID, status),
		}
	}

	snapshot, complete, err := resolveSpotExecutionEvidenceWithAuthorizedQty(
		ctx,
		spotClient,
		req,
		authorizedQty,
		&orderResp.OrderID,
		orderResp,
	)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("resolve spot execution evidence: %w", err),
		}
	}
	if !complete {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionPendingReconciliation,
			Cause: fmt.Errorf("incomplete trade evidence for %s (executed_qty=%s)", req.ClientOrderID, orderResp.ExecutedQty),
		}
	}

	// Never inflate authorized quantity from response data.
	finalQty := authorizedQty
	if !finalQty.IsPositive() {
		finalQty = snapshot.Quantity
	}

	avgFillPrice := snapshot.Price
	if !avgFillPrice.IsPositive() && orderResp.AverageFillPrice.IsPositive() {
		avgFillPrice = orderResp.AverageFillPrice
	}

	storedResp := PlaceOrderResponse{
		OrderID:          orderResp.OrderID,
		ClientOrderID:    req.ClientOrderID,
		Symbol:           req.Symbol,
		Side:             req.Side,
		OrderType:        "MARKET",
		Status:           status,
		Quantity:         finalQty,
		ExecutedQty:      snapshot.ExecutedQty,
		AverageFillPrice: avgFillPrice,
		TransactTime:     observedAt,
		IdempotentReplay: false,
	}
	respPayload, err := json.Marshal(storedResp)
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("marshal single order response: %w", err),
		}
	}

	orderUpdate := OrderUpdate{
		EventType:        "order_update.v1",
		Venue:            "SPOT",
		Symbol:           req.Symbol,
		OrderID:          orderResp.OrderID,
		ClientOrderID:    req.ClientOrderID,
		Status:           status,
		Side:             req.Side,
		OrderType:        "MARKET",
		Price:            decimal.Zero,
		Quantity:         finalQty,
		ExecutedQty:      snapshot.ExecutedQty,
		AverageFillPrice: avgFillPrice,
		UpdateTime:       observedAt,
	}

	canonicalPayload, err := completer.CompleteSingleOrder(ctx, CompleteSingleOrderParams{
		ReservationID:   reservationID,
		Request:         *req,
		RoundedQuantity: finalQty,
		DecisionID:      decisionID,
		Snapshot:        snapshot,
		Response:        storedResp,
		ResponsePayload: respPayload,
		OrderUpdate:     orderUpdate,
		ObservedAt:      observedAt,
	})
	if err != nil {
		return nil, &SingleOrderDurabilityError{
			Code:  ErrCodeExecutionDurabilityUnavailable,
			Cause: fmt.Errorf("complete single order atomically: %w", err),
		}
	}

	finalResp := storedResp
	if len(canonicalPayload) > 0 {
		var canonicalResp PlaceOrderResponse
		if unmarshalErr := json.Unmarshal(canonicalPayload, &canonicalResp); unmarshalErr != nil {
			return nil, &SingleOrderDurabilityError{
				Code:  ErrCodeExecutionDurabilityUnavailable,
				Cause: fmt.Errorf("decode canonical completed response: %w", unmarshalErr),
			}
		}
		finalResp = canonicalResp
	}

	finalResp.IdempotentReplay = idempotentReplay
	return &finalResp, nil
}
