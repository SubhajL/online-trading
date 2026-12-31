package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"router/internal/execution"
	"router/internal/orders"
	"router/internal/storage"
)

// MockOrderManager is a mock implementation of the order manager interface
type MockOrderManager struct {
	mock.Mock
}

func (m *MockOrderManager) PlaceBracketOrder(ctx context.Context, req *orders.PlaceBracketRequest) (*orders.PlaceBracketResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*orders.PlaceBracketResponse), args.Error(1)
}

func (m *MockOrderManager) PlaceOrder(ctx context.Context, req *orders.PlaceOrderRequest) (*orders.PlaceOrderResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*orders.PlaceOrderResponse), args.Error(1)
}

func (m *MockOrderManager) CancelOrder(ctx context.Context, req *orders.CancelRequest) error {
	args := m.Called(ctx, req)
	return args.Error(0)
}

func (m *MockOrderManager) CloseAllPositions(ctx context.Context, req *orders.CloseAllRequest) error {
	args := m.Called(ctx, req)
	return args.Error(0)
}

func (m *MockOrderManager) CancelOpenOrders(ctx context.Context, req *orders.CancelOpenOrdersRequest) (*orders.CancelOpenOrdersResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*orders.CancelOpenOrdersResponse), args.Error(1)
}

func (m *MockOrderManager) ClosePositions(ctx context.Context, req *orders.ClosePositionsRequest) (*orders.ClosePositionsResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*orders.ClosePositionsResponse), args.Error(1)
}

func TestHealthzHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		wantStatus int
		wantBody   map[string]string
	}{
		{
			name:       "successful health check",
			method:     http.MethodGet,
			wantStatus: http.StatusOK,
			wantBody: map[string]string{
				"status":  "healthy",
				"service": "order-router",
			},
		},
		{
			name:       "invalid method",
			method:     http.MethodPost,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody: map[string]string{
				"error": "Method not allowed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/healthz", nil)
			w := httptest.NewRecorder()

			handlers.HealthzHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			var response map[string]string
			err := json.Unmarshal(w.Body.Bytes(), &response)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantBody, response)
		})
	}
}

func TestReadyzHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		wantStatus int
		wantBody   map[string]string
	}{
		{
			name:       "successful readiness check",
			method:     http.MethodGet,
			wantStatus: http.StatusOK,
			wantBody: map[string]string{
				"status":  "ready",
				"service": "order-router",
			},
		},
		{
			name:       "invalid method",
			method:     http.MethodPost,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody: map[string]string{
				"error": "Method not allowed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/readyz", nil)
			w := httptest.NewRecorder()

			handlers.ReadyzHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			var response map[string]string
			err := json.Unmarshal(w.Body.Bytes(), &response)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantBody, response)
		})
	}
}

func TestPlaceBracketHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       interface{}
		setupMock  func()
		wantStatus int
		wantErr    string
	}{
		{
			name:   "successful bracket order",
			method: http.MethodPost,
			body: &orders.PlaceBracketRequest{
				Symbol:           "BTCUSDT",
				Side:             "BUY",
				Quantity:         decimal.RequireFromString("0.001"),
				EntryPrice:       decimal.RequireFromString("50000"),
				TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
				StopLossPrice:    decimal.RequireFromString("49000"),
			},
			setupMock: func() {
				mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
					Return(&orders.PlaceBracketResponse{
						BracketOrderID: "test-bracket-id",
						Symbol:         "BTCUSDT",
						Side:           "BUY",
						Quantity:       decimal.RequireFromString("0.001"),
						ClientOrderIDs: orders.ClientOrderIDs{
							Main:        "main-order-id",
							TakeProfits: []string{"tp1-id"},
							StopLoss:    "sl-id",
						},
					}, nil).Once()
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid method",
			method:     http.MethodGet,
			body:       nil,
			setupMock:  func() {},
			wantStatus: http.StatusMethodNotAllowed,
			wantErr:    "Method not allowed",
		},
		{
			name:       "invalid request body",
			method:     http.MethodPost,
			body:       "invalid json",
			setupMock:  func() {},
			wantStatus: http.StatusBadRequest,
			wantErr:    "Invalid request body",
		},
		{
			name:   "order placement error",
			method: http.MethodPost,
			body: &orders.PlaceBracketRequest{
				Symbol:           "BTCUSDT",
				Side:             "BUY",
				Quantity:         decimal.RequireFromString("0.001"),
				EntryPrice:       decimal.RequireFromString("50000"),
				TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
				StopLossPrice:    decimal.RequireFromString("49000"),
			},
			setupMock: func() {
				mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
					Return(nil, errors.New("insufficient balance")).Once()
			},
			wantStatus: http.StatusBadRequest,
			wantErr:    "insufficient balance",
		},
		{
			name:   "market order with zero entry price",
			method: http.MethodPost,
			body: &orders.PlaceBracketRequest{
				Symbol:           "BTCUSDT",
				Side:             "BUY",
				Quantity:         decimal.RequireFromString("0.001"),
				EntryPrice:       decimal.Zero,
				TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
				StopLossPrice:    decimal.RequireFromString("49000"),
			},
			setupMock: func() {
				mockManager.On("PlaceBracketOrder", mock.Anything, mock.MatchedBy(func(req *orders.PlaceBracketRequest) bool {
					return req.OrderType == "MARKET"
				})).Return(&orders.PlaceBracketResponse{
					BracketOrderID: "test-bracket-id",
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Quantity:       decimal.RequireFromString("0.001"),
				}, nil).Once()
			},
			wantStatus: http.StatusOK,
		},
		{
			name:   "partial failure response",
			method: http.MethodPost,
			body: &orders.PlaceBracketRequest{
				Symbol:           "BTCUSDT",
				Side:             "BUY",
				Quantity:         decimal.RequireFromString("0.001"),
				EntryPrice:       decimal.RequireFromString("50000"),
				TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
				StopLossPrice:    decimal.RequireFromString("49000"),
			},
			setupMock: func() {
				mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
					Return(&orders.PlaceBracketResponse{
						BracketOrderID: "test-bracket-id",
						Symbol:         "BTCUSDT",
						Side:           "BUY",
						Quantity:       decimal.RequireFromString("0.001"),
						PartialFailure: true,
						Errors:         []string{"SL: insufficient balance"},
					}, nil).Once()
			},
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockManager.ExpectedCalls = nil
			tt.setupMock()

			var body io.Reader
			if tt.body != nil {
				data, err := json.Marshal(tt.body)
				assert.NoError(t, err)
				body = bytes.NewReader(data)
			}

			req := httptest.NewRequest(tt.method, "/place_bracket", body)
			w := httptest.NewRecorder()

			handlers.PlaceBracketHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			if tt.wantErr != "" {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, tt.wantErr, response["error"])
			}

			mockManager.AssertExpectations(t)
		})
	}
}

