package orders

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"router/internal/auth"
	"router/internal/binance"
	"router/internal/rest"
	"router/internal/storage"
)

type memorySingleOrderStore struct {
	mu                sync.Mutex
	rows              map[string]*storage.SingleOrderReservation
	collidingOrderIDs map[string]bool
	knownDecisionIDs  map[uuid.UUID]bool
}

func newMemorySingleOrderStore() *memorySingleOrderStore {
	return &memorySingleOrderStore{
		rows:              make(map[string]*storage.SingleOrderReservation),
		collidingOrderIDs: make(map[string]bool),
	}
}

func (s *memorySingleOrderStore) ClientOrderIDExistsInOrdersOrBrackets(_ context.Context, venue, clientOrderID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.collidingOrderIDs[s.key(venue, clientOrderID)], nil
}

func (s *memorySingleOrderStore) DecisionExists(_ context.Context, decisionID uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.knownDecisionIDs == nil {
		return true, nil
	}
	return s.knownDecisionIDs[decisionID], nil
}

func (s *memorySingleOrderStore) key(venue, cid string) string {
	return venue + ":" + cid
}

func (s *memorySingleOrderStore) clone(r *storage.SingleOrderReservation) *storage.SingleOrderReservation {
	if r == nil {
		return nil
	}
	cp := *r
	if r.RequestPayload != nil {
		cp.RequestPayload = append(json.RawMessage(nil), r.RequestPayload...)
	}
	if r.ResponsePayload != nil {
		cp.ResponsePayload = append(json.RawMessage(nil), r.ResponsePayload...)
	}
	if r.ExchangeOrderID != nil {
		v := *r.ExchangeOrderID
		cp.ExchangeOrderID = &v
	}
	if r.ObservedAt != nil {
		v := *r.ObservedAt
		cp.ObservedAt = &v
	}
	if r.DecisionID != nil {
		v := *r.DecisionID
		cp.DecisionID = &v
	}
	return &cp
}

func (s *memorySingleOrderStore) GetByClientOrderID(_ context.Context, venue, clientOrderID string) (*storage.SingleOrderReservation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[s.key(venue, clientOrderID)]
	if !ok {
		return nil, false, nil
	}
	return s.clone(r), true, nil
}

func (s *memorySingleOrderStore) Reserve(_ context.Context, rec storage.SingleOrderReservation) (*storage.SingleOrderReservation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.key(rec.Venue, rec.ClientOrderID)
	if existing, ok := s.rows[k]; ok {
		return s.clone(existing), false, nil
	}
	if rec.ReservationID == uuid.Nil {
		rec.ReservationID = uuid.New()
	}
	now := time.Now().UTC()
	rec.CreatedAt = now
	rec.UpdatedAt = now
	cp := s.clone(&rec)
	s.rows[k] = cp
	return s.clone(cp), true, nil
}

func (s *memorySingleOrderStore) ClaimSubmitting(_ context.Context, reservationID uuid.UUID, roundedQty decimal.Decimal) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			if r.State != storage.SingleOrderStatePrepared {
				return false, nil
			}
			r.State = storage.SingleOrderStateSubmitting
			r.RoundedQuantity = roundedQty
			r.UpdatedAt = time.Now().UTC()
			return true, nil
		}
	}
	return false, nil
}

func (s *memorySingleOrderStore) MarkAmbiguous(_ context.Context, reservationID uuid.UUID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			r.State = storage.SingleOrderStateAmbiguous
			r.LastError = reason
			r.UpdatedAt = time.Now().UTC()
			return nil
		}
	}
	return nil
}

func (s *memorySingleOrderStore) MarkAcknowledged(_ context.Context, reservationID uuid.UUID, exchangeOrderID int64, observedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			if r.ExchangeOrderID != nil && *r.ExchangeOrderID != exchangeOrderID {
				return errors.New("immutable exchange_order_id mismatch")
			}
			switch r.State {
			case storage.SingleOrderStateSubmitting, storage.SingleOrderStateAmbiguous, storage.SingleOrderStateAcknowledged:
				r.State = storage.SingleOrderStateAcknowledged
				r.ExchangeOrderID = &exchangeOrderID
				obs := observedAt.UTC()
				r.ObservedAt = &obs
				r.UpdatedAt = time.Now().UTC()
				return nil
			default:
				return errors.New("reservation not in acknowledgeable state")
			}
		}
	}
	return errors.New("reservation not found")
}

func (s *memorySingleOrderStore) MarkRejectedIfPrepared(_ context.Context, reservationID uuid.UUID, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			if r.State != storage.SingleOrderStatePrepared {
				return false, nil
			}
			r.State = storage.SingleOrderStateRejected
			r.LastError = reason
			r.UpdatedAt = time.Now().UTC()
			return true, nil
		}
	}
	return false, nil
}

func (s *memorySingleOrderStore) MarkRejected(
	_ context.Context,
	reservationID uuid.UUID,
	expectedExchangeOrderID *int64,
	reason string,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			if expectedExchangeOrderID != nil {
				if *expectedExchangeOrderID <= 0 {
					return false, errors.New("expected_exchange_order_id must be positive")
				}
				switch r.State {
				case storage.SingleOrderStateSubmitting, storage.SingleOrderStateAmbiguous, storage.SingleOrderStateAcknowledged:
					if r.ExchangeOrderID != nil && *r.ExchangeOrderID != *expectedExchangeOrderID {
						return false, nil
					}
					if r.ExchangeOrderID == nil {
						id := *expectedExchangeOrderID
						r.ExchangeOrderID = &id
					}
					r.State = storage.SingleOrderStateRejected
					r.LastError = reason
					r.UpdatedAt = time.Now().UTC()
					return true, nil
				default:
					return false, nil
				}
			}
			switch r.State {
			case storage.SingleOrderStateSubmitting, storage.SingleOrderStateAmbiguous:
				if r.ExchangeOrderID != nil {
					return false, nil
				}
				r.State = storage.SingleOrderStateRejected
				r.LastError = reason
				r.UpdatedAt = time.Now().UTC()
				return true, nil
			default:
				return false, nil
			}
		}
	}
	return false, nil
}

func (s *memorySingleOrderStore) MarkCompleted(_ context.Context, reservationID uuid.UUID, exchangeOrderID int64, observedAt time.Time, payload json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.ReservationID == reservationID {
			r.State = storage.SingleOrderStateCompleted
			r.ExchangeOrderID = &exchangeOrderID
			obs := observedAt.UTC()
			r.ObservedAt = &obs
			r.ResponsePayload = append(json.RawMessage(nil), payload...)
			r.LastError = ""
			r.UpdatedAt = time.Now().UTC()
		}
	}
}

func (s *memorySingleOrderStore) ListRecoverable(_ context.Context) ([]storage.SingleOrderReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]storage.SingleOrderReservation, 0)
	for _, r := range s.rows {
		switch r.State {
		case storage.SingleOrderStateSubmitting, storage.SingleOrderStateAmbiguous, storage.SingleOrderStateAcknowledged:
			out = append(out, *s.clone(r))
		}
	}
	return out, nil
}

type fakeSingleOrderCompleter struct {
	store     *memorySingleOrderStore
	err       error
	mu        sync.Mutex
	completed []CompleteSingleOrderParams
}

func (f *fakeSingleOrderCompleter) CompleteSingleOrder(ctx context.Context, params CompleteSingleOrderParams) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.store != nil {
		if existing, found, _ := f.store.GetByClientOrderID(ctx, "SPOT", params.Request.ClientOrderID); found &&
			existing.State == storage.SingleOrderStateCompleted {
			if existing.ExchangeOrderID == nil || *existing.ExchangeOrderID != params.Response.OrderID {
				return nil, errors.New("completed reservation exchange_order_id mismatch")
			}
			return append(json.RawMessage(nil), existing.ResponsePayload...), nil
		}
		f.store.MarkCompleted(ctx, params.ReservationID, params.Response.OrderID, params.ObservedAt, params.ResponsePayload)
	}
	f.completed = append(f.completed, params)
	return append(json.RawMessage(nil), params.ResponsePayload...), nil
}

type stubExecutionGate struct {
	state      string
	releaseErr error
	acquired   atomic.Int32
	released   atomic.Int32
}

func (g *stubExecutionGate) AcquirePlacement(_ context.Context) (string, func() error, error) {
	g.acquired.Add(1)
	return g.state, func() error {
		g.released.Add(1)
		return g.releaseErr
	}, nil
}

