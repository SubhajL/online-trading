package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"router/internal/orders"
)

// OrderManager defines the interface for order management
type OrderManager interface {
	PlaceBracketOrder(ctx context.Context, req *orders.PlaceBracketRequest) (*orders.PlaceBracketResponse, error)
	PlaceOrder(ctx context.Context, req *orders.PlaceOrderRequest) (*orders.PlaceOrderResponse, error)
	CancelOrder(ctx context.Context, req *orders.CancelRequest) error
	CloseAllPositions(ctx context.Context, req *orders.CloseAllRequest) error
	CancelOpenOrders(ctx context.Context, req *orders.CancelOpenOrdersRequest) (*orders.CancelOpenOrdersResponse, error)
	ClosePositions(ctx context.Context, req *orders.ClosePositionsRequest) (*orders.ClosePositionsResponse, error)
}

// Handlers contains all HTTP handlers
type Handlers struct {
	orderManager       OrderManager
	intentPersister    IntentPersister
	executionPersister SpotExecutionPersister
	logger             zerolog.Logger
	executionEnv       string
	notReady           atomic.Bool
}

// SetExecutionEnv records the execution environment exposed on health responses.
func (h *Handlers) SetExecutionEnv(env string) {
	h.executionEnv = env
}

// SetReady gates /readyz: main flips it false while startup reconciliation
// runs and back true when the pass completes. Default is ready, so
// deployments without a reconciler are unaffected.
func (h *Handlers) SetReady(ready bool) {
	h.notReady.Store(!ready)
}

type SpotExecutionPersister interface {
	PersistSpotExecution(ctx context.Context, snapshot orders.SpotExecutionSnapshot) error
}

// NewHandlers creates new handlers instance
func NewHandlers(
	orderManager OrderManager,
	logger zerolog.Logger,
	intentPersister IntentPersister,
	executionPersister SpotExecutionPersister,
) *Handlers {
	return &Handlers{
		orderManager:       orderManager,
		intentPersister:    intentPersister,
		executionPersister: executionPersister,
		logger:             logger,
	}
}