type stubIntentPersister struct {
	called bool
}

func (s *stubIntentPersister) PersistBracketIntent(
	_ctx context.Context,
	_req orders.PlaceBracketRequest,
	_resp orders.PlaceBracketResponse,
) error {
	s.called = true
	return nil
}

type stubSpotExecutionPersister struct {
	called    bool
	snapshots []orders.SpotExecutionSnapshot
}

func (s *stubSpotExecutionPersister) PersistSpotExecution(
	_ctx context.Context,
	snapshot orders.SpotExecutionSnapshot,
) error {
	s.called = true
	s.snapshots = append(s.snapshots, snapshot)
	return nil
}

func TestPlaceBracketHandler_PersistsIntentsWhenConfigured(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	stub := &stubIntentPersister{}
	handlers := NewHandlers(mockManager, logger, stub, nil)

	mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
		Return(&orders.PlaceBracketResponse{
			BracketOrderID: "test-bracket-id",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Quantity:       decimal.RequireFromString("0.001"),
			ClientOrderIDs: orders.ClientOrderIDs{
				Main:        "main-order-id",
				TakeProfits: []string{"tp1-id"},
				StopLoss:    "sl-id",
			},
		}, nil).Once()

	body := &orders.PlaceBracketRequest{
		Symbol:           "BTCUSDT",
		Side:             "BUY",
		Quantity:         decimal.RequireFromString("0.001"),
		EntryPrice:       decimal.RequireFromString("50000"),
		TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
		StopLossPrice:    decimal.RequireFromString("49000"),
		IsFutures:        true,
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/place_bracket", bytes.NewReader(raw))
	w := httptest.NewRecorder()
	handlers.PlaceBracketHandler(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, stub.called)
}

func TestPlaceBracketHandler_MapsIdempotencyConflictTo409(t *testing.T) {
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, zerolog.Nop(), nil, nil)
	mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
		Return(nil, &orders.IdempotencyConflictError{IdempotencyKey: "duplicate-key"}).Once()

	raw, err := json.Marshal(&orders.PlaceBracketRequest{IdempotencyKey: "duplicate-key"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/place_bracket", bytes.NewReader(raw))
	w := httptest.NewRecorder()

	handlers.PlaceBracketHandler(w, req)

	require.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "idempotency key reused")
}

func TestPlaceBracketHandler_MapsDurabilityFailureTo503(t *testing.T) {
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, zerolog.Nop(), nil, nil)
	mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
		Return(nil, &orders.ExecutionDurabilityError{Cause: errors.New("database unavailable")}).Once()

	raw, err := json.Marshal(&orders.PlaceBracketRequest{IdempotencyKey: "request-key"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/place_bracket", bytes.NewReader(raw))
	w := httptest.NewRecorder()

	handlers.PlaceBracketHandler(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "execution durability unavailable")
}

func TestPlaceBracketHandler_PersistsSpotExecutionsAfterIntentPersistence(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	intentPersister := &stubIntentPersister{}
	executionPersister := &stubSpotExecutionPersister{}
	handlers := NewHandlers(mockManager, logger, intentPersister, executionPersister)

	mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
		Return(&orders.PlaceBracketResponse{
			BracketOrderID: "test-bracket-id",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Quantity:       decimal.RequireFromString("0.001"),
			ClientOrderIDs: orders.ClientOrderIDs{
				Main:        "main-order-id",
				TakeProfits: []string{"tp1-id"},
				StopLoss:    "sl-id",
			},
			SpotExecutionSnapshots: []orders.SpotExecutionSnapshot{
				{
					Symbol:        "BTCUSDT",
					OrderID:       100,
					ClientOrderID: "main-order-id",
					Side:          "BUY",
					OrderType:     "LIMIT",
					Price:         decimal.RequireFromString("50000"),
					Quantity:      decimal.RequireFromString("0.001"),
					ExecutedQty:   decimal.RequireFromString("0.001"),
					Status:        "FILLED",
					UpdateTime:    time.Now().UTC(),
				},
			},
		}, nil).Once()

	body := &orders.PlaceBracketRequest{
		Symbol:           "BTCUSDT",
		Side:             "BUY",
		Quantity:         decimal.RequireFromString("0.001"),
		EntryPrice:       decimal.RequireFromString("50000"),
		TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
		StopLossPrice:    decimal.RequireFromString("49000"),
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/place_bracket", bytes.NewReader(raw))
	w := httptest.NewRecorder()
	handlers.PlaceBracketHandler(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, intentPersister.called)
	require.True(t, executionPersister.called)
	require.Len(t, executionPersister.snapshots, 1)
	assert.Equal(t, "main-order-id", executionPersister.snapshots[0].ClientOrderID)
}

func TestPlaceBracketHandler_PersistsSnapshotsOnErrorWhenResponseExists(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	intentPersister := &stubIntentPersister{}
	executionPersister := &stubSpotExecutionPersister{}
	handlers := NewHandlers(mockManager, logger, intentPersister, executionPersister)

	mockManager.On("PlaceBracketOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceBracketRequest")).
		Return(&orders.PlaceBracketResponse{
			BracketOrderID: "test-bracket-id",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Quantity:       decimal.RequireFromString("0.001"),
			ClientOrderIDs: orders.ClientOrderIDs{
				Main:        "main-order-id",
				TakeProfits: []string{"tp1-id"},
				StopLoss:    "sl-id",
			},
			SpotExecutionSnapshots: []orders.SpotExecutionSnapshot{
				{
					Symbol:        "BTCUSDT",
					OrderID:       100,
					ClientOrderID: "main-order-id",
					Side:          "BUY",
					OrderType:     "LIMIT",
					Price:         decimal.RequireFromString("50000"),
					Quantity:      decimal.RequireFromString("0.001"),
					ExecutedQty:   decimal.RequireFromString("0.001"),
					Status:        "FILLED",
					UpdateTime:    time.Now().UTC(),
				},
			},
		}, errors.New("critical bracket placement failure")).Once()

	body := &orders.PlaceBracketRequest{
		Symbol:           "BTCUSDT",
		Side:             "BUY",
		Quantity:         decimal.RequireFromString("0.001"),
		EntryPrice:       decimal.RequireFromString("50000"),
		TakeProfitPrices: []decimal.Decimal{decimal.RequireFromString("51000")},
		StopLossPrice:    decimal.RequireFromString("49000"),
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/place_bracket", bytes.NewReader(raw))
	w := httptest.NewRecorder()
	handlers.PlaceBracketHandler(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	require.True(t, intentPersister.called)
	require.True(t, executionPersister.called)
	require.Len(t, executionPersister.snapshots, 1)
}

func TestCancelHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       interface{}
		setupMock  func()
		wantStatus int
		wantErr    string
	}{
		{
			name:   "successful cancel",
			method: http.MethodPost,
			body: &orders.CancelRequest{
				Symbol:  "BTCUSDT",
				OrderID: 123456,
			},
			setupMock: func() {
				mockManager.On("CancelOrder", mock.Anything, mock.AnythingOfType("*orders.CancelRequest")).
					Return(nil).Once()
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid method",
			method:     http.MethodGet,
			body:       nil,
			setupMock:  func() {},
			wantStatus: http.StatusMethodNotAllowed,
			wantErr:    "Method not allowed",
		},
		{
			name:       "invalid request body",
			method:     http.MethodPost,
			body:       "invalid json",
			setupMock:  func() {},
			wantStatus: http.StatusBadRequest,
			wantErr:    "Invalid request body",
		},
		{
			name:   "cancel error",
			method: http.MethodPost,
			body: &orders.CancelRequest{
				Symbol:  "BTCUSDT",
				OrderID: 123456,
			},
			setupMock: func() {
				mockManager.On("CancelOrder", mock.Anything, mock.AnythingOfType("*orders.CancelRequest")).
					Return(errors.New("order not found")).Once()
			},
			wantStatus: http.StatusBadRequest,
			wantErr:    "order not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockManager.ExpectedCalls = nil
			tt.setupMock()

			var body io.Reader
			if tt.body != nil {
				data, err := json.Marshal(tt.body)
				assert.NoError(t, err)
				body = bytes.NewReader(data)
			}

			req := httptest.NewRequest(tt.method, "/cancel", body)
			w := httptest.NewRecorder()

			handlers.CancelHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			if tt.wantErr != "" {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, tt.wantErr, response["error"])
			}

			mockManager.AssertExpectations(t)
		})
	}
}

func TestCloseAllHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       interface{}
		setupMock  func()
		wantStatus int
		wantErr    string
	}{
		{
			name:   "successful close all",
			method: http.MethodPost,
			body: &orders.CloseAllRequest{
				Symbol:    "BTCUSDT",
				IsFutures: true,
			},
			setupMock: func() {
				mockManager.On("CloseAllPositions", mock.Anything, mock.AnythingOfType("*orders.CloseAllRequest")).
					Return(nil).Once()
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid method",
			method:     http.MethodGet,
			body:       nil,
			setupMock:  func() {},
			wantStatus: http.StatusMethodNotAllowed,
			wantErr:    "Method not allowed",
		},
		{
			name:       "invalid request body",
			method:     http.MethodPost,
			body:       "invalid json",
			setupMock:  func() {},
			wantStatus: http.StatusBadRequest,
			wantErr:    "Invalid request body",
		},
		{
			name:   "close all error",
			method: http.MethodPost,
			body: &orders.CloseAllRequest{
				Symbol:    "BTCUSDT",
				IsFutures: false,
			},
			setupMock: func() {
				mockManager.On("CloseAllPositions", mock.Anything, mock.AnythingOfType("*orders.CloseAllRequest")).
					Return(errors.New("no positions to close")).Once()
			},
			wantStatus: http.StatusBadRequest,
			wantErr:    "no positions to close",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockManager.ExpectedCalls = nil
			tt.setupMock()

			var body io.Reader
			if tt.body != nil {
				data, err := json.Marshal(tt.body)
				assert.NoError(t, err)
				body = bytes.NewReader(data)
			}

			req := httptest.NewRequest(tt.method, "/close_all", body)
			w := httptest.NewRecorder()

			handlers.CloseAllHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			if tt.wantErr != "" {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, tt.wantErr, response["error"])
			} else if tt.wantStatus == http.StatusOK {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, "success", response["status"])
			}

			mockManager.AssertExpectations(t)
		})
	}
}

func TestCancelOpenOrdersHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       interface{}
		setupMock  func()
		wantStatus int
		wantErr    string
		wantBody   *orders.CancelOpenOrdersResponse
	}{
		{
			name:   "successful cancel open orders",
			method: http.MethodPost,
			body: &orders.CancelOpenOrdersRequest{
				Scope:   orders.EmergencyScopeAll,
				Symbols: []string{"BTCUSDT", "ETHUSDT"},
			},
			setupMock: func() {
				mockManager.On("CancelOpenOrders", mock.Anything, mock.AnythingOfType("*orders.CancelOpenOrdersRequest")).
					Return(&orders.CancelOpenOrdersResponse{CanceledOrders: 3}, nil).Once()
			},
			wantStatus: http.StatusOK,
			wantBody:   &orders.CancelOpenOrdersResponse{CanceledOrders: 3},
		},
		{
			name:       "invalid method",
			method:     http.MethodGet,
			setupMock:  func() {},
			wantStatus: http.StatusMethodNotAllowed,
			wantErr:    "Method not allowed",
		},
		{
			name:       "invalid request body",
			method:     http.MethodPost,
			body:       "invalid json",
			setupMock:  func() {},
			wantStatus: http.StatusBadRequest,
			wantErr:    "Invalid request body",
		},
		{
			name:   "cancel open orders error",
			method: http.MethodPost,
			body: &orders.CancelOpenOrdersRequest{
				Scope: orders.EmergencyScopeFutures,
			},
			setupMock: func() {
				mockManager.On("CancelOpenOrders", mock.Anything, mock.AnythingOfType("*orders.CancelOpenOrdersRequest")).
					Return(nil, errors.New("futures cancel not supported")).Once()
			},
			wantStatus: http.StatusBadRequest,
			wantErr:    "futures cancel not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockManager.ExpectedCalls = nil
			tt.setupMock()

			var body io.Reader
			if tt.body != nil {
				data, err := json.Marshal(tt.body)
				assert.NoError(t, err)
				body = bytes.NewReader(data)
			}

			req := httptest.NewRequest(tt.method, "/cancel_open_orders", body)
			w := httptest.NewRecorder()

			handlers.CancelOpenOrdersHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			if tt.wantErr != "" {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, tt.wantErr, response["error"])
			} else if tt.wantBody != nil {
				var response orders.CancelOpenOrdersResponse
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, *tt.wantBody, response)
			}

			mockManager.AssertExpectations(t)
		})
	}
}