func (g *stubExecutionGate) AcquireEmergency(_ context.Context) (string, func() error, error) {
	return g.state, func() error { return nil }, nil
}

func newTestSpotClient(t *testing.T, serverURL string, withCache bool) *binance.Client {
	t.Helper()
	signer := auth.NewSigner("key", "secret")
	restClient := rest.NewClient(serverURL, signer, rest.WithMaxRetries(0), rest.WithTimeout(2*time.Second))
	client, err := binance.NewClient(serverURL, signer, restClient, zerolog.Nop())
	require.NoError(t, err)
	if withCache {
		client.SetExchangeInfoCache(binance.NewExchangeInfoCache(restClient, nil, time.Hour, zerolog.Nop()))
	}
	return client
}

const sampleExchangeInfoJSON = `{"timezone":"UTC","serverTime":1,"symbols":[
	{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","baseAssetPrecision":8,
	 "quoteAsset":"USDT","quoteAssetPrecision":8,
	 "filters":[
		{"filterType":"LOT_SIZE","minQty":"0.00001","maxQty":"9000","stepSize":"0.00001"},
		{"filterType":"MARKET_LOT_SIZE","minQty":"0.001","maxQty":"100","stepSize":"0.001"},
		{"filterType":"NOTIONAL","minNotional":"10","maxNotional":"500000","applyToMarket":true}
	 ]},
	{"symbol":"DOGEUSDT","status":"TRADING","baseAsset":"DOGE","baseAssetPrecision":8,
	 "quoteAsset":"USDT","quoteAssetPrecision":8,
	 "filters":[
		{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
		{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"0"},
		{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
	 ]}
]}`