// PlaceBracketHandler handles POST /place_bracket
func (h *Handlers) PlaceBracketHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for place_bracket")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.PlaceBracketRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode request body")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Set default order type if not provided
	if req.OrderType == "" {
		if req.EntryPrice.IsZero() {
			req.OrderType = "MARKET"
		} else {
			req.OrderType = "LIMIT"
		}
	}

	// Log the bracket order request details
	h.logger.Info().
		Str("symbol", req.Symbol).
		Str("side", req.Side).
		Str("order_type", req.OrderType).
		Str("quantity", req.Quantity.String()).
		Str("entry_price", req.EntryPrice.String()).
		Int("tp_count", len(req.TakeProfitPrices)).
		Str("sl_price", req.StopLossPrice.String()).
		Bool("is_futures", req.IsFutures).
		Msg("Processing bracket order request")

	resp, err := h.orderManager.PlaceBracketOrder(r.Context(), &req)
	if err != nil {
		if resp != nil {
			h.persistSpotPlacementArtifacts(r.Context(), req, *resp)
		}
		h.logger.Error().
			Err(err).
			Str("symbol", req.Symbol).
			Str("side", req.Side).
			Dur("duration", time.Since(start)).
			Msg("Failed to place bracket order")
		var idempotencyConflict *orders.IdempotencyConflictError
		if errors.As(err, &idempotencyConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		var durabilityError *orders.ExecutionDurabilityError
		if errors.As(err, &durabilityError) {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if errors.Is(err, orders.ErrExecutionHalted) {
			writeError(w, http.StatusLocked, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if resp.PartialFailure || len(resp.Errors) > 0 {
		h.logger.Error().
			Str("bracket_id", resp.BracketOrderID).
			Str("symbol", resp.Symbol).
			Str("side", resp.Side).
			Strs("errors", resp.Errors).
			Dur("duration", time.Since(start)).
			Msg("Router returned partial bracket placement")
		h.persistSpotPlacementArtifacts(r.Context(), req, *resp)
		writeJSON(w, http.StatusBadGateway, resp)
		return
	}

	h.logger.Info().
		Str("bracket_id", resp.BracketOrderID).
		Str("symbol", resp.Symbol).
		Str("side", resp.Side).
		Dur("duration", time.Since(start)).
		Msg("Bracket order placed successfully")

	h.persistSpotPlacementArtifacts(r.Context(), req, *resp)

	writeJSON(w, http.StatusOK, resp)
}

// PlaceOrderHandler handles POST /place_order for bracketless Spot MARKET orders.
// All durability writes commit atomically inside Manager.PlaceOrder; the handler
// performs zero secondary financial writes.
func (h *Handlers) PlaceOrderHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for place_order")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.PlaceOrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode place_order request body")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	h.logger.Info().
		Str("client_order_id", req.ClientOrderID).
		Str("symbol", req.Symbol).
		Str("side", req.Side).
		Str("type", req.Type).
		Str("quantity", req.Quantity.String()).
		Str("reference_price", req.ReferencePrice.String()).
		Bool("is_futures", req.IsFutures).
		Msg("Processing single order request")

	resp, err := h.orderManager.PlaceOrder(r.Context(), &req)
	if err != nil {
		h.logger.Error().
			Err(err).
			Str("client_order_id", req.ClientOrderID).
			Str("symbol", req.Symbol).
			Str("side", req.Side).
			Dur("duration", time.Since(start)).
			Msg("Failed to place single order")

		var idempotencyConflict *orders.IdempotencyConflictError
		if errors.As(err, &idempotencyConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": err.Error(),
				"code":  "IDEMPOTENCY_CONFLICT",
			})
			return
		}
		if errors.Is(err, orders.ErrExecutionHalted) {
			writeJSON(w, http.StatusLocked, map[string]string{
				"error": err.Error(),
				"code":  "EXECUTION_HALTED",
			})
			return
		}
		var singleDurabilityErr *orders.SingleOrderDurabilityError
		if errors.As(err, &singleDurabilityErr) {
			code := singleDurabilityErr.Code
			if code == "" {
				code = orders.ErrCodeExecutionDurabilityUnavailable
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": err.Error(),
				"code":  code,
			})
			return
		}
		var durabilityErr *orders.ExecutionDurabilityError
		if errors.As(err, &durabilityErr) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": err.Error(),
				"code":  orders.ErrCodeExecutionDurabilityUnavailable,
			})
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.logger.Info().
		Int64("order_id", resp.OrderID).
		Str("client_order_id", resp.ClientOrderID).
		Str("symbol", resp.Symbol).
		Str("side", resp.Side).
		Str("status", resp.Status).
		Bool("idempotent_replay", resp.IdempotentReplay).
		Dur("duration", time.Since(start)).
		Msg("Single order placed successfully")

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handlers) persistSpotPlacementArtifacts(
	ctx context.Context,
	req orders.PlaceBracketRequest,
	resp orders.PlaceBracketResponse,
) {
	if h.intentPersister != nil {
		if err := h.intentPersister.PersistBracketIntent(ctx, req, resp); err != nil {
			h.logger.Error().
				Err(err).
				Str("symbol", req.Symbol).
				Str("side", req.Side).
				Msg("Failed to persist bracket intent")
		}
	}
	if h.executionPersister == nil {
		return
	}
	for _, snapshot := range resp.SpotExecutionSnapshots {
		if snapshot.ClientOrderID == "" || snapshot.ExecutedQty.LessThanOrEqual(decimal.Zero) {
			continue
		}
		if err := h.executionPersister.PersistSpotExecution(ctx, snapshot); err != nil {
			h.logger.Error().
				Err(err).
				Str("symbol", snapshot.Symbol).
				Str("client_order_id", snapshot.ClientOrderID).
				Str("status", snapshot.Status).
				Msg("Failed to persist spot execution snapshot")
		}
	}
}