func TestClosePositionsHandler(t *testing.T) {
	logger := zerolog.Nop()
	mockManager := new(MockOrderManager)
	handlers := NewHandlers(mockManager, logger, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       interface{}
		setupMock  func()
		wantStatus int
		wantErr    string
		wantBody   *orders.ClosePositionsResponse
	}{
		{
			name:   "successful close positions",
			method: http.MethodPost,
			body: &orders.ClosePositionsRequest{
				Scope:   orders.EmergencyScopeFutures,
				Symbols: []string{"BTCUSDT"},
			},
			setupMock: func() {
				mockManager.On("ClosePositions", mock.Anything, mock.AnythingOfType("*orders.ClosePositionsRequest")).
					Return(&orders.ClosePositionsResponse{ClosedPositions: 2}, nil).Once()
			},
			wantStatus: http.StatusOK,
			wantBody:   &orders.ClosePositionsResponse{ClosedPositions: 2},
		},
		{
			name:       "invalid method",
			method:     http.MethodGet,
			setupMock:  func() {},
			wantStatus: http.StatusMethodNotAllowed,
			wantErr:    "Method not allowed",
		},
		{
			name:       "invalid request body",
			method:     http.MethodPost,
			body:       "invalid json",
			setupMock:  func() {},
			wantStatus: http.StatusBadRequest,
			wantErr:    "Invalid request body",
		},
		{
			name:   "close positions error",
			method: http.MethodPost,
			body: &orders.ClosePositionsRequest{
				Scope: orders.EmergencyScopeSpot,
			},
			setupMock: func() {
				mockManager.On("ClosePositions", mock.Anything, mock.AnythingOfType("*orders.ClosePositionsRequest")).
					Return(nil, errors.New("spot close not supported")).Once()
			},
			wantStatus: http.StatusBadRequest,
			wantErr:    "spot close not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockManager.ExpectedCalls = nil
			tt.setupMock()

			var body io.Reader
			if tt.body != nil {
				data, err := json.Marshal(tt.body)
				assert.NoError(t, err)
				body = bytes.NewReader(data)
			}

			req := httptest.NewRequest(tt.method, "/close_positions", body)
			w := httptest.NewRecorder()

			handlers.ClosePositionsHandler(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)

			if tt.wantErr != "" {
				var response map[string]string
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, tt.wantErr, response["error"])
			} else if tt.wantBody != nil {
				var response orders.ClosePositionsResponse
				err := json.Unmarshal(w.Body.Bytes(), &response)
				assert.NoError(t, err)
				assert.Equal(t, *tt.wantBody, response)
			}

			mockManager.AssertExpectations(t)
		})
	}
}