func TestPlaceOrderLargeDOGEAndFullResponseAndGate(t *testing.T) {
	var postCount atomic.Int32
	var seenRespType, seenPrice, seenStopPrice, seenTIF, seenQty, seenCID atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/exchangeInfo":
			_, _ = w.Write([]byte(sampleExchangeInfoJSON))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
			postCount.Add(1)
			q := r.URL.Query()
			seenRespType.Store(q.Get("newOrderRespType"))
			seenPrice.Store(q.Get("price"))
			seenStopPrice.Store(q.Get("stopPrice"))
			seenTIF.Store(q.Get("timeInForce"))
			seenQty.Store(q.Get("quantity"))
			seenCID.Store(q.Get("newClientOrderId"))
			_, _ = w.Write([]byte(`{
				"symbol":"DOGEUSDT",
				"orderId":55501,
				"clientOrderId":"t2-20260401-DOGEUSDT-B",
				"transactTime":1711929605000,
				"origQty":"150000",
				"executedQty":"150000",
				"cummulativeQuoteQty":"22500",
				"status":"FILLED",
				"type":"MARKET",
				"side":"BUY",
				"fills":[
					{"price":"0.15","qty":"100000","commission":"0","commissionAsset":"USDT","tradeId":7001},
					{"price":"0.15","qty":"50000","commission":"0","commissionAsset":"USDT","tradeId":7002}
				]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	store := newMemorySingleOrderStore()
	completer := &fakeSingleOrderCompleter{store: store}
	gate := &stubExecutionGate{state: storage.ExecutionStateRunning}
	mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
	mgr.SetSingleOrderStore(store)
	mgr.SetSingleOrderCompleter(completer)
	mgr.SetExecutionGate(gate)

	req := &PlaceOrderRequest{
		ClientOrderID:  "t2-20260401-DOGEUSDT-B",
		Symbol:         "DOGEUSDT",
		Side:           "BUY",
		Type:           "MARKET",
		Quantity:       decimal.RequireFromString("150000.4"),
		ReferencePrice: decimal.RequireFromString("0.15"),
		IsFutures:      false,
	}

	resp, err := mgr.PlaceOrder(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, int32(1), postCount.Load())
	assert.Equal(t, "FULL", seenRespType.Load())
	assert.Equal(t, "", seenPrice.Load())
	assert.Equal(t, "", seenStopPrice.Load())
	assert.Equal(t, "", seenTIF.Load())
	assert.Equal(t, "150000", seenQty.Load())
	assert.Equal(t, "t2-20260401-DOGEUSDT-B", seenCID.Load())
	assert.Equal(t, int64(55501), resp.OrderID)
	assert.True(t, resp.Quantity.Equal(decimal.RequireFromString("150000")))
	assert.True(t, resp.ExecutedQty.Equal(decimal.RequireFromString("150000")))
	assert.True(t, resp.AverageFillPrice.Equal(decimal.RequireFromString("0.15")))
	assert.False(t, resp.IdempotentReplay)
	assert.Equal(t, int32(1), gate.acquired.Load())
	assert.Equal(t, int32(1), gate.released.Load())

	// Second call replays completed reservation with 0 exchange POSTs.
	replay, err := mgr.PlaceOrder(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, replay.IdempotentReplay)
	assert.Equal(t, int32(1), postCount.Load())
	assert.Equal(t, int64(55501), replay.OrderID)
}

func TestPlaceOrderRejectsInvalidInputsMissingCacheAndHaltedGate(t *testing.T) {
	var postCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/exchangeInfo" {
			_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			return
		}
		postCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	t.Run("rejects futures and LIMIT orders", func(t *testing.T) {
		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-20260401-BTCUSDT-B",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.1"),
			ReferencePrice: decimal.RequireFromString("65000"),
			IsFutures:      true,
		})
		require.Error(t, err)

		_, err = mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-20260401-BTCUSDT-B",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "LIMIT",
			Quantity:       decimal.RequireFromString("0.1"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		assert.Equal(t, int32(0), postCount.Load())
	})

	t.Run("halted execution gate returns ErrExecutionHalted with 0 POSTs and releases permit", func(t *testing.T) {
		store := newMemorySingleOrderStore()
		gate := &stubExecutionGate{state: storage.ExecutionStateHalted}
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})
		mgr.SetExecutionGate(gate)

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-20260401-BTCUSDT-H",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.1"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.ErrorIs(t, err, ErrExecutionHalted)
		assert.Equal(t, int32(0), postCount.Load())
		assert.Equal(t, int32(1), gate.acquired.Load())
		assert.Equal(t, int32(1), gate.released.Load())
	})

	t.Run("missing exchange info cache fails closed with 0 POSTs", func(t *testing.T) {
		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, false), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-20260401-BTCUSDT-NC",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.1"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		assert.Equal(t, int32(0), postCount.Load())
	})
}

func TestPlaceOrderEvidenceAndAmbiguityScenarios(t *testing.T) {
	origDelay := ambiguityRepollDelay
	origAttempts := ambiguityRepollAttempts
	ambiguityRepollDelay = time.Millisecond
	ambiguityRepollAttempts = 1
	t.Cleanup(func() {
		ambiguityRepollDelay = origDelay
		ambiguityRepollAttempts = origAttempts
	})

	t.Run("1: POST ambiguous 504 -> GET FILLED with empty fills -> GetMyTrades complete -> 1 POST", func(t *testing.T) {
		var postCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCount.Add(1)
				w.WriteHeader(http.StatusGatewayTimeout)
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":88001,"clientOrderId":"t2-ambig-1",
					"updateTime":1711929605000,"origQty":"1.0","executedQty":"1.0",
					"cummulativeQuoteQty":"65000","status":"FILLED","type":"MARKET","side":"BUY"
				}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
				_, _ = w.Write([]byte(`[
					{"symbol":"BTCUSDT","id":9001,"orderId":88001,"price":"64900","qty":"0.4","commission":"0.01","commissionAsset":"USDT","time":1711929605000,"isBuyer":true},
					{"symbol":"BTCUSDT","id":9002,"orderId":88001,"price":"65100","qty":"0.6","commission":"0.02","commissionAsset":"USDT","time":1711929605001,"isBuyer":true}
				]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		completer := &fakeSingleOrderCompleter{store: store}
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(completer)

		resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-ambig-1",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), postCount.Load())
		assert.Equal(t, int64(88001), resp.OrderID)
		assert.True(t, resp.AverageFillPrice.Equal(decimal.RequireFromString("65020")), "got %s", resp.AverageFillPrice)
		require.Len(t, completer.completed, 1)
		require.Len(t, completer.completed[0].Snapshot.Trades, 2)
	})

	t.Run("2: GetMyTrades empty leaves reservation ACKNOWLEDGED and returns durability 503 error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":88002,"clientOrderId":"t2-empty-trades",
					"transactTime":1711929605000,"origQty":"1.0","executedQty":"1.0",
					"cummulativeQuoteQty":"65000","status":"FILLED","type":"MARKET","side":"BUY","fills":[]
				}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
				_, _ = w.Write([]byte(`[]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-empty-trades",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		var durErr *SingleOrderDurabilityError
		require.True(t, errors.As(err, &durErr))
		assert.Equal(t, ErrCodeExecutionPendingReconciliation, durErr.Code)

		rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-empty-trades")
		require.True(t, found)
		assert.Equal(t, storage.SingleOrderStateAcknowledged, rec.State)
	})

	t.Run("3: incomplete trade sum (0.5 < 1.0) stays ACKNOWLEDGED", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":88003,"clientOrderId":"t2-partial-trades",
					"transactTime":1711929605000,"origQty":"1.0","executedQty":"1.0",
					"status":"FILLED","type":"MARKET","side":"BUY","fills":[]
				}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
				_, _ = w.Write([]byte(`[
					{"symbol":"BTCUSDT","id":9101,"orderId":88003,"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
				]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-partial-trades",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrExecutionDurabilityUnavailable)
		rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-partial-trades")
		require.True(t, found)
		assert.Equal(t, storage.SingleOrderStateAcknowledged, rec.State)
	})

	t.Run("4: foreign orderId or side in GetMyTrades rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/myTrades" {
				_, _ = w.Write([]byte(`[
					{"symbol":"BTCUSDT","id":9201,"orderId":99999,"price":"65000","qty":"1.0","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
				]`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		client := newTestSpotClient(t, server.URL, false)
		_, complete, err := resolveSpotExecutionEvidence(
			context.Background(),
			client,
			&PlaceOrderRequest{ClientOrderID: "t2-foreign", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET"},
			&binance.OrderResponse{
				Symbol:        "BTCUSDT",
				OrderID:       88004,
				ClientOrderID: "t2-foreign",
				Side:          "BUY",
				Type:          "MARKET",
				Status:        "FILLED",
				OrigQty:       decimal.RequireFromString("1.0"),
				ExecutedQty:   decimal.RequireFromString("1.0"),
			},
		)
		require.Error(t, err)
		assert.False(t, complete)
	})

	t.Run("5: duplicate trade IDs in GetMyTrades rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/myTrades" {
				_, _ = w.Write([]byte(`[
					{"symbol":"BTCUSDT","id":9301,"orderId":88005,"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true},
					{"symbol":"BTCUSDT","id":9301,"orderId":88005,"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
				]`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		client := newTestSpotClient(t, server.URL, false)
		_, complete, err := resolveSpotExecutionEvidence(
			context.Background(),
			client,
			&PlaceOrderRequest{ClientOrderID: "t2-dup-tid", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET"},
			&binance.OrderResponse{
				Symbol:        "BTCUSDT",
				OrderID:       88005,
				ClientOrderID: "t2-dup-tid",
				Side:          "BUY",
				Type:          "MARKET",
				Status:        "FILLED",
				OrigQty:       decimal.RequireFromString("1.0"),
				ExecutedQty:   decimal.RequireFromString("1.0"),
			},
		)
		require.Error(t, err)
		assert.False(t, complete)
	})

	t.Run("6a: HTTP 200 malformed JSON enters adoption without re-POST", func(t *testing.T) {
		var postCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCount.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"symbol":"BTCUSDT","orderId":`)) // truncated JSON
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":88006,"clientOrderId":"t2-bad200",
					"updateTime":1711929605000,"origQty":"1.0","executedQty":"1.0",
					"cummulativeQuoteQty":"65000","status":"FILLED","type":"MARKET","side":"BUY"
				}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
				_, _ = w.Write([]byte(`[
					{"symbol":"BTCUSDT","id":9401,"orderId":88006,"price":"65000","qty":"1.0","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
				]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-bad200",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), postCount.Load())
		assert.Equal(t, int64(88006), resp.OrderID)
	})

	t.Run("6b: Binance -1007 on HTTP 400 (non-5xx) enters adoption and marks AMBIGUOUS without re-POST", func(t *testing.T) {
		var postCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-1007,"msg":"Timeout waiting for response from backend server. Send status unknown; execution status unknown."}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-1007",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), postCount.Load()) // NEVER re-POST MARKET
		var durErr *SingleOrderDurabilityError
		require.True(t, errors.As(err, &durErr))
		assert.Equal(t, ErrCodeExecutionAmbiguous, durErr.Code)

		rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-1007")
		require.True(t, found)
		assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)
	})
}

func TestPlaceOrderR1Regressions(t *testing.T) {
	origDelay := ambiguityRepollDelay
	origAttempts := ambiguityRepollAttempts
	ambiguityRepollDelay = time.Millisecond
	ambiguityRepollAttempts = 1
	t.Cleanup(func() {
		ambiguityRepollDelay = origDelay
		ambiguityRepollAttempts = origAttempts
	})

	t.Run("nil request returns validation error without panic", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil, zerolog.Nop())
		_, err := mgr.PlaceOrder(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request is required")
	})

	t.Run("gate release error propagates via named return as SingleOrderDurabilityError", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/exchangeInfo" {
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				return
			}
			_, _ = w.Write([]byte(`{
				"symbol":"BTCUSDT","orderId":99001,"clientOrderId":"t2-rel-err",
				"transactTime":1711929605000,"origQty":"0.15","executedQty":"0.15",
				"cummulativeQuoteQty":"9750","status":"FILLED","type":"MARKET","side":"BUY",
				"fills":[{"price":"65000","qty":"0.15","commission":"0","commissionAsset":"USDT","tradeId":990011}]
			}`))
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		gate := &stubExecutionGate{state: storage.ExecutionStateRunning, releaseErr: errors.New("pg unlock lost")}
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})
		mgr.SetExecutionGate(gate)

		resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-rel-err",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, ErrExecutionDurabilityUnavailable)
		assert.Equal(t, int32(1), gate.released.Load())
	})

	t.Run("existing orders/brackets client_order_id collision returns 409 conflict with 0 POSTs", func(t *testing.T) {
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/exchangeInfo" {
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				return
			}
			posts.Add(1)
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		store.collidingOrderIDs["SPOT:t2-bracket-dup"] = true
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-bracket-dup",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		var conflict *IdempotencyConflictError
		require.True(t, errors.As(err, &conflict))
		assert.Equal(t, int32(0), posts.Load())
	})

	t.Run("unknown decision_id rejected before exchange POST", func(t *testing.T) {
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		store.knownDecisionIDs = map[uuid.UUID]bool{} // empty: decision unknown
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-bad-dec",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
			Metadata:       map[string]any{"decision_id": uuid.NewString()},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown metadata.decision_id")
		assert.Equal(t, int32(0), posts.Load())
	})

	t.Run("production REST client with maxRetries=3 makes strictly 1 POST on 429, -1003, -1006 and sanitizes signed URL", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			ambig  bool
		}{
			{"429 rate limit", http.StatusTooManyRequests, `{"code":-1003,"msg":"Too many requests"}`, false},
			{"HTTP 400 -1006 unknown status", http.StatusBadRequest, `{"code":-1006,"msg":"An unexpected response was received"}`, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var posts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v3/exchangeInfo":
						_, _ = w.Write([]byte(sampleExchangeInfoJSON))
					case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
						posts.Add(1)
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
					case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()

				signer := auth.NewSigner("key", "secret")
				// Production default: maxRetries=3
				restClient := rest.NewClient(server.URL, signer, rest.WithMaxRetries(3), rest.WithTimeout(2*time.Second))
				spotClient, err := binance.NewClient(server.URL, signer, restClient, zerolog.Nop())
				require.NoError(t, err)
				spotClient.SetExchangeInfoCache(binance.NewExchangeInfoCache(restClient, nil, time.Hour, zerolog.Nop()))

				store := newMemorySingleOrderStore()
				mgr := NewManager(spotClient, nil, nil, zerolog.Nop())
				mgr.SetSingleOrderStore(store)
				mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

				_, err = mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
					ClientOrderID:  "t2-noretry",
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Type:           "MARKET",
					Quantity:       decimal.RequireFromString("0.15"),
					ReferencePrice: decimal.RequireFromString("65000"),
				})
				require.Error(t, err)
				assert.Equal(t, int32(1), posts.Load(), "MARKET order must NEVER retry POST even when maxRetries=3")
				assert.NotContains(t, err.Error(), "signature=")
				if tc.ambig {
					var durErr *SingleOrderDurabilityError
					require.True(t, errors.As(err, &durErr))
					assert.Equal(t, ErrCodeExecutionAmbiguous, durErr.Code)
				}
			})
		}
	})

	t.Run("generic PlaceSpotOrder retains 100000 cap even with cache installed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(sampleExchangeInfoJSON))
		}))
		defer server.Close()

		client := newTestSpotClient(t, server.URL, true)
		_, err := client.PlaceSpotOrder(context.Background(), binance.SpotOrderRequest{
			Symbol:   "DOGEUSDT",
			Side:     "BUY",
			Type:     "MARKET",
			Quantity: decimal.RequireFromString("150000"),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "insufficient balance for quantity")
	})

	t.Run("malformed FILLED (zero, partial, excessive, negative, missing type) stays pending without completion", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp string
		}{
			{"zero executedQty", `{"symbol":"BTCUSDT","orderId":71001,"clientOrderId":"t2-malf","transactTime":1711929605000,"origQty":"1.0","executedQty":"0","status":"FILLED","type":"MARKET","side":"BUY"}`},
			{"partial executedQty on FILLED", `{"symbol":"BTCUSDT","orderId":71002,"clientOrderId":"t2-malf","transactTime":1711929605000,"origQty":"1.0","executedQty":"0.5","status":"FILLED","type":"MARKET","side":"BUY"}`},
			{"excessive executedQty", `{"symbol":"BTCUSDT","orderId":71003,"clientOrderId":"t2-malf","transactTime":1711929605000,"origQty":"1.0","executedQty":"1.5","status":"FILLED","type":"MARKET","side":"BUY"}`},
			{"missing order type", `{"symbol":"BTCUSDT","orderId":71004,"clientOrderId":"t2-malf","transactTime":1711929605000,"origQty":"1.0","executedQty":"1.0","status":"FILLED","type":"","side":"BUY"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v3/exchangeInfo" {
						_, _ = w.Write([]byte(sampleExchangeInfoJSON))
						return
					}
					_, _ = w.Write([]byte(tc.resp))
				}))
				defer server.Close()

				store := newMemorySingleOrderStore()
				completer := &fakeSingleOrderCompleter{store: store}
				mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
				mgr.SetSingleOrderStore(store)
				mgr.SetSingleOrderCompleter(completer)

				_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
					ClientOrderID:  "t2-malf",
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Type:           "MARKET",
					Quantity:       decimal.RequireFromString("1.0"),
					ReferencePrice: decimal.RequireFromString("65000"),
				})
				require.Error(t, err)
				var durErr *SingleOrderDurabilityError
				require.True(t, errors.As(err, &durErr))
				assert.Equal(t, ErrCodeExecutionPendingReconciliation, durErr.Code)
				assert.Empty(t, completer.completed)
			})
		}
	})

	t.Run("foreign side in GetMyTrades rejected and duplicate POST FULL fills fall back to GetMyTrades", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/myTrades" {
				if r.URL.Query().Get("orderId") == "88101" {
					_, _ = w.Write([]byte(`[{"symbol":"BTCUSDT","id":9501,"orderId":88101,"price":"65000","qty":"1.0","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":false}]`))
					return
				}
				_, _ = w.Write([]byte(`[{"symbol":"BTCUSDT","id":9502,"orderId":88102,"price":"65000","qty":"1.0","commission":"0","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}]`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		client := newTestSpotClient(t, server.URL, false)
		// Foreign side (isBuyer=false for BUY) rejected:
		_, complete, err := resolveSpotExecutionEvidence(
			context.Background(),
			client,
			&PlaceOrderRequest{ClientOrderID: "t2-side", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("1.0")},
			&binance.OrderResponse{Symbol: "BTCUSDT", OrderID: 88101, ClientOrderID: "t2-side", Side: "BUY", Type: "MARKET", Status: "FILLED", OrigQty: decimal.RequireFromString("1.0"), ExecutedQty: decimal.RequireFromString("1.0")},
		)
		require.Error(t, err)
		assert.False(t, complete)

		// Duplicate POST FULL fill IDs fall back to valid unique GetMyTrades:
		snap, complete, err := resolveSpotExecutionEvidence(
			context.Background(),
			client,
			&PlaceOrderRequest{ClientOrderID: "t2-fallback", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("1.0")},
			&binance.OrderResponse{
				Symbol: "BTCUSDT", OrderID: 88102, ClientOrderID: "t2-fallback", Side: "BUY", Type: "MARKET", Status: "FILLED",
				OrigQty: decimal.RequireFromString("1.0"), ExecutedQty: decimal.RequireFromString("1.0"),
				Fills: []binance.Fill{
					{Price: decimal.RequireFromString("65000"), Qty: decimal.RequireFromString("0.5"), TradeID: 11},
					{Price: decimal.RequireFromString("65000"), Qty: decimal.RequireFromString("0.5"), TradeID: 11},
				},
			},
		)
		require.NoError(t, err)
		assert.True(t, complete)
		require.Len(t, snap.Trades, 1)
		assert.Equal(t, int64(9502), snap.Trades[0].TradeID)
	})
	t.Run("R3 HIGH-1: PREPARED takeover re-runs collision and decision_id checks before POST", func(t *testing.T) {
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/exchangeInfo" {
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				return
			}
			posts.Add(1)
		}))
		defer server.Close()

		origWait := singleOrderInFlightWaitTimeout
		singleOrderInFlightWaitTimeout = 20 * time.Millisecond
		t.Cleanup(func() { singleOrderInFlightWaitTimeout = origWait })

		// Case A: colliding bracket/orders row acquired after PREPARED crash -> 409, 0 POSTs.
		storeA := newMemorySingleOrderStore()
		reqA := PlaceOrderRequest{
			ClientOrderID:  "t2-takeover-col",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		}
		hashA, payloadA, err := computeSingleOrderRequestHash(&reqA, nil)
		require.NoError(t, err)
		_, _, err = storeA.Reserve(context.Background(), storage.SingleOrderReservation{
			Venue: "SPOT", ClientOrderID: reqA.ClientOrderID, RequestHash: hashA, RequestPayload: payloadA,
			Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
			RoundedQuantity: decimal.RequireFromString("0.15"), ReferencePrice: decimal.RequireFromString("65000"),
			State: storage.SingleOrderStatePrepared,
		})
		require.NoError(t, err)
		storeA.collidingOrderIDs["SPOT:"+reqA.ClientOrderID] = true

		mgrA := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgrA.SetSingleOrderStore(storeA)
		mgrA.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: storeA})

		_, err = mgrA.PlaceOrder(context.Background(), &reqA)
		var conflict *IdempotencyConflictError
		require.True(t, errors.As(err, &conflict))
		assert.Equal(t, int32(0), posts.Load())

		// Case B: decision_id deleted after PREPARED crash -> error, 0 POSTs.
		storeB := newMemorySingleOrderStore()
		storeB.knownDecisionIDs = map[uuid.UUID]bool{}
		decID := uuid.New()
		reqB := PlaceOrderRequest{
			ClientOrderID:  "t2-takeover-dec",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
			Metadata:       map[string]any{"decision_id": decID.String()},
		}
		hashB, payloadB, err := computeSingleOrderRequestHash(&reqB, &decID)
		require.NoError(t, err)
		_, _, err = storeB.Reserve(context.Background(), storage.SingleOrderReservation{
			Venue: "SPOT", ClientOrderID: reqB.ClientOrderID, RequestHash: hashB, RequestPayload: payloadB,
			Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
			RoundedQuantity: decimal.RequireFromString("0.15"), ReferencePrice: decimal.RequireFromString("65000"),
			DecisionID: &decID, State: storage.SingleOrderStatePrepared,
		})
		require.NoError(t, err)

		mgrB := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgrB.SetSingleOrderStore(storeB)
		mgrB.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: storeB})

		_, err = mgrB.PlaceOrder(context.Background(), &reqB)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown metadata.decision_id")
		assert.Equal(t, int32(0), posts.Load())
	})

	t.Run("R3 HIGH-2: ambiguous POST with mismatched zero-fill REJECTED/CANCELED fails identity check and never marks REJECTED", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			adoptedJSON string
			wantState   string
			wantErr     bool
			wantCode    string
		}{
			{
				name:        "mismatched side zero-fill REJECTED stays AMBIGUOUS",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":91001,"clientOrderId":"t2-h2-1","updateTime":1711929605000,"origQty":"0.15","executedQty":"0","status":"REJECTED","type":"MARKET","side":"SELL"}`,
				wantState:   storage.SingleOrderStateAmbiguous,
				wantErr:     true,
				wantCode:    ErrCodeExecutionPendingReconciliation,
			},
			{
				name:        "mismatched type zero-fill CANCELED stays AMBIGUOUS",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":91002,"clientOrderId":"t2-h2-2","updateTime":1711929605000,"origQty":"0.15","executedQty":"0","status":"CANCELED","type":"LIMIT","side":"BUY"}`,
				wantState:   storage.SingleOrderStateAmbiguous,
				wantErr:     true,
				wantCode:    ErrCodeExecutionPendingReconciliation,
			},
			{
				name:        "valid-identity zero-fill REJECTED transitions to REJECTED",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":91003,"clientOrderId":"t2-h2-3","updateTime":1711929605000,"origQty":"0.15","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY"}`,
				wantState:   storage.SingleOrderStateRejected,
				wantErr:     true,
			},
			{
				name:        "valid-identity zero-fill CANCELED completes as CANCELED",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":91004,"clientOrderId":"t2-h2-4","updateTime":1711929605000,"origQty":"0.15","executedQty":"0","status":"CANCELED","type":"MARKET","side":"BUY"}`,
				wantState:   storage.SingleOrderStateCompleted,
				wantErr:     false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cid string
				var tmp struct {
					CID string `json:"clientOrderId"`
				}
				require.NoError(t, json.Unmarshal([]byte(tc.adoptedJSON), &tmp))
				cid = tmp.CID

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v3/exchangeInfo":
						_, _ = w.Write([]byte(sampleExchangeInfoJSON))
					case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
						w.WriteHeader(http.StatusGatewayTimeout)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
						_, _ = w.Write([]byte(tc.adoptedJSON))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()

				store := newMemorySingleOrderStore()
				mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
				mgr.SetSingleOrderStore(store)
				mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

				resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
					ClientOrderID:  cid,
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Type:           "MARKET",
					Quantity:       decimal.RequireFromString("0.15"),
					ReferencePrice: decimal.RequireFromString("65000"),
				})
				if tc.wantErr {
					require.Error(t, err)
					if tc.wantCode != "" {
						var durErr *SingleOrderDurabilityError
						require.True(t, errors.As(err, &durErr))
						assert.Equal(t, tc.wantCode, durErr.Code)
					}
				} else {
					require.NoError(t, err)
					require.NotNil(t, resp)
					assert.Equal(t, "CANCELED", resp.Status)
				}
				rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", cid)
				require.True(t, found)
				assert.Equal(t, tc.wantState, rec.State)
			})
		}
	})

	t.Run("R3 HIGH-6: HTTP 307/308 redirect on signed POST is never followed and classified as AMBIGUOUS", func(t *testing.T) {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			var postCalls, redirectCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v3/exchangeInfo":
					_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
					postCalls.Add(1)
					w.Header().Set("Location", "/redirected-order")
					w.WriteHeader(status)
				case r.URL.Path == "/redirected-order":
					redirectCalls.Add(1)
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			store := newMemorySingleOrderStore()
			mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
			mgr.SetSingleOrderStore(store)
			mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

			cid := "t2-redir-" + uuid.NewString()[:6]
			_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
				ClientOrderID:  cid,
				Symbol:         "BTCUSDT",
				Side:           "BUY",
				Type:           "MARKET",
				Quantity:       decimal.RequireFromString("0.15"),
				ReferencePrice: decimal.RequireFromString("65000"),
			})
			require.Error(t, err)
			var durErr *SingleOrderDurabilityError
			require.True(t, errors.As(err, &durErr))
			assert.Equal(t, ErrCodeExecutionAmbiguous, durErr.Code)
			assert.Equal(t, int32(1), postCalls.Load())
			assert.Equal(t, int32(0), redirectCalls.Load(), "signed POST must never auto-follow HTTP %d redirect", status)

			rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", cid)
			require.True(t, found)
			assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)
		}
	})

	t.Run("R3 R2-M2: true transport *url.Error strips signature and timestamp query parameters from error and last_error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/exchangeInfo" {
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))

		spotClient := newTestSpotClient(t, server.URL, true)
		// Warm the exchange info cache, then close the server so POST triggers a real *url.Error.
		_, err := spotClient.GetSymbolInfo(context.Background(), "BTCUSDT")
		require.NoError(t, err)
		server.Close()

		store := newMemorySingleOrderStore()
		mgr := NewManager(spotClient, nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err = mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID:  "t2-url-san",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		var durErr *SingleOrderDurabilityError
		require.True(t, errors.As(err, &durErr))
		assert.Equal(t, ErrCodeExecutionAmbiguous, durErr.Code)
		// Verify path preserved from *url.Error while signed query params are completely stripped.
		assert.Contains(t, err.Error(), "/api/v3/order")
		assert.NotContains(t, err.Error(), "signature=")
		assert.NotContains(t, err.Error(), "timestamp=")

		rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-url-san")
		require.True(t, found)
		assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)
		assert.Contains(t, rec.LastError, "/api/v3/order")
		assert.NotContains(t, rec.LastError, "signature=")
		assert.NotContains(t, rec.LastError, "timestamp=")
	})

	t.Run("R3 R2-M3: concurrent completion returns stored immutable canonical response", func(t *testing.T) {
		store := newMemorySingleOrderStore()
		completer := &fakeSingleOrderCompleter{store: store}

		req := PlaceOrderRequest{
			ClientOrderID:  "t2-conc-resp",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		}
		res, _, err := store.Reserve(context.Background(), storage.SingleOrderReservation{
			Venue: "SPOT", ClientOrderID: req.ClientOrderID, RequestHash: "h-conc", RequestPayload: json.RawMessage(`{}`),
			Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
			RoundedQuantity: decimal.RequireFromString("1.0"), ReferencePrice: decimal.RequireFromString("65000"),
			State: storage.SingleOrderStateAcknowledged,
		})
		require.NoError(t, err)

		// First completion stores canonical avgFillPrice=65000.
		firstResp, err := completeExchangeSingleOrder(
			context.Background(),
			nil,
			store,
			completer,
			res.ReservationID,
			nil,
			&req,
			decimal.RequireFromString("1.0"),
			nil,
			&binance.OrderResponse{
				Symbol: "BTCUSDT", OrderID: 77701, ClientOrderID: req.ClientOrderID,
				Side: "BUY", Type: "MARKET", Status: "FILLED",
				OrigQty: decimal.RequireFromString("1.0"), ExecutedQty: decimal.RequireFromString("1.0"),
				AverageFillPrice: decimal.RequireFromString("65000"), TransactTime: 1711929605000,
				Fills: []binance.Fill{{Price: decimal.RequireFromString("65000"), Qty: decimal.RequireFromString("1.0"), TradeID: 1}},
			},
			false,
		)
		require.NoError(t, err)
		assert.True(t, firstResp.AverageFillPrice.Equal(decimal.RequireFromString("65000")))

		// Second concurrent completion for the same OrderID with different fill price must return
		// the stored immutable canonical response (65000), not 65999.
		secondResp, err := completeExchangeSingleOrder(
			context.Background(),
			nil,
			store,
			completer,
			res.ReservationID,
			nil,
			&req,
			decimal.RequireFromString("1.0"),
			nil,
			&binance.OrderResponse{
				Symbol: "BTCUSDT", OrderID: 77701, ClientOrderID: req.ClientOrderID,
				Side: "BUY", Type: "MARKET", Status: "FILLED",
				OrigQty: decimal.RequireFromString("1.0"), ExecutedQty: decimal.RequireFromString("1.0"),
				AverageFillPrice: decimal.RequireFromString("65999"), TransactTime: 1711929605000,
				Fills: []binance.Fill{{Price: decimal.RequireFromString("65999"), Qty: decimal.RequireFromString("1.0"), TradeID: 1}},
			},
			true,
		)
		require.NoError(t, err)
		assert.True(t, secondResp.AverageFillPrice.Equal(decimal.RequireFromString("65000")), "got %s", secondResp.AverageFillPrice)
		assert.True(t, secondResp.IdempotentReplay)
	})

	t.Run("R3 T1-L1/T1-L2: missing cache returns 503 durability error while unknown symbol returns 400 validation error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/exchangeInfo" {
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		store := newMemorySingleOrderStore()
		// Missing cache -> 503 SingleOrderDurabilityError
		mgrNoCache := NewManager(newTestSpotClient(t, server.URL, false), nil, nil, zerolog.Nop())
		mgrNoCache.SetSingleOrderStore(store)
		mgrNoCache.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err := mgrNoCache.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID: "t2-nocache-503", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET",
			Quantity: decimal.RequireFromString("0.15"), ReferencePrice: decimal.RequireFromString("65000"),
		})
		var durErr *SingleOrderDurabilityError
		require.True(t, errors.As(err, &durErr))
		assert.Equal(t, ErrCodeExecutionDurabilityUnavailable, durErr.Code)

		// Unknown symbol on healthy cache -> 400 validation error (NOT SingleOrderDurabilityError)
		mgrHealthy := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgrHealthy.SetSingleOrderStore(store)
		mgrHealthy.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

		_, err = mgrHealthy.PlaceOrder(context.Background(), &PlaceOrderRequest{
			ClientOrderID: "t2-unk-400", Symbol: "UNKNOWNUSDT", Side: "BUY", Type: "MARKET",
			Quantity: decimal.RequireFromString("0.15"), ReferencePrice: decimal.RequireFromString("65000"),
		})
		require.Error(t, err)
		var notDurErr *SingleOrderDurabilityError
		assert.False(t, errors.As(err, &notDurErr))
	})

	t.Run("R4 H1: non-positive or omitted origQty fails identity check without terminal mutation and stays recoverable", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			cid         string
			adoptedJSON string
		}{
			{
				name:        "zero origQty REJECTED",
				cid:         "t2-r4-h1-zero",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":92001,"clientOrderId":"t2-r4-h1-zero","updateTime":1711929605000,"origQty":"0","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY"}`,
			},
			{
				name:        "negative origQty REJECTED",
				cid:         "t2-r4-h1-neg",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":92002,"clientOrderId":"t2-r4-h1-neg","updateTime":1711929605000,"origQty":"-1","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY"}`,
			},
			{
				name:        "omitted origQty CANCELED",
				cid:         "t2-r4-h1-omit",
				adoptedJSON: `{"symbol":"BTCUSDT","orderId":92003,"clientOrderId":"t2-r4-h1-omit","updateTime":1711929605000,"executedQty":"0","status":"CANCELED","type":"MARKET","side":"BUY"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v3/exchangeInfo":
						_, _ = w.Write([]byte(sampleExchangeInfoJSON))
					case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
						w.WriteHeader(http.StatusGatewayTimeout)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
						_, _ = w.Write([]byte(tc.adoptedJSON))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()

				store := newMemorySingleOrderStore()
				completer := &fakeSingleOrderCompleter{store: store}
				mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
				mgr.SetSingleOrderStore(store)
				mgr.SetSingleOrderCompleter(completer)

				resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
					ClientOrderID:  tc.cid,
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Type:           "MARKET",
					Quantity:       decimal.RequireFromString("0.15"),
					ReferencePrice: decimal.RequireFromString("65000"),
				})
				require.Error(t, err)
				assert.Nil(t, resp)
				var durErr *SingleOrderDurabilityError
				require.True(t, errors.As(err, &durErr))
				assert.Equal(t, ErrCodeExecutionPendingReconciliation, durErr.Code)
				assert.Empty(t, completer.completed)

				rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", tc.cid)
				require.True(t, found)
				assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)

				recoverable, listErr := store.ListRecoverable(context.Background())
				require.NoError(t, listErr)
				require.Len(t, recoverable, 1)
				assert.Equal(t, tc.cid, recoverable[0].ClientOrderID)
			})
		}
	})

	t.Run("R4 H2: zero executedQty with positive FULL fill fails closed on CANCELED, EXPIRED, and REJECTED", func(t *testing.T) {
		for _, status := range []string{"CANCELED", "EXPIRED", "REJECTED"} {
			t.Run(status, func(t *testing.T) {
				cid := "t2-r4-h2-" + status[:3]
				adoptedJSON := `{"symbol":"BTCUSDT","orderId":93001,"clientOrderId":"` + cid + `","updateTime":1711929605000,"origQty":"0.15","executedQty":"0","status":"` + status + `","type":"MARKET","side":"BUY","fills":[{"price":"65000","qty":"0.15","commission":"0","commissionAsset":"USDT","tradeId":930011}]}`

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v3/exchangeInfo":
						_, _ = w.Write([]byte(sampleExchangeInfoJSON))
					case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
						w.WriteHeader(http.StatusGatewayTimeout)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
						_, _ = w.Write([]byte(adoptedJSON))
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()

				store := newMemorySingleOrderStore()
				completer := &fakeSingleOrderCompleter{store: store}
				mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
				mgr.SetSingleOrderStore(store)
				mgr.SetSingleOrderCompleter(completer)

				resp, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
					ClientOrderID:  cid,
					Symbol:         "BTCUSDT",
					Side:           "BUY",
					Type:           "MARKET",
					Quantity:       decimal.RequireFromString("0.15"),
					ReferencePrice: decimal.RequireFromString("65000"),
				})
				require.Error(t, err)
				assert.Nil(t, resp)
				var durErr *SingleOrderDurabilityError
				require.True(t, errors.As(err, &durErr))
				assert.Equal(t, ErrCodeExecutionPendingReconciliation, durErr.Code)
				assert.Empty(t, completer.completed)

				rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", cid)
				require.True(t, found)
				assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)

				recoverable, listErr := store.ListRecoverable(context.Background())
				require.NoError(t, listErr)
				require.Len(t, recoverable, 1)
				assert.Equal(t, cid, recoverable[0].ClientOrderID)
			})
		}
	})

	t.Run("R4 M1: fresh-path competing completion between first lookup and collision check replays canonical COMPLETED with 1 POST", func(t *testing.T) {
		var postCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCalls.Add(1)
				cid := r.URL.Query().Get("newClientOrderId")
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":94001,"clientOrderId":"` + cid + `",
					"transactTime":1711929605000,"origQty":"0.15","executedQty":"0.15",
					"cummulativeQuoteQty":"9750","status":"FILLED","type":"MARKET","side":"BUY",
					"fills":[{"price":"65000","qty":"0.15","commission":"0","commissionAsset":"USDT","tradeId":940011}]
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		baseStore := newMemorySingleOrderStore()
		completerA := &ordersRowTrackingCompleter{
			fakeSingleOrderCompleter: &fakeSingleOrderCompleter{store: baseStore},
		}
		mgrA := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgrA.SetSingleOrderStore(baseStore)
		mgrA.SetSingleOrderCompleter(completerA)

		req := PlaceOrderRequest{
			ClientOrderID:  "t2-r4-m1-race",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		}

		// Store B intercepts ClientOrderIDExistsInOrdersOrBrackets after GetByClientOrderID
		// returned found=false, runs Caller A to full completion (writing both the reservation
		// and the orders row), and then checks collision -> returns true.
		var triggered atomic.Bool
		storeB := &collisionRaceStore{
			memorySingleOrderStore: baseStore,
			onCollisionCheck: func(ctx context.Context) {
				if triggered.CompareAndSwap(false, true) {
					rCopy := req
					respA, errA := mgrA.PlaceOrder(ctx, &rCopy)
					require.NoError(t, errA)
					require.Equal(t, int64(94001), respA.OrderID)
				}
			},
		}
		mgrB := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgrB.SetSingleOrderStore(storeB)
		mgrB.SetSingleOrderCompleter(completerA)

		respB, err := mgrB.PlaceOrder(context.Background(), &req)
		require.NoError(t, err)
		require.NotNil(t, respB)
		assert.Equal(t, int64(94001), respB.OrderID)
		assert.True(t, respB.IdempotentReplay)
		assert.Equal(t, int32(1), postCalls.Load(), "competing identical request must produce strictly 1 POST")

		// Mismatched hash still returns IdempotencyConflictError with 0 extra POSTs.
		mismatchReq := req
		mismatchReq.Quantity = decimal.RequireFromString("0.30")
		_, err = mgrB.PlaceOrder(context.Background(), &mismatchReq)
		var conflict *IdempotencyConflictError
		require.True(t, errors.As(err, &conflict))
		assert.Equal(t, int32(1), postCalls.Load())
	})

	t.Run("R4 M2: canonical payload returned by completer after successful MarkAcknowledged overrides local response", func(t *testing.T) {
		store := newMemorySingleOrderStore()
		req := PlaceOrderRequest{
			ClientOrderID:  "t2-r4-m2-canon",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("1.0"),
			ReferencePrice: decimal.RequireFromString("65000"),
		}
		ackOrderID := int64(77801)
		res, _, err := store.Reserve(context.Background(), storage.SingleOrderReservation{
			Venue: "SPOT", ClientOrderID: req.ClientOrderID, RequestHash: "h-m2", RequestPayload: json.RawMessage(`{}`),
			Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
			RoundedQuantity: decimal.RequireFromString("1.0"), ReferencePrice: decimal.RequireFromString("65000"),
			State: storage.SingleOrderStateAcknowledged, ExchangeOrderID: &ackOrderID,
		})
		require.NoError(t, err)

		canonicalStored := PlaceOrderResponse{
			OrderID:          77801,
			ClientOrderID:    req.ClientOrderID,
			Symbol:           "BTCUSDT",
			Side:             "BUY",
			OrderType:        "MARKET",
			Status:           "FILLED",
			Quantity:         decimal.RequireFromString("1.0"),
			ExecutedQty:      decimal.RequireFromString("1.0"),
			AverageFillPrice: decimal.RequireFromString("65000"),
			TransactTime:     time.UnixMilli(1711929605000).UTC(),
		}
		canonicalBytes, err := json.Marshal(canonicalStored)
		require.NoError(t, err)

		completer := &canonicalOverrideCompleter{canonicalPayload: canonicalBytes}
		gotResp, err := completeExchangeSingleOrder(
			context.Background(),
			nil,
			store,
			completer,
			res.ReservationID,
			&ackOrderID,
			&req,
			decimal.RequireFromString("1.0"),
			nil,
			&binance.OrderResponse{
				Symbol: "BTCUSDT", OrderID: 77801, ClientOrderID: req.ClientOrderID,
				Side: "BUY", Type: "MARKET", Status: "FILLED",
				OrigQty: decimal.RequireFromString("1.0"), ExecutedQty: decimal.RequireFromString("1.0"),
				AverageFillPrice: decimal.RequireFromString("65999"), TransactTime: 1711929605000,
				Fills: []binance.Fill{{Price: decimal.RequireFromString("65999"), Qty: decimal.RequireFromString("1.0"), TradeID: 1}},
			},
			true,
		)
		require.NoError(t, err)
		require.NotNil(t, gotResp)
		assert.Equal(t, int32(1), completer.invocations.Load(), "MarkAcknowledged must succeed and invoke completer")
		assert.True(t, completer.lastLocalAvgPrice.Equal(decimal.RequireFromString("65999")))
		assert.True(t, gotResp.AverageFillPrice.Equal(decimal.RequireFromString("65000")), "expected canonical 65000, got %s", gotResp.AverageFillPrice)
		assert.True(t, gotResp.IdempotentReplay)
	})

	t.Run("R4 M3: HTTP 307/308 redirect carrying structured -2010 body classifies as rest.ErrAmbiguousSubmit and AMBIGUOUS", func(t *testing.T) {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			var postCalls, redirectCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v3/exchangeInfo":
					_, _ = w.Write([]byte(sampleExchangeInfoJSON))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
					postCalls.Add(1)
					w.Header().Set("Location", "/redirected-order")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"code":-2010,"msg":"Account has insufficient balance for requested action."}`))
				case r.URL.Path == "/redirected-order":
					redirectCalls.Add(1)
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			// Direct REST client boundary check: 3xx with -2010 body MUST wrap rest.ErrAmbiguousSubmit.
			signer := auth.NewSigner("key", "secret")
			rc := rest.NewClient(server.URL, signer, rest.WithMaxRetries(0), rest.WithTimeout(2*time.Second))
			_, restErr := rc.PlaceOrder(context.Background(), &rest.OrderRequest{
				Symbol:           "BTCUSDT",
				Side:             "BUY",
				Type:             "MARKET",
				Quantity:         decimal.RequireFromString("0.15"),
				NewClientOrderID: "t2-r4-m3-rest",
			})
			require.Error(t, restErr)
			assert.ErrorIs(t, restErr, rest.ErrAmbiguousSubmit, "HTTP %d with -2010 must wrap rest.ErrAmbiguousSubmit", status)
			assert.Equal(t, int32(1), postCalls.Load())
			assert.Equal(t, int32(0), redirectCalls.Load())

			// Manager boundary check: must transition to AMBIGUOUS (NOT REJECTED).
			postCalls.Store(0)
			store := newMemorySingleOrderStore()
			mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
			mgr.SetSingleOrderStore(store)
			mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})

			cid := "t2-r4-m3-" + uuid.NewString()[:6]
			_, err := mgr.PlaceOrder(context.Background(), &PlaceOrderRequest{
				ClientOrderID:  cid,
				Symbol:         "BTCUSDT",
				Side:           "BUY",
				Type:           "MARKET",
				Quantity:       decimal.RequireFromString("0.15"),
				ReferencePrice: decimal.RequireFromString("65000"),
			})
			require.Error(t, err)
			var durErr *SingleOrderDurabilityError
			require.True(t, errors.As(err, &durErr))
			assert.Equal(t, ErrCodeExecutionAmbiguous, durErr.Code)
			assert.Equal(t, int32(1), postCalls.Load())
			assert.Equal(t, int32(0), redirectCalls.Load())

			rec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", cid)
			require.True(t, found)
			assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)
		}
	})

	t.Run("R4 L2: PREPARED takeover permit release failure clears resp and returns durability error", func(t *testing.T) {
		var postCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v3/exchangeInfo":
				_, _ = w.Write([]byte(sampleExchangeInfoJSON))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCalls.Add(1)
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":95001,"clientOrderId":"t2-r4-l2-takeover",
					"transactTime":1711929605000,"origQty":"0.15","executedQty":"0.15",
					"cummulativeQuoteQty":"9750","status":"FILLED","type":"MARKET","side":"BUY",
					"fills":[{"price":"65000","qty":"0.15","commission":"0","commissionAsset":"USDT","tradeId":950011}]
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		origWait := singleOrderInFlightWaitTimeout
		singleOrderInFlightWaitTimeout = 20 * time.Millisecond
		t.Cleanup(func() { singleOrderInFlightWaitTimeout = origWait })

		store := newMemorySingleOrderStore()
		req := PlaceOrderRequest{
			ClientOrderID:  "t2-r4-l2-takeover",
			Symbol:         "BTCUSDT",
			Side:           "BUY",
			Type:           "MARKET",
			Quantity:       decimal.RequireFromString("0.15"),
			ReferencePrice: decimal.RequireFromString("65000"),
		}
		reqHash, reqPayload, err := computeSingleOrderRequestHash(&req, nil)
		require.NoError(t, err)
		_, _, err = store.Reserve(context.Background(), storage.SingleOrderReservation{
			Venue: "SPOT", ClientOrderID: req.ClientOrderID, RequestHash: reqHash, RequestPayload: reqPayload,
			Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET",
			RoundedQuantity: decimal.RequireFromString("0.15"), ReferencePrice: decimal.RequireFromString("65000"),
			State: storage.SingleOrderStatePrepared,
		})
		require.NoError(t, err)

		gate := &stubExecutionGate{state: storage.ExecutionStateRunning, releaseErr: errors.New("pg unlock lost on takeover")}
		mgr := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
		mgr.SetSingleOrderStore(store)
		mgr.SetSingleOrderCompleter(&fakeSingleOrderCompleter{store: store})
		mgr.SetExecutionGate(gate)

		resp, err := mgr.PlaceOrder(context.Background(), &req)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, ErrExecutionDurabilityUnavailable)
		assert.Equal(t, int32(1), postCalls.Load())
		assert.Equal(t, int32(1), gate.released.Load())
	})
}