// CancelHandler handles POST /cancel
func (h *Handlers) CancelHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for cancel")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.CancelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode cancel request")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	h.logger.Info().
		Str("symbol", req.Symbol).
		Int64("order_id", req.OrderID).
		Str("client_order_id", req.ClientOrderID).
		Msg("Processing cancel order request")

	if err := h.orderManager.CancelOrder(r.Context(), &req); err != nil {
		h.logger.Error().
			Err(err).
			Str("symbol", req.Symbol).
			Int64("order_id", req.OrderID).
			Dur("duration", time.Since(start)).
			Msg("Failed to cancel order")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.logger.Info().
		Str("symbol", req.Symbol).
		Int64("order_id", req.OrderID).
		Dur("duration", time.Since(start)).
		Msg("Order canceled successfully")

	writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// CloseAllHandler handles POST /close_all
func (h *Handlers) CloseAllHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for close_all")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.CloseAllRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode close all request")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	h.logger.Info().
		Str("symbol", req.Symbol).
		Bool("is_futures", req.IsFutures).
		Msg("Processing close all positions request")

	if err := h.orderManager.CloseAllPositions(r.Context(), &req); err != nil {
		h.logger.Error().
			Err(err).
			Str("symbol", req.Symbol).
			Bool("is_futures", req.IsFutures).
			Dur("duration", time.Since(start)).
			Msg("Failed to close all positions")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.logger.Info().
		Str("symbol", req.Symbol).
		Bool("is_futures", req.IsFutures).
		Dur("duration", time.Since(start)).
		Msg("All positions closed successfully")

	writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// CancelOpenOrdersHandler handles POST /cancel_open_orders
func (h *Handlers) CancelOpenOrdersHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for cancel_open_orders")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.CancelOpenOrdersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode cancel open orders request")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	h.logger.Info().
		Str("scope", string(req.Scope)).
		Int("symbols", len(req.Symbols)).
		Msg("Processing cancel open orders request")

	resp, err := h.orderManager.CancelOpenOrders(r.Context(), &req)
	if err != nil {
		h.logger.Error().
			Err(err).
			Dur("duration", time.Since(start)).
			Msg("Failed to cancel open orders")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.logger.Info().
		Int("canceled_orders", resp.CanceledOrders).
		Dur("duration", time.Since(start)).
		Msg("Cancel open orders completed")

	writeJSON(w, http.StatusOK, resp)
}

// ClosePositionsHandler handles POST /close_positions
func (h *Handlers) ClosePositionsHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Invalid method for close_positions")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req orders.ClosePositionsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("remote_addr", r.RemoteAddr).
			Msg("Failed to decode close positions request")
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	h.logger.Info().
		Str("scope", string(req.Scope)).
		Int("symbols", len(req.Symbols)).
		Msg("Processing close positions request")

	resp, err := h.orderManager.ClosePositions(r.Context(), &req)
	if err != nil {
		h.logger.Error().
			Err(err).
			Dur("duration", time.Since(start)).
			Msg("Failed to close positions")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.logger.Info().
		Int("closed_positions", resp.ClosedPositions).
		Dur("duration", time.Since(start)).
		Msg("Close positions completed")

	writeJSON(w, http.StatusOK, resp)
}

// HealthzHandler handles GET /healthz
func (h *Handlers) HealthzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Msg("Invalid method for healthz")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Debug level logging for health checks to avoid spam
	h.logger.Debug().
		Str("path", r.URL.Path).
		Str("remote_addr", r.RemoteAddr).
		Msg("Health check requested")

	body := map[string]string{
		"status":  "healthy",
		"service": "order-router",
	}
	if h.executionEnv != "" {
		body["execution_env"] = h.executionEnv
	}
	writeJSON(w, http.StatusOK, body)
}

// ReadyzHandler handles GET /readyz
func (h *Handlers) ReadyzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.logger.Warn().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Msg("Invalid method for readyz")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Debug level logging for readiness checks to avoid spam
	h.logger.Debug().
		Str("path", r.URL.Path).
		Str("remote_addr", r.RemoteAddr).
		Msg("Readiness check requested")

	if h.notReady.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":  "reconciling",
			"service": "order-router",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ready",
		"service": "order-router",
	})
}

// Helper functions

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// ParseDecimalArray parses an array of decimal strings
func ParseDecimalArray(values []interface{}) ([]decimal.Decimal, error) {
	result := make([]decimal.Decimal, 0, len(values))
	for _, v := range values {
		str, ok := v.(string)
		if !ok {
			// Try float64
			if f, ok := v.(float64); ok {
				str = decimal.NewFromFloat(f).String()
			} else {
				continue
			}
		}
		d, err := decimal.NewFromString(str)
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, nil
}