func TestParseDecimalArray(t *testing.T) {
	tests := []struct {
		name    string
		values  []interface{}
		want    []decimal.Decimal
		wantErr bool
	}{
		{
			name:   "string decimals",
			values: []interface{}{"50000", "51000", "52000"},
			want: []decimal.Decimal{
				decimal.RequireFromString("50000"),
				decimal.RequireFromString("51000"),
				decimal.RequireFromString("52000"),
			},
			wantErr: false,
		},
		{
			name:   "float64 decimals",
			values: []interface{}{50000.0, 51000.0, 52000.0},
			want: []decimal.Decimal{
				decimal.RequireFromString("50000"),
				decimal.RequireFromString("51000"),
				decimal.RequireFromString("52000"),
			},
			wantErr: false,
		},
		{
			name:   "mixed types",
			values: []interface{}{"50000", 51000.0, "52000"},
			want: []decimal.Decimal{
				decimal.RequireFromString("50000"),
				decimal.RequireFromString("51000"),
				decimal.RequireFromString("52000"),
			},
			wantErr: false,
		},
		{
			name:    "invalid string",
			values:  []interface{}{"50000", "invalid", "52000"},
			wantErr: true,
		},
		{
			name:   "skip unsupported types",
			values: []interface{}{"50000", true, 51000.0, nil},
			want: []decimal.Decimal{
				decimal.RequireFromString("50000"),
				decimal.RequireFromString("51000"),
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseDecimalArray(tt.values)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, len(tt.want), len(got))
				for i := range tt.want {
					assert.True(t, tt.want[i].Equal(got[i]))
				}
			}
		})
	}
}

func TestHealthzHandler_IncludesExecutionEnv(t *testing.T) {
	logger := zerolog.Nop()
	handlers := NewHandlers(new(MockOrderManager), logger, nil, nil)
	handlers.SetExecutionEnv("testnet")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	handlers.HealthzHandler(rr, req)

	var body map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, map[string]string{
		"status":        "healthy",
		"service":       "order-router",
		"execution_env": "testnet",
	}, body)
}