type ordersRowTrackingCompleter struct {
	*fakeSingleOrderCompleter
}

func (c *ordersRowTrackingCompleter) CompleteSingleOrder(ctx context.Context, params CompleteSingleOrderParams) (json.RawMessage, error) {
	payload, err := c.fakeSingleOrderCompleter.CompleteSingleOrder(ctx, params)
	if err == nil && c.store != nil {
		c.store.mu.Lock()
		c.store.collidingOrderIDs[c.store.key("SPOT", params.Request.ClientOrderID)] = true
		c.store.mu.Unlock()
	}
	return payload, err
}

type collisionRaceStore struct {
	*memorySingleOrderStore
	onCollisionCheck func(ctx context.Context)
}

func (s *collisionRaceStore) ClientOrderIDExistsInOrdersOrBrackets(ctx context.Context, venue, clientOrderID string) (bool, error) {
	if s.onCollisionCheck != nil {
		s.onCollisionCheck(ctx)
	}
	return s.memorySingleOrderStore.ClientOrderIDExistsInOrdersOrBrackets(ctx, venue, clientOrderID)
}

type canonicalOverrideCompleter struct {
	canonicalPayload  json.RawMessage
	invocations       atomic.Int32
	lastLocalAvgPrice decimal.Decimal
}

func (c *canonicalOverrideCompleter) CompleteSingleOrder(_ context.Context, params CompleteSingleOrderParams) (json.RawMessage, error) {
	c.invocations.Add(1)
	c.lastLocalAvgPrice = params.Response.AverageFillPrice
	return append(json.RawMessage(nil), c.canonicalPayload...), nil
}

