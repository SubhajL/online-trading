package orders

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"router/internal/storage"
)

func TestSingleOrderRecoveryWorkerSweepsStuckReservationsAndGuardsResume(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/order":
			cid := r.URL.Query().Get("origClientOrderId")
			if cid == "t2-rec-ok" {
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":77001,"clientOrderId":"t2-rec-ok",
					"updateTime":1711929605000,"origQty":"0.5","executedQty":"0.5",
					"cummulativeQuoteQty":"32500","status":"FILLED","type":"MARKET","side":"BUY"
				}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/myTrades":
			_, _ = w.Write([]byte(`[
				{"symbol":"BTCUSDT","id":77101,"orderId":77001,"price":"65000","qty":"0.5","commission":"0.01","commissionAsset":"USDT","time":1711929605000,"isBuyer":true}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	store := newMemorySingleOrderStore()
	completer := &fakeSingleOrderCompleter{store: store}
	reqOK, _ := json.Marshal(PlaceOrderRequest{
		ClientOrderID:  "t2-rec-ok",
		Symbol:         "BTCUSDT",
		Side:           "BUY",
		Type:           "MARKET",
		Quantity:       decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"),
	})
	reqStuck, _ := json.Marshal(PlaceOrderRequest{
		ClientOrderID:  "t2-rec-stuck",
		Symbol:         "BTCUSDT",
		Side:           "BUY",
		Type:           "MARKET",
		Quantity:       decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"),
	})

	_, _, err := store.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID:   uuid.New(),
		Venue:           "SPOT",
		ClientOrderID:   "t2-rec-ok",
		RequestHash:     "hash-ok",
		RequestPayload:  reqOK,
		Symbol:          "BTCUSDT",
		Side:            "BUY",
		OrderType:       "MARKET",
		RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice:  decimal.RequireFromString("65000"),
		State:           storage.SingleOrderStateAmbiguous,
	})
	require.NoError(t, err)
	_, _, err = store.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID:   uuid.New(),
		Venue:           "SPOT",
		ClientOrderID:   "t2-rec-stuck",
		RequestHash:     "hash-stuck",
		RequestPayload:  reqStuck,
		Symbol:          "BTCUSDT",
		Side:            "BUY",
		OrderType:       "MARKET",
		RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice:  decimal.RequireFromString("65000"),
		State:           storage.SingleOrderStateSubmitting,
	})
	require.NoError(t, err)

	worker := NewSingleOrderRecoveryWorker(
		store,
		newTestSpotClient(t, server.URL, false),
		completer,
		50*time.Millisecond,
		zerolog.Nop(),
	)

	// Before sweep, resume safety must report pending unsafe reservations.
	unsafe, count, err := worker.HasPendingUnsafe(context.Background())
	require.NoError(t, err)
	assert.True(t, unsafe)
	assert.Equal(t, 2, count)

	summary, err := worker.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, summary.Swept)
	assert.Equal(t, 1, summary.Completed)
	assert.Equal(t, 1, summary.Pending)

	// t2-rec-ok is completed, t2-rec-stuck moved to AMBIGUOUS and still blocks resume.
	okRec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-rec-ok")
	require.True(t, found)
	assert.Equal(t, storage.SingleOrderStateCompleted, okRec.State)

	stuckRec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-rec-stuck")
	require.True(t, found)
	assert.Equal(t, storage.SingleOrderStateAmbiguous, stuckRec.State)

	unsafe, count, err = worker.HasPendingUnsafe(context.Background())
	require.NoError(t, err)
	assert.True(t, unsafe)
	assert.Equal(t, 1, count)
}

type failingListStore struct {
	*memorySingleOrderStore
	listErr error
}

func (f *failingListStore) ListRecoverable(_ context.Context) ([]storage.SingleOrderReservation, error) {
	return nil, f.listErr
}

func TestCheckPendingSingleOrdersFailsClosedOnMissingRelation(t *testing.T) {
	store := &failingListStore{
		memorySingleOrderStore: newMemorySingleOrderStore(),
		listErr:                &pgconn.PgError{Code: "42P01", Message: `relation "router_single_order_reservations" does not exist`},
	}
	unsafe, _, err := CheckPendingSingleOrders(context.Background(), store)
	require.Error(t, err)
	assert.True(t, unsafe)
}

func TestSingleOrderRecoveryRejectsMismatchedExchangeOrderIDAndHandlesAckToRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/order" {
			cid := r.URL.Query().Get("origClientOrderId")
			if cid == "t2-rec-mismatch" {
				// Return foreign orderId 999 != acknowledged 100.
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":999,"clientOrderId":"t2-rec-mismatch",
					"updateTime":1711929605000,"origQty":"0.5","executedQty":"0.5",
					"cummulativeQuoteQty":"32500","status":"FILLED","type":"MARKET","side":"BUY"
				}`))
				return
			}
			if cid == "t2-rec-ack-rej" {
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":200,"clientOrderId":"t2-rec-ack-rej",
					"updateTime":1711929605000,"origQty":"0.5","executedQty":"0",
					"status":"REJECTED","type":"MARKET","side":"BUY"
				}`))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	store := newMemorySingleOrderStore()
	completer := &fakeSingleOrderCompleter{store: store}
	origID100 := int64(100)
	origID200 := int64(200)

	p1, _ := json.Marshal(PlaceOrderRequest{ClientOrderID: "t2-rec-mismatch", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("0.5"), ReferencePrice: decimal.RequireFromString("65000")})
	_, _, err := store.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID: uuid.New(), Venue: "SPOT", ClientOrderID: "t2-rec-mismatch", RequestHash: "h1", RequestPayload: p1,
		Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET", RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"), State: storage.SingleOrderStateAcknowledged, ExchangeOrderID: &origID100,
	})
	require.NoError(t, err)

	p2, _ := json.Marshal(PlaceOrderRequest{ClientOrderID: "t2-rec-ack-rej", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("0.5"), ReferencePrice: decimal.RequireFromString("65000")})
	_, _, err = store.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID: uuid.New(), Venue: "SPOT", ClientOrderID: "t2-rec-ack-rej", RequestHash: "h2", RequestPayload: p2,
		Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET", RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"), State: storage.SingleOrderStateAcknowledged, ExchangeOrderID: &origID200,
	})
	require.NoError(t, err)

	worker := NewSingleOrderRecoveryWorker(store, newTestSpotClient(t, server.URL, false), completer, 50*time.Millisecond, zerolog.Nop())
	summary, err := worker.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, summary.Swept)
	assert.Equal(t, 1, summary.Rejected)
	assert.Equal(t, 1, summary.Pending)
	assert.Equal(t, 1, summary.Errors)

	// Mismatched reservation kept immutable exchange_order_id=100 and stayed ACKNOWLEDGED.
	mismatchRec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-rec-mismatch")
	require.True(t, found)
	assert.Equal(t, storage.SingleOrderStateAcknowledged, mismatchRec.State)
	require.NotNil(t, mismatchRec.ExchangeOrderID)
	assert.Equal(t, int64(100), *mismatchRec.ExchangeOrderID)

	// ACKNOWLEDGED -> REJECTED succeeded cleanly.
	rejRec, found, _ := store.GetByClientOrderID(context.Background(), "SPOT", "t2-rec-ack-rej")
	require.True(t, found)
	assert.Equal(t, storage.SingleOrderStateRejected, rejRec.State)
}

type hookSingleOrderStore struct {
	*memorySingleOrderStore
	onMarkRejected  func(reservationID uuid.UUID)
	onMarkAmbiguous func(ctx context.Context)
}

func (h *hookSingleOrderStore) MarkRejected(
	ctx context.Context,
	reservationID uuid.UUID,
	expectedExchangeOrderID *int64,
	reason string,
) (bool, error) {
	if h.onMarkRejected != nil {
		h.onMarkRejected(reservationID)
	}
	return h.memorySingleOrderStore.MarkRejected(ctx, reservationID, expectedExchangeOrderID, reason)
}

func (h *hookSingleOrderStore) MarkAmbiguous(ctx context.Context, reservationID uuid.UUID, reason string) error {
	if h.onMarkAmbiguous != nil {
		h.onMarkAmbiguous(ctx)
	}
	return h.memorySingleOrderStore.MarkAmbiguous(ctx, reservationID, reason)
}

func TestSingleOrderRecoveryStaleRejectGuardAndActiveContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/order" {
			switch r.URL.Query().Get("origClientOrderId") {
			case "t2-stale-rej":
				// Exchange reports REJECTED for order B (200) while another worker acknowledges order A (100).
				_, _ = w.Write([]byte(`{
					"symbol":"BTCUSDT","orderId":200,"clientOrderId":"t2-stale-rej",
					"updateTime":1711929605000,"origQty":"0.5","executedQty":"0",
					"status":"REJECTED","type":"MARKET","side":"BUY"
				}`))
				return
			case "t2-notfound-ctx":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	baseStore := newMemorySingleOrderStore()
	var ambigCtxErr error
	var ambigCtxHasDeadline bool
	hookedStore := &hookSingleOrderStore{
		memorySingleOrderStore: baseStore,
		onMarkRejected: func(reservationID uuid.UUID) {
			// Simulate concurrent worker acknowledging exchange order A (100) before stale reject of order B (200).
			_ = baseStore.MarkAcknowledged(context.Background(), reservationID, 100, time.Now().UTC())
		},
		onMarkAmbiguous: func(ctx context.Context) {
			ambigCtxErr = ctx.Err()
			_, ambigCtxHasDeadline = ctx.Deadline()
		},
	}

	p1, _ := json.Marshal(PlaceOrderRequest{ClientOrderID: "t2-stale-rej", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("0.5"), ReferencePrice: decimal.RequireFromString("65000")})
	_, _, err := baseStore.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID: uuid.New(), Venue: "SPOT", ClientOrderID: "t2-stale-rej", RequestHash: "h1", RequestPayload: p1,
		Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET", RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"), State: storage.SingleOrderStateSubmitting,
	})
	require.NoError(t, err)

	p2, _ := json.Marshal(PlaceOrderRequest{ClientOrderID: "t2-notfound-ctx", Symbol: "BTCUSDT", Side: "BUY", Type: "MARKET", Quantity: decimal.RequireFromString("0.5"), ReferencePrice: decimal.RequireFromString("65000")})
	_, _, err = baseStore.Reserve(context.Background(), storage.SingleOrderReservation{
		ReservationID: uuid.New(), Venue: "SPOT", ClientOrderID: "t2-notfound-ctx", RequestHash: "h2", RequestPayload: p2,
		Symbol: "BTCUSDT", Side: "BUY", OrderType: "MARKET", RoundedQuantity: decimal.RequireFromString("0.5"),
		ReferencePrice: decimal.RequireFromString("65000"), State: storage.SingleOrderStateSubmitting,
	})
	require.NoError(t, err)

	worker := NewSingleOrderRecoveryWorker(
		hookedStore,
		newTestSpotClient(t, server.URL, false),
		&fakeSingleOrderCompleter{store: baseStore},
		50*time.Millisecond,
		zerolog.Nop(),
	)
	summary, err := worker.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, summary.Swept)
	assert.Equal(t, 0, summary.Rejected)
	assert.Equal(t, 2, summary.Pending)
	assert.Equal(t, 1, summary.Errors)

	// HIGH-3: Order A (100) remained ACKNOWLEDGED and was NOT clobbered by stale reject of order B (200).
	recA, found, _ := baseStore.GetByClientOrderID(context.Background(), "SPOT", "t2-stale-rej")
	require.True(t, found)
	assert.Equal(t, storage.SingleOrderStateAcknowledged, recA.State)
	require.NotNil(t, recA.ExchangeOrderID)
	assert.Equal(t, int64(100), *recA.ExchangeOrderID)

	// R2-L1: MarkAmbiguous on -2013 ran with active per-reservation deadline context.
	assert.NoError(t, ambigCtxErr)
	assert.True(t, ambigCtxHasDeadline)
}

func TestSingleOrderRecoveryRejectsNonPositiveOrigQtyAndContradictoryZeroExecWithFills(t *testing.T) {
	cases := []struct {
		name string
		cid  string
		resp string
	}{
		{
			name: "H1 zero origQty REJECTED",
			cid:  "t2-r4-rec-orig0",
			resp: `{"symbol":"BTCUSDT","orderId":81001,"clientOrderId":"t2-r4-rec-orig0","updateTime":1711929605000,"origQty":"0","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY"}`,
		},
		{
			name: "H1 negative origQty REJECTED",
			cid:  "t2-r4-rec-origneg",
			resp: `{"symbol":"BTCUSDT","orderId":81002,"clientOrderId":"t2-r4-rec-origneg","updateTime":1711929605000,"origQty":"-1","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY"}`,
		},
		{
			name: "H1 omitted origQty CANCELED",
			cid:  "t2-r4-rec-origomit",
			resp: `{"symbol":"BTCUSDT","orderId":81003,"clientOrderId":"t2-r4-rec-origomit","updateTime":1711929605000,"executedQty":"0","status":"CANCELED","type":"MARKET","side":"BUY"}`,
		},
		{
			name: "H2 zero executedQty with positive fill CANCELED",
			cid:  "t2-r4-rec-h2-can",
			resp: `{"symbol":"BTCUSDT","orderId":81004,"clientOrderId":"t2-r4-rec-h2-can","updateTime":1711929605000,"origQty":"0.5","executedQty":"0","status":"CANCELED","type":"MARKET","side":"BUY","fills":[{"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","tradeId":810041}]}`,
		},
		{
			name: "H2 zero executedQty with positive fill EXPIRED",
			cid:  "t2-r4-rec-h2-exp",
			resp: `{"symbol":"BTCUSDT","orderId":81005,"clientOrderId":"t2-r4-rec-h2-exp","updateTime":1711929605000,"origQty":"0.5","executedQty":"0","status":"EXPIRED","type":"MARKET","side":"BUY","fills":[{"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","tradeId":810051}]}`,
		},
		{
			name: "H2 zero executedQty with positive fill REJECTED",
			cid:  "t2-r4-rec-h2-rej",
			resp: `{"symbol":"BTCUSDT","orderId":81006,"clientOrderId":"t2-r4-rec-h2-rej","updateTime":1711929605000,"origQty":"0.5","executedQty":"0","status":"REJECTED","type":"MARKET","side":"BUY","fills":[{"price":"65000","qty":"0.5","commission":"0","commissionAsset":"USDT","tradeId":810061}]}`,
		},
	}

	respByCID := make(map[string]string, len(cases))
	for _, tc := range cases {
		respByCID[tc.cid] = tc.resp
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v3/order" {
			if body, ok := respByCID[r.URL.Query().Get("origClientOrderId")]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemorySingleOrderStore()
			completer := &fakeSingleOrderCompleter{store: store}
			payload, err := json.Marshal(PlaceOrderRequest{
				ClientOrderID:  tc.cid,
				Symbol:         "BTCUSDT",
				Side:           "BUY",
				Type:           "MARKET",
				Quantity:       decimal.RequireFromString("0.5"),
				ReferencePrice: decimal.RequireFromString("65000"),
			})
			require.NoError(t, err)

			_, _, err = store.Reserve(context.Background(), storage.SingleOrderReservation{
				ReservationID:   uuid.New(),
				Venue:           "SPOT",
				ClientOrderID:   tc.cid,
				RequestHash:     "hash-" + tc.cid,
				RequestPayload:  payload,
				Symbol:          "BTCUSDT",
				Side:            "BUY",
				OrderType:       "MARKET",
				RoundedQuantity: decimal.RequireFromString("0.5"),
				ReferencePrice:  decimal.RequireFromString("65000"),
				State:           storage.SingleOrderStateAmbiguous,
			})
			require.NoError(t, err)

			worker := NewSingleOrderRecoveryWorker(
				store,
				newTestSpotClient(t, server.URL, false),
				completer,
				50*time.Millisecond,
				zerolog.Nop(),
			)
			summary, err := worker.SweepOnce(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, summary.Swept)
			assert.Equal(t, 0, summary.Completed)
			assert.Equal(t, 0, summary.Rejected)
			assert.Equal(t, 1, summary.Pending)
			assert.Equal(t, 1, summary.Errors)
			assert.Empty(t, completer.completed)

			rec, found, err := store.GetByClientOrderID(context.Background(), "SPOT", tc.cid)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, storage.SingleOrderStateAmbiguous, rec.State)

			unsafe, count, err := worker.HasPendingUnsafe(context.Background())
			require.NoError(t, err)
			assert.True(t, unsafe)
			assert.Equal(t, 1, count)
		})
	}
}