func TestPlaceOrderHandler(t *testing.T) {
	rawFixture, err := os.ReadFile(filepath.Join("..", "..", "..", "engine", "tests", "fixtures", "place_order_contract.json"))
	require.NoError(t, err)
	var fixture struct {
		PlaceOrderRequest  json.RawMessage           `json:"place_order_request"`
		PlaceOrderResponse orders.PlaceOrderResponse `json:"place_order_response"`
	}
	require.NoError(t, json.Unmarshal(rawFixture, &fixture))

	t.Run("GET returns 405", func(t *testing.T) {
		h := NewHandlers(new(MockOrderManager), zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/place_order", nil)
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("bad JSON returns 400", func(t *testing.T) {
		h := NewHandlers(new(MockOrderManager), zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/place_order", bytes.NewBufferString("{bad"))
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("idempotency conflict returns 409", func(t *testing.T) {
		mockMgr := new(MockOrderManager)
		mockMgr.On("PlaceOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceOrderRequest")).
			Return(nil, &orders.IdempotencyConflictError{IdempotencyKey: "t2-20260401-BTCUSDT-B"}).Once()
		h := NewHandlers(mockMgr, zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/place_order", bytes.NewReader(fixture.PlaceOrderRequest))
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
		mockMgr.AssertExpectations(t)
	})

	t.Run("halted gate returns 423", func(t *testing.T) {
		mockMgr := new(MockOrderManager)
		mockMgr.On("PlaceOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceOrderRequest")).
			Return(nil, orders.ErrExecutionHalted).Once()
		h := NewHandlers(mockMgr, zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/place_order", bytes.NewReader(fixture.PlaceOrderRequest))
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		assert.Equal(t, http.StatusLocked, rec.Code)
		mockMgr.AssertExpectations(t)
	})

	t.Run("ambiguous durability error returns 503 with structured code", func(t *testing.T) {
		mockMgr := new(MockOrderManager)
		mockMgr.On("PlaceOrder", mock.Anything, mock.AnythingOfType("*orders.PlaceOrderRequest")).
			Return(nil, &orders.SingleOrderDurabilityError{
				Code:  orders.ErrCodeExecutionAmbiguous,
				Cause: errors.New("timeout -1007"),
			}).Once()
		h := NewHandlers(mockMgr, zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/place_order", bytes.NewReader(fixture.PlaceOrderRequest))
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, orders.ErrCodeExecutionAmbiguous, body["code"])
		mockMgr.AssertExpectations(t)
	})

	t.Run("valid POST returns 200 matching shared contract fixture", func(t *testing.T) {
		mockMgr := new(MockOrderManager)
		expectedResp := fixture.PlaceOrderResponse
		mockMgr.On("PlaceOrder", mock.Anything, mock.MatchedBy(func(r *orders.PlaceOrderRequest) bool {
			return r.ClientOrderID == "t2-20260401-BTCUSDT-B" &&
				r.Symbol == "BTCUSDT" &&
				r.Side == "BUY" &&
				r.Type == "MARKET" &&
				r.Quantity.Equal(decimal.RequireFromString("0.15")) &&
				r.ReferencePrice.Equal(decimal.RequireFromString("65000.00")) &&
				!r.IsFutures
		})).Return(&expectedResp, nil).Once()

		h := NewHandlers(mockMgr, zerolog.Nop(), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/place_order", bytes.NewReader(fixture.PlaceOrderRequest))
		rec := httptest.NewRecorder()
		h.PlaceOrderHandler(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var fixtureMap struct {
			PlaceOrderResponse json.RawMessage `json:"place_order_response"`
		}
		require.NoError(t, json.Unmarshal(rawFixture, &fixtureMap))
		assert.JSONEq(t, string(fixtureMap.PlaceOrderResponse), rec.Body.String())
		mockMgr.AssertExpectations(t)
	})
}

func TestPostgresSingleOrderCompleterAtomicCommitAndRollback(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	pool, err := storage.NewPostgresPool(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// Ensure required tables exist (orders, fills, positions, outbox, reservations).
	_, err = pool.Exec(ctx, `
		CREATE EXTENSION IF NOT EXISTS pgcrypto;
		CREATE OR REPLACE FUNCTION update_updated_at_column() RETURNS TRIGGER AS $$
		BEGIN NEW.updated_at = CURRENT_TIMESTAMP; RETURN NEW; END;
		$$ LANGUAGE plpgsql;
		DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'trading_user') THEN CREATE ROLE trading_user; END IF; END $$;
	`)
	require.NoError(t, err)

	for _, migrationPath := range []string{
		"../../../../db/migrations/006_orders.sql",
		"../../../../db/migrations/007_positions.sql",
		"../../../../db/migrations/010_decisions.sql",
		"../../../../db/migrations/011_fills.sql",
		"../../../../db/migrations/012_trading_decision_foreign_keys.sql",
		"../../../../db/migrations/023_add_order_timing_columns.sql",
		"../../../../db/migrations/030_brackets.sql",
		"../../../../db/migrations/035_order_update_delivery.sql",
	} {
		rawSQL, readErr := os.ReadFile(migrationPath)
		require.NoError(t, readErr)
		_, execErr := pool.Exec(ctx, string(rawSQL))
		if execErr != nil && !bytes.Contains([]byte(execErr.Error()), []byte("already exists")) {
			require.NoError(t, execErr, "migration %s", migrationPath)
		}
	}
	// Apply 044-equivalent scale-safe chk_pnl_calculation and single-order reservation DDL.
	_, err = pool.Exec(ctx, `
		ALTER TABLE positions DROP CONSTRAINT IF EXISTS chk_pnl_calculation;
		ALTER TABLE positions ADD CONSTRAINT chk_pnl_calculation CHECK (
			unrealized_pnl = ROUND((current_price - entry_price) * size * CASE WHEN side = 'BUY' THEN 1 ELSE -1 END, 8)
		);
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
		);
	`)
	require.NoError(t, err)

	cid := "t2-atom-" + uuid.NewString()[:8]
	cidFail := "t2-atom-rb-" + uuid.NewString()[:8]
	decisionID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO trading_decisions (
			decision_id, symbol, timestamp, action, entry_price, quantity, order_type, confidence, reasoning
		) VALUES ($1, 'ATOMUSDT', now(), 'BUY', 8.5, 3, 'MARKET', 0.9, 'track2-test')
	`, decisionID)
	require.NoError(t, err)

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM router_order_update_outbox WHERE aggregate_id IN ($1,$2)`, "SPOT:"+cid, "SPOT:"+cidFail)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM router_order_update_sequences WHERE aggregate_id IN ($1,$2)`, "SPOT:"+cid, "SPOT:"+cidFail)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM router_single_order_reservations WHERE client_order_id IN ($1,$2)`, cid, cidFail)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fills WHERE client_order_id IN ($1,$2)`, cid, cidFail)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM positions WHERE venue='SPOT' AND symbol='ATOMUSDT'`)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM orders WHERE client_order_id IN ($1,$2)`, cid, cidFail)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM trading_decisions WHERE decision_id = $1`, decisionID)
	})

	orderRepo := storage.NewOrderRepo()
	fillRepo := storage.NewFillRepo()
	posRepo := storage.NewPositionRepo()
	singleRepo := storage.NewSingleOrderRepo(pool)
	outbox := orders.NewPostgresOutboxStore(pool)
	spotProc, err := execution.NewSpotTradeProcessor(pool, orderRepo, fillRepo, posRepo)
	require.NoError(t, err)

	completer := NewPostgresSingleOrderCompleter(pool, orderRepo, spotProc, singleRepo, outbox, zerolog.Nop())

	// Weighted fills: 2 @ 100 + 1 @ 102 -> weighted entry 100.66666667 (verifies H3 Round(8) precision).
	res, inserted, err := singleRepo.Reserve(ctx, storage.SingleOrderReservation{
		Venue:           "SPOT",
		ClientOrderID:   cid,
		RequestHash:     "hash-atomic-ok",
		RequestPayload:  json.RawMessage(`{"symbol":"ATOMUSDT"}`),
		Symbol:          "ATOMUSDT",
		Side:            "BUY",
		OrderType:       "MARKET",
		RoundedQuantity: decimal.RequireFromString("3"),
		ReferencePrice:  decimal.RequireFromString("101"),
		DecisionID:      &decisionID,
		State:           storage.SingleOrderStateAcknowledged,
	})
	require.NoError(t, err)
	require.True(t, inserted)

	obs := time.Date(2026, 4, 1, 0, 0, 5, 0, time.UTC)
	respObj := orders.PlaceOrderResponse{
		OrderID:          50501,
		ClientOrderID:    cid,
		Symbol:           "ATOMUSDT",
		Side:             "BUY",
		OrderType:        "MARKET",
		Status:           "FILLED",
		Quantity:         decimal.RequireFromString("3"),
		ExecutedQty:      decimal.RequireFromString("3"),
		AverageFillPrice: decimal.RequireFromString("100.66666667"),
		TransactTime:     obs,
	}
	respBytes, _ := json.Marshal(respObj)

	completeParams := orders.CompleteSingleOrderParams{
		ReservationID:   res.ReservationID,
		Request:         orders.PlaceOrderRequest{ClientOrderID: cid, Symbol: "ATOMUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("3"), ReferencePrice: decimal.RequireFromString("101")},
		RoundedQuantity: decimal.RequireFromString("3"),
		DecisionID:      &decisionID,
		Snapshot: orders.SpotExecutionSnapshot{
			Symbol:        "ATOMUSDT",
			OrderID:       50501,
			ClientOrderID: cid,
			Side:          "BUY",
			OrderType:     "MARKET",
			Price:         decimal.RequireFromString("100.66666667"),
			Quantity:      decimal.RequireFromString("3"),
			ExecutedQty:   decimal.RequireFromString("3"),
			Status:        "FILLED",
			UpdateTime:    obs,
			Trades: []orders.SpotExecutionTrade{
				{TradeID: 99501, Price: decimal.RequireFromString("100"), Quantity: decimal.RequireFromString("2"), Commission: decimal.RequireFromString("0.05"), CommissionAsset: "USDT", Time: obs},
				{TradeID: 99502, Price: decimal.RequireFromString("102"), Quantity: decimal.RequireFromString("1"), Commission: decimal.RequireFromString("0.035"), CommissionAsset: "USDT", Time: obs},
			},
		},
		Response:        respObj,
		ResponsePayload: respBytes,
		OrderUpdate: orders.OrderUpdate{
			EventType: "order_update.v1", Venue: "SPOT", Symbol: "ATOMUSDT", OrderID: 50501,
			ClientOrderID: cid, Status: "FILLED", Side: "BUY", OrderType: "MARKET",
			Quantity: decimal.RequireFromString("3"), ExecutedQty: decimal.RequireFromString("3"),
			AverageFillPrice: decimal.RequireFromString("100.66666667"), UpdateTime: obs,
		},
		ObservedAt: obs,
	}

	canonical1, err := completer.CompleteSingleOrder(ctx, completeParams)
	require.NoError(t, err)
	assert.JSONEq(t, string(respBytes), string(canonical1))

	// R3 R2-M3: Re-running CompleteSingleOrder (concurrent/recovery race H8) with a differing
	// incoming response payload for the same OrderID must be a clean no-op returning the stored
	// immutable canonical response payload while preserving commission_asset.
	competingParams := completeParams
	competingResp := respObj
	competingResp.AverageFillPrice = decimal.RequireFromString("99999")
	competingBytes, _ := json.Marshal(competingResp)
	competingParams.Response = competingResp
	competingParams.ResponsePayload = competingBytes

	canonical2, err := completer.CompleteSingleOrder(ctx, competingParams)
	require.NoError(t, err)
	assert.JSONEq(t, string(respBytes), string(canonical2))

	// Verify all 5 tables committed atomically and commission_asset preserved.
	var storedDecision uuid.UUID
	var storedTIF string
	var storedPrice *decimal.Decimal
	var storedCommissionAsset string
	require.NoError(t, pool.QueryRow(ctx, `SELECT decision_id, time_in_force, price, COALESCE(commission_asset, '') FROM orders WHERE venue='SPOT' AND client_order_id=$1`, cid).
		Scan(&storedDecision, &storedTIF, &storedPrice, &storedCommissionAsset))
	assert.Equal(t, decisionID, storedDecision)
	assert.Equal(t, "GTC", storedTIF)
	assert.Nil(t, storedPrice)
	assert.Equal(t, "USDT", storedCommissionAsset)

	var resState string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM router_single_order_reservations WHERE reservation_id=$1`, res.ReservationID).Scan(&resState))
	assert.Equal(t, storage.SingleOrderStateCompleted, resState)

	var fillCount, posCount, outboxCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM fills WHERE client_order_id=$1`, cid).Scan(&fillCount))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM positions WHERE venue='SPOT' AND symbol='ATOMUSDT' AND is_active=TRUE`).Scan(&posCount))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM router_order_update_outbox WHERE aggregate_id=$1 AND status='PENDING'`, "SPOT:"+cid).Scan(&outboxCount))
	assert.Equal(t, 2, fillCount)
	assert.Equal(t, 1, posCount)
	assert.Equal(t, 1, outboxCount)

	// R3 R2-M1: True post-write rollback test. Reserve a real ACKNOWLEDGED row so
	// GetForUpdateTx, UpsertOrderIntent (orders), PersistSpotExecutionTx (fills + positions),
	// and MarkCompletedTx (router_single_order_reservations) ALL execute and succeed before
	// outbox.EnqueueTx fails on missing ClientOrderID — verifying all 5 tables roll back atomically.
	resFail, insFail, err := singleRepo.Reserve(ctx, storage.SingleOrderReservation{
		Venue:           "SPOT",
		ClientOrderID:   cidFail,
		RequestHash:     "hash-atomic-rb",
		RequestPayload:  json.RawMessage(`{"symbol":"ATOMUSDT"}`),
		Symbol:          "ATOMUSDT",
		Side:            "BUY",
		OrderType:       "MARKET",
		RoundedQuantity: decimal.RequireFromString("1"),
		ReferencePrice:  decimal.RequireFromString("101"),
		DecisionID:      &decisionID,
		State:           storage.SingleOrderStateAcknowledged,
	})
	require.NoError(t, err)
	require.True(t, insFail)

	rbRespObj := orders.PlaceOrderResponse{
		OrderID:          50502,
		ClientOrderID:    cidFail,
		Symbol:           "ATOMUSDT",
		Side:             "BUY",
		OrderType:        "MARKET",
		Status:           "FILLED",
		Quantity:         decimal.RequireFromString("1"),
		ExecutedQty:      decimal.RequireFromString("1"),
		AverageFillPrice: decimal.RequireFromString("101"),
		TransactTime:     obs,
	}
	rbRespBytes, _ := json.Marshal(rbRespObj)

	_, rbErr := completer.CompleteSingleOrder(ctx, orders.CompleteSingleOrderParams{
		ReservationID:   resFail.ReservationID,
		Request:         orders.PlaceOrderRequest{ClientOrderID: cidFail, Symbol: "ATOMUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("1"), ReferencePrice: decimal.RequireFromString("101")},
		RoundedQuantity: decimal.RequireFromString("1"),
		DecisionID:      &decisionID,
		Snapshot: orders.SpotExecutionSnapshot{
			Symbol: "ATOMUSDT", OrderID: 50502, ClientOrderID: cidFail, Side: "BUY", OrderType: "MARKET",
			Price: decimal.RequireFromString("101"), Quantity: decimal.RequireFromString("1"), ExecutedQty: decimal.RequireFromString("1"),
			Status: "FILLED", UpdateTime: obs,
			Trades: []orders.SpotExecutionTrade{{
				TradeID: 99509, Price: decimal.RequireFromString("101"), Quantity: decimal.RequireFromString("1"),
				Commission: decimal.Zero, CommissionAsset: "USDT", Time: obs,
			}},
		},
		Response:        rbRespObj,
		ResponsePayload: rbRespBytes,
		OrderUpdate: orders.OrderUpdate{
			EventType: "order_update.v1", Venue: "SPOT", Symbol: "ATOMUSDT", OrderID: 50502,
			ClientOrderID: "", // intentionally triggers outbox.EnqueueTx failure AFTER orders/fills/positions/reservation writes
			Status:        "FILLED", Side: "BUY", OrderType: "MARKET",
			Quantity: decimal.RequireFromString("1"), ExecutedQty: decimal.RequireFromString("1"),
			AverageFillPrice: decimal.RequireFromString("101"), UpdateTime: obs,
		},
		ObservedAt: obs,
	})
	require.Error(t, rbErr)
	assert.Contains(t, rbErr.Error(), "enqueue single order update")

	var rbOrders, rbFills, rbOutbox int
	var rbResState string
	var rbRespPayload *string
	var posSize decimal.Decimal
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM orders WHERE client_order_id=$1`, cidFail).Scan(&rbOrders))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM fills WHERE client_order_id=$1`, cidFail).Scan(&rbFills))
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM router_order_update_outbox WHERE aggregate_id=$1`, "SPOT:"+cidFail).Scan(&rbOutbox))
	require.NoError(t, pool.QueryRow(ctx, `SELECT state, response_payload::text FROM router_single_order_reservations WHERE reservation_id=$1`, resFail.ReservationID).Scan(&rbResState, &rbRespPayload))
	require.NoError(t, pool.QueryRow(ctx, `SELECT size FROM positions WHERE venue='SPOT' AND symbol='ATOMUSDT' AND is_active=TRUE`).Scan(&posSize))
	assert.Equal(t, 0, rbOrders)
	assert.Equal(t, 0, rbFills)
	assert.Equal(t, 0, rbOutbox)
	assert.Equal(t, storage.SingleOrderStateAcknowledged, rbResState)
	assert.Nil(t, rbRespPayload)
	assert.True(t, posSize.Equal(decimal.RequireFromString("3")), "position size must remain 3 after rollback, got %s", posSize)
}