const singleOrderPGContractDDL = `
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE IF NOT EXISTS orders (
    order_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    client_order_id TEXT NOT NULL,
    venue TEXT NOT NULL,
    symbol TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS brackets (
    bracket_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_client_order_id TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS bracket_legs (
    leg_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    client_order_id TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS trading_decisions (
    decision_id UUID PRIMARY KEY DEFAULT gen_random_uuid()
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
);`

func TestPlaceOrderTwoIndependentManagersRealPostgresConcurrencyAndCrashMatrix(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	pool, err := storage.NewPostgresPool(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, err = pool.Exec(ctx, singleOrderPGContractDDL)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM router_single_order_reservations WHERE client_order_id LIKE 't2-mgr-%'`)
	})

	var postCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/exchangeInfo":
			_, _ = w.Write([]byte(sampleExchangeInfoJSON))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
			postCount.Add(1)
			time.Sleep(40 * time.Millisecond) // widen race window across both managers
			cid := r.URL.Query().Get("newClientOrderId")
			_, _ = w.Write([]byte(`{
				"symbol":"BTCUSDT","orderId":66001,"clientOrderId":"` + cid + `",
				"transactTime":1711929605000,"origQty":"0.15","executedQty":"0.15",
				"cummulativeQuoteQty":"9750","status":"FILLED","type":"MARKET","side":"BUY",
				"fills":[{"price":"65000","qty":"0.15","commission":"0.01","commissionAsset":"USDT","tradeId":66101}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
			cid := r.URL.Query().Get("origClientOrderId")
			_, _ = w.Write([]byte(`{
				"symbol":"BTCUSDT","orderId":66002,"clientOrderId":"` + cid + `",
				"updateTime":1711929605000,"origQty":"0.15","executedQty":"0.15",
				"cummulativeQuoteQty":"9750","status":"FILLED","type":"MARKET","side":"BUY"
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
			_, _ = w.Write([]byte(`[
				{"symbol":"BTCUSDT","id":66201,"orderId":66002,"price":"65000","qty":"0.15","commission":"0.01","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	repo1 := storage.NewSingleOrderRepo(pool)
	repo2 := storage.NewSingleOrderRepo(pool)

	completer := &pgReservationOnlyCompleter{pool: pool, repo: repo1}
	mgr1 := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
	mgr1.SetSingleOrderStore(repo1)
	mgr1.SetSingleOrderCompleter(completer)

	mgr2 := NewManager(newTestSpotClient(t, server.URL, true), nil, nil, zerolog.Nop())
	mgr2.SetSingleOrderStore(repo2)
	mgr2.SetSingleOrderCompleter(completer)

	cid := "t2-mgr-race-" + uuid.NewString()[:8]
	req := PlaceOrderRequest{
		ClientOrderID:  cid,
		Symbol:         "BTCUSDT",
		Side:           "BUY",
		Type:           "MARKET",
		Quantity:       decimal.RequireFromString("0.15"),
		ReferencePrice: decimal.RequireFromString("65000"),
	}

	var wg sync.WaitGroup
	results := make([]*PlaceOrderResponse, 2)
	errs := make([]error, 2)
	for i, mgr := range []*Manager{mgr1, mgr2} {
		wg.Add(1)
		go func(idx int, m *Manager) {
			defer wg.Done()
			rCopy := req
			results[idx], errs[idx] = m.PlaceOrder(ctx, &rCopy)
		}(i, mgr)
	}
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Equal(t, int32(1), postCount.Load(), "concurrent identical requests must produce exactly 1 Binance POST")
	assert.Equal(t, int64(66001), results[0].OrderID)
	assert.Equal(t, int64(66001), results[1].OrderID)
	assert.True(t, results[0].IdempotentReplay != results[1].IdempotentReplay)

	// Conflicting quantity must return *IdempotencyConflictError without mutating reservation.
	conflictReq := req
	conflictReq.Quantity = decimal.RequireFromString("0.25")
	_, conflictErr := mgr2.PlaceOrder(ctx, &conflictReq)
	var conflict *IdempotencyConflictError
	require.True(t, errors.As(conflictErr, &conflict))

	// Crash-recovery matrix across PREPARED / SUBMITTING / AMBIGUOUS / ACKNOWLEDGED.
	origWait := singleOrderInFlightWaitTimeout
	singleOrderInFlightWaitTimeout = 60 * time.Millisecond
	t.Cleanup(func() { singleOrderInFlightWaitTimeout = origWait })

	for _, crashState := range []string{
		storage.SingleOrderStatePrepared,
		storage.SingleOrderStateSubmitting,
		storage.SingleOrderStateAmbiguous,
		storage.SingleOrderStateAcknowledged,
	} {
		t.Run("recover_from_"+crashState, func(t *testing.T) {
			postsBefore := postCount.Load()
			crashCID := "t2-mgr-" + crashState[:4] + "-" + uuid.NewString()[:6]
			crashReq := PlaceOrderRequest{
				ClientOrderID:  crashCID,
				Symbol:         "BTCUSDT",
				Side:           "BUY",
				Type:           "MARKET",
				Quantity:       decimal.RequireFromString("0.15"),
				ReferencePrice: decimal.RequireFromString("65000"),
			}
			reqHash, reqPayload, hashErr := computeSingleOrderRequestHash(&crashReq, nil)
			require.NoError(t, hashErr)

			_, inserted, resErr := repo1.Reserve(ctx, storage.SingleOrderReservation{
				Venue:           "SPOT",
				ClientOrderID:   crashCID,
				RequestHash:     reqHash,
				RequestPayload:  reqPayload,
				Symbol:          "BTCUSDT",
				Side:            "BUY",
				OrderType:       "MARKET",
				RoundedQuantity: decimal.RequireFromString("0.15"),
				ReferencePrice:  decimal.RequireFromString("65000"),
				State:           crashState,
			})
			require.NoError(t, resErr)
			require.True(t, inserted)

			resp, err := mgr2.PlaceOrder(ctx, &crashReq)
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, "FILLED", resp.Status)
			if crashState == storage.SingleOrderStatePrepared {
				assert.Equal(t, postsBefore+1, postCount.Load())
			} else {
				// SUBMITTING/AMBIGUOUS/ACKNOWLEDGED must reconcile read-only with 0 extra POSTs.
				assert.Equal(t, postsBefore, postCount.Load())
			}
		})
	}
}

type pgReservationOnlyCompleter struct {
	pool *pgxpool.Pool
	repo *storage.SingleOrderRepo
}

func (c *pgReservationOnlyCompleter) CompleteSingleOrder(ctx context.Context, params CompleteSingleOrderParams) (json.RawMessage, error) {
	var canonical json.RawMessage
	err := storage.RunInTx(ctx, c.pool, func(tx pgx.Tx) error {
		locked, err := c.repo.GetForUpdateTx(ctx, tx, params.ReservationID)
		if err != nil {
			return err
		}
		if locked.State == storage.SingleOrderStateCompleted {
			canonical = append(json.RawMessage(nil), locked.ResponsePayload...)
			return nil
		}
		if err := c.repo.MarkCompletedTx(ctx, tx, params.ReservationID, params.Response.OrderID, params.ObservedAt, params.ResponsePayload); err != nil {
			return err
		}
		canonical = append(json.RawMessage(nil), params.ResponsePayload...)
		return nil
	})
	return canonical, err
}
