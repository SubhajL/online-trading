package binance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"router/internal/auth"
	"router/internal/rest"
)

func TestRoundPrice(t *testing.T) {
	tests := []struct {
		name     string
		price    string
		tickSize string
		minPrice string
		maxPrice string
		expected string
	}{
		{
			name:     "round to tick size",
			price:    "100.12345",
			tickSize: "0.01",
			minPrice: "0.01",
			maxPrice: "1000000",
			expected: "100.12",
		},
		{
			name:     "round up to tick size",
			price:    "100.126",
			tickSize: "0.01",
			minPrice: "0.01",
			maxPrice: "1000000",
			expected: "100.13",
		},
		{
			name:     "below min price",
			price:    "0.001",
			tickSize: "0.01",
			minPrice: "0.01",
			maxPrice: "1000000",
			expected: "0.01",
		},
		{
			name:     "above max price",
			price:    "2000000",
			tickSize: "0.01",
			minPrice: "0.01",
			maxPrice: "1000000",
			expected: "1000000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := &ExchangeInfoCache{
				cache: map[string]*SymbolInfo{
					"BTCUSDT": {
						Symbol:    "BTCUSDT",
						TickSize:  decimal.RequireFromString(tt.tickSize),
						MinPrice:  decimal.RequireFromString(tt.minPrice),
						MaxPrice:  decimal.RequireFromString(tt.maxPrice),
						IsFutures: false,
					},
				},
				cacheTime: time.Now(),
				cacheTTL:  time.Hour,
			}

			price := decimal.RequireFromString(tt.price)
			rounded, err := cache.RoundPrice(context.Background(), "BTCUSDT", price, false)

			require.NoError(t, err)
			assert.Equal(t, tt.expected, rounded.String())
		})
	}
}

func TestRoundQuantity(t *testing.T) {
	tests := []struct {
		name        string
		quantity    string
		stepSize    string
		minQuantity string
		maxQuantity string
		expected    string
		wantErr     error
	}{
		{
			name:        "round to step size",
			quantity:    "1.12345",
			stepSize:    "0.001",
			minQuantity: "0.001",
			maxQuantity: "9000",
			expected:    "1.123",
		},
		{
			name:        "floor to step size",
			quantity:    "1.12399",
			stepSize:    "0.001",
			minQuantity: "0.001",
			maxQuantity: "9000",
			expected:    "1.123",
		},
		{
			name:        "below min quantity errors",
			quantity:    "0.0001",
			stepSize:    "0.001",
			minQuantity: "0.001",
			maxQuantity: "9000",
			wantErr:     ErrQtyBelowMin,
		},
		{
			name:        "above max quantity errors",
			quantity:    "10000",
			stepSize:    "0.001",
			minQuantity: "0.001",
			maxQuantity: "9000",
			wantErr:     ErrQtyAboveMax,
		},
		{
			name:        "exact step multiple",
			quantity:    "1.5",
			stepSize:    "0.1",
			minQuantity: "0.1",
			maxQuantity: "9000",
			expected:    "1.5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := &ExchangeInfoCache{
				cache: map[string]*SymbolInfo{
					"BTCUSDT": {
						Symbol:      "BTCUSDT",
						StepSize:    decimal.RequireFromString(tt.stepSize),
						MinQuantity: decimal.RequireFromString(tt.minQuantity),
						MaxQuantity: decimal.RequireFromString(tt.maxQuantity),
						IsFutures:   false,
					},
				},
				cacheTime: time.Now(),
				cacheTTL:  time.Hour,
			}

			quantity := decimal.RequireFromString(tt.quantity)
			rounded, err := cache.RoundQuantity(context.Background(), "BTCUSDT", quantity, false)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, rounded.String())
		})
	}
}

func TestValidateNotional(t *testing.T) {
	tests := []struct {
		name        string
		price       string
		quantity    string
		minNotional string
		expectError bool
	}{
		{
			name:        "valid notional",
			price:       "50000",
			quantity:    "0.001",
			minNotional: "10",
			expectError: false,
		},
		{
			name:        "below min notional",
			price:       "50000",
			quantity:    "0.0001",
			minNotional: "10",
			expectError: true,
		},
		{
			name:        "exactly min notional",
			price:       "100",
			quantity:    "0.1",
			minNotional: "10",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := &ExchangeInfoCache{
				cache: map[string]*SymbolInfo{
					"BTCUSDT": {
						Symbol:      "BTCUSDT",
						MinNotional: decimal.RequireFromString(tt.minNotional),
						IsFutures:   false,
					},
				},
				cacheTime: time.Now(),
				cacheTTL:  time.Hour,
			}

			price := decimal.RequireFromString(tt.price)
			quantity := decimal.RequireFromString(tt.quantity)
			err := cache.ValidateNotional(context.Background(), "BTCUSDT", price, quantity, false)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCalculatePrecision(t *testing.T) {
	tests := []struct {
		stepSize string
		expected int
	}{
		{"1", 0},
		{"0.1", 1},
		{"0.01", 2},
		{"0.001", 3},
		{"0.00001", 5},
		{"0.00000001", 8},
		{"0", 8}, // Default
	}

	for _, tt := range tests {
		t.Run("step_"+tt.stepSize, func(t *testing.T) {
			stepSize := decimal.RequireFromString(tt.stepSize)
			precision := calculatePrecision(stepSize)
			assert.Equal(t, tt.expected, precision)
		})
	}
}

func TestSymbolValidation(t *testing.T) {
	cache := &ExchangeInfoCache{
		cache: map[string]*SymbolInfo{
			"BTCUSDT": {
				Symbol:    "BTCUSDT",
				IsFutures: false,
			},
		},
		futuresCache: map[string]*SymbolInfo{
			"BTCUSDT-PERP": {
				Symbol:    "BTCUSDT-PERP",
				IsFutures: true,
			},
		},
		cacheTime: time.Now(),
		cacheTTL:  time.Hour,
	}

	// Test spot symbol as spot - should work
	info, err := cache.GetSymbolInfo(context.Background(), "BTCUSDT", false)
	require.NoError(t, err)
	assert.Equal(t, "BTCUSDT", info.Symbol)
	assert.False(t, info.IsFutures)

	// Test futures symbol as futures - should work
	info, err = cache.GetSymbolInfo(context.Background(), "BTCUSDT-PERP", true)
	require.NoError(t, err)
	assert.Equal(t, "BTCUSDT-PERP", info.Symbol)
	assert.True(t, info.IsFutures)

	// Test spot symbol as futures - should fail
	_, err = cache.GetSymbolInfo(context.Background(), "BTCUSDT", true)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found on futures")

	// Test unknown symbol - should fail
	_, err = cache.GetSymbolInfo(context.Background(), "UNKNOWN", false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRoundPriceDirectional(t *testing.T) {
	cache := &ExchangeInfoCache{
		cache: map[string]*SymbolInfo{
			"BTCUSDT": {
				Symbol:    "BTCUSDT",
				TickSize:  decimal.RequireFromString("0.10"),
				MinPrice:  decimal.RequireFromString("0.10"),
				MaxPrice:  decimal.RequireFromString("1000000"),
				IsFutures: false,
			},
		},
		cacheTime: time.Now(),
		cacheTTL:  time.Hour,
	}

	tests := []struct {
		name     string
		price    string
		dir      RoundDir
		expected string
	}{
		{"up rounds away", "100.01", RoundUp, "100.1"},
		{"down rounds toward zero", "100.19", RoundDown, "100.1"},
		{"exact tick unchanged up", "100.1", RoundUp, "100.1"},
		{"exact tick unchanged down", "100.1", RoundDown, "100.1"},
		{"nearest rounds half up", "100.15", RoundNearest, "100.2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			price := decimal.RequireFromString(tt.price)
			rounded, err := cache.RoundPriceDirectional(context.Background(), "BTCUSDT", price, tt.dir, false)
			require.NoError(t, err)
			assert.True(t, rounded.Equal(decimal.RequireFromString(tt.expected)),
				"got %s want %s", rounded, tt.expected)
		})
	}
}

func TestRefreshCacheParsesRealFiltersAndFetchesFutures(t *testing.T) {
	spotServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/exchangeInfo", r.URL.Path)
		_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
			{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","baseAssetPrecision":8,
			 "quoteAsset":"USDT","quoteAssetPrecision":8,
			 "filters":[
				{"filterType":"PRICE_FILTER","minPrice":"0.01000000","maxPrice":"1000000.00000000","tickSize":"0.01000000"},
				{"filterType":"LOT_SIZE","minQty":"0.00001000","maxQty":"9000.00000000","stepSize":"0.00001000"},
				{"filterType":"NOTIONAL","minNotional":"5.00000000"}
			 ]}]}`))
	}))
	defer spotServer.Close()

	futuresServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/fapi/v1/exchangeInfo", r.URL.Path)
		_, _ = w.Write([]byte(`{"serverTime":1,"symbols":[
			{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT",
			 "pricePrecision":2,"quantityPrecision":3,
			 "filters":[
				{"filterType":"PRICE_FILTER","minPrice":"556.80","maxPrice":"4529764","tickSize":"0.10"},
				{"filterType":"LOT_SIZE","minQty":"0.001","maxQty":"1000","stepSize":"0.001"},
				{"filterType":"MIN_NOTIONAL","notional":"100"}
			 ]}]}`))
	}))
	defer futuresServer.Close()

	cache := NewExchangeInfoCache(
		rest.NewClient(spotServer.URL, nil),
		rest.NewClient(futuresServer.URL, nil),
		time.Hour,
		zerolog.Nop(),
	)

	spotInfo, err := cache.GetSymbolInfo(context.Background(), "BTCUSDT", false)
	require.NoError(t, err)
	assert.Equal(t, "0.01", spotInfo.TickSize.String())
	assert.Equal(t, "0.00001", spotInfo.StepSize.String())
	assert.Equal(t, "5", spotInfo.MinNotional.String())
	assert.False(t, spotInfo.IsFutures)

	// Regression: the deployed wiring produced an always-empty futures cache,
	// failing every futures bracket at the rounding step.
	futuresInfo, err := cache.GetSymbolInfo(context.Background(), "BTCUSDT", true)
	require.NoError(t, err)
	assert.Equal(t, "0.1", futuresInfo.TickSize.String())
	assert.Equal(t, "0.001", futuresInfo.StepSize.String())
	assert.Equal(t, "100", futuresInfo.MinNotional.String())
	assert.True(t, futuresInfo.IsFutures)
}

func TestRefreshCacheSurvivesFuturesOutage(t *testing.T) {
	spotServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
			{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","baseAssetPrecision":8,
			 "quoteAsset":"USDT","quoteAssetPrecision":8,
			 "filters":[{"filterType":"LOT_SIZE","minQty":"0.00001","maxQty":"9000","stepSize":"0.00001"}]}]}`))
	}))
	defer spotServer.Close()

	futuresServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer futuresServer.Close()

	cache := NewExchangeInfoCache(
		rest.NewClient(spotServer.URL, nil),
		rest.NewClient(futuresServer.URL, nil),
		time.Hour,
		zerolog.Nop(),
	)

	spotInfo, err := cache.GetSymbolInfo(context.Background(), "BTCUSDT", false)
	require.NoError(t, err)
	assert.Equal(t, "0.00001", spotInfo.StepSize.String())

	_, err = cache.GetSymbolInfo(context.Background(), "BTCUSDT", true)
	assert.Error(t, err)
}

func TestValidateAndRoundMarketOrderFilters(t *testing.T) {
	spotServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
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
				{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"0.00000000"},
				{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
			 ]},
			{"symbol":"NOFILTERUSDT","status":"TRADING","baseAsset":"NF","baseAssetPrecision":8,
			 "quoteAsset":"USDT","quoteAssetPrecision":8,
			 "filters":[
				{"filterType":"LOT_SIZE","minQty":"1","maxQty":"1000","stepSize":"1"}
			 ]}
		]}`))
	}))
	defer spotServer.Close()

	cache := NewExchangeInfoCache(
		rest.NewClient(spotServer.URL, nil),
		nil,
		time.Hour,
		zerolog.Nop(),
	)

	t.Run("uses MARKET_LOT_SIZE step and maxQty over LOT_SIZE", func(t *testing.T) {
		rounded, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			decimal.RequireFromString("1.23456"),
			decimal.RequireFromString("65000"),
		)
		require.NoError(t, err)
		assert.Equal(t, "1.234", rounded.String())

		// Exceeds MARKET_LOT_SIZE maxQty=100 even though LOT_SIZE maxQty=9000
		_, err = cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			decimal.RequireFromString("101"),
			decimal.RequireFromString("10"),
		)
		require.ErrorIs(t, err, ErrQtyAboveMax)
	})

	t.Run("enforces minNotional and maxNotional on market orders", func(t *testing.T) {
		// 0.001 * 5000 = 5 < minNotional 10
		_, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			decimal.RequireFromString("0.001"),
			decimal.RequireFromString("5000"),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "below minimum")

		// 10 * 60000 = 600000 > maxNotional 500000
		_, err = cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			decimal.RequireFromString("10"),
			decimal.RequireFromString("60000"),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum")
	})

	t.Run("supports large DOGE quantities above 100000 with zero MARKET_LOT_SIZE stepSize fallback", func(t *testing.T) {
		rounded, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"DOGEUSDT",
			decimal.RequireFromString("150000.75"),
			decimal.RequireFromString("0.15"),
		)
		require.NoError(t, err)
		assert.Equal(t, "150000", rounded.String())
	})

	t.Run("fails closed when notional filter is missing", func(t *testing.T) {
		_, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"NOFILTERUSDT",
			decimal.RequireFromString("10"),
			decimal.RequireFromString("10"),
		)
		require.Error(t, err)
	})

	t.Run("fails closed when cache is nil", func(t *testing.T) {
		var nilCache *ExchangeInfoCache
		_, err := nilCache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			decimal.RequireFromString("1"),
			decimal.RequireFromString("65000"),
		)
		require.Error(t, err)
	})

	t.Run("fails closed on malformed filter numbers and zero maxQty and intersects LOT_SIZE with MARKET_LOT_SIZE", func(t *testing.T) {
		badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
				{"symbol":"BADNOTIONAL","status":"TRADING","baseAsset":"B","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"1000","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"invalid","applyMinToMarket":true}
				 ]},
				{"symbol":"ZEROMAX","status":"TRADING","baseAsset":"Z","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"0","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","applyMinToMarket":true}
				 ]},
				{"symbol":"INTERSECT","status":"TRADING","baseAsset":"I","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"0.5","maxQty":"50","stepSize":"0.1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"0.1","maxQty":"100","stepSize":"0.01"},
					{"filterType":"MIN_NOTIONAL","minNotional":"10","applyToMarket":true}
				 ]}
			]}`))
		}))
		defer badServer.Close()

		badCache := NewExchangeInfoCache(rest.NewClient(badServer.URL, nil), nil, time.Hour, zerolog.Nop())

		_, err := badCache.ValidateAndRoundMarketOrder(context.Background(), "BADNOTIONAL", decimal.RequireFromString("10"), decimal.RequireFromString("10"))
		require.ErrorIs(t, err, ErrMarketFilterInvalid)

		_, err = badCache.ValidateAndRoundMarketOrder(context.Background(), "ZEROMAX", decimal.RequireFromString("10"), decimal.RequireFromString("10"))
		require.ErrorIs(t, err, ErrMarketFilterInvalid)

		// INTERSECT: LOT_SIZE maxQty=50 is stricter than MARKET_LOT_SIZE maxQty=100; LOT_SIZE minQty=0.5 is stricter than 0.1.
		_, err = badCache.ValidateAndRoundMarketOrder(context.Background(), "INTERSECT", decimal.RequireFromString("60"), decimal.RequireFromString("10"))
		require.ErrorIs(t, err, ErrQtyAboveMax)
		_, err = badCache.ValidateAndRoundMarketOrder(context.Background(), "INTERSECT", decimal.RequireFromString("0.2"), decimal.RequireFromString("100"))
		require.ErrorIs(t, err, ErrQtyBelowMin)
		rounded, err := badCache.ValidateAndRoundMarketOrder(context.Background(), "INTERSECT", decimal.RequireFromString("10.19"), decimal.RequireFromString("10"))
		require.NoError(t, err)
		assert.Equal(t, "10.1", rounded.String())
	})

	t.Run("R3 HIGH-5: computes exact decimal LCM step grid and fails closed on zero maxNotional when ApplyMaxNotionalToMarket is true", func(t *testing.T) {
		lcmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
				{"symbol":"LCMUSDT","status":"TRADING","baseAsset":"LCM","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"0.05","maxQty":"500000","stepSize":"0.05"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"0.02","maxQty":"500000","stepSize":"0.02"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"LCM32USDT","status":"TRADING","baseAsset":"L32","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"0.003","maxQty":"100","stepSize":"0.003"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"0.02","maxQty":"100","stepSize":"0.02"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"100000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"ZEROMAXNOT","status":"TRADING","baseAsset":"ZM","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"1000","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"0","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"OMITMAXNOT","status":"TRADING","baseAsset":"OM","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"1000","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]}
			]}`))
		}))
		defer lcmServer.Close()

		lcmCache := NewExchangeInfoCache(rest.NewClient(lcmServer.URL, nil), nil, time.Hour, zerolog.Nop())

		// 0.05 and 0.02 -> LCM is 0.10; 150000.05 MUST floor to 150000.00 so both remainders are 0.
		rounded, err := lcmCache.ValidateAndRoundMarketOrder(
			context.Background(),
			"LCMUSDT",
			decimal.RequireFromString("150000.05"),
			decimal.RequireFromString("1"),
		)
		require.NoError(t, err)
		assert.True(t, rounded.Equal(decimal.RequireFromString("150000")), "got %s", rounded)
		assert.True(t, rounded.Mod(decimal.RequireFromString("0.05")).IsZero())
		assert.True(t, rounded.Mod(decimal.RequireFromString("0.02")).IsZero())

		// 0.003 and 0.02 -> LCM is 0.06; 1.00 floors to 0.96.
		rounded32, err := lcmCache.ValidateAndRoundMarketOrder(
			context.Background(),
			"LCM32USDT",
			decimal.RequireFromString("1.00"),
			decimal.RequireFromString("100"),
		)
		require.NoError(t, err)
		assert.True(t, rounded32.Equal(decimal.RequireFromString("0.96")), "got %s", rounded32)
		assert.True(t, rounded32.Mod(decimal.RequireFromString("0.003")).IsZero())
		assert.True(t, rounded32.Mod(decimal.RequireFromString("0.02")).IsZero())

		// ApplyMaxNotionalToMarket=true with zero or omitted maxNotional MUST fail closed.
		_, err = lcmCache.ValidateAndRoundMarketOrder(context.Background(), "ZEROMAXNOT", decimal.RequireFromString("10"), decimal.RequireFromString("10"))
		require.ErrorIs(t, err, ErrMarketFilterInvalid)
		_, err = lcmCache.ValidateAndRoundMarketOrder(context.Background(), "OMITMAXNOT", decimal.RequireFromString("10"), decimal.RequireFromString("10"))
		require.ErrorIs(t, err, ErrMarketFilterInvalid)
	})

	t.Run("R3 T1-L1/T1-L2: distinguishes ErrSymbolNotFound (400) from ErrExchangeInfoUnavail (503) and nil cache", func(t *testing.T) {
		// Unknown symbol on healthy cache -> ErrMarketFilterInvalid, NOT ErrExchangeInfoUnavail.
		_, err := cache.ValidateAndRoundMarketOrder(context.Background(), "NOSUCHUSDT", decimal.RequireFromString("1"), decimal.RequireFromString("100"))
		require.ErrorIs(t, err, ErrMarketFilterInvalid)
		assert.False(t, err == ErrExchangeInfoUnavail)
		assert.NotErrorIs(t, err, ErrExchangeInfoUnavail)

		// Outage during cache refresh -> ErrExchangeInfoUnavail.
		downServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer downServer.Close()
		downCache := NewExchangeInfoCache(rest.NewClient(downServer.URL, nil, rest.WithMaxRetries(0)), nil, time.Hour, zerolog.Nop())
		_, err = downCache.ValidateAndRoundMarketOrder(context.Background(), "BTCUSDT", decimal.RequireFromString("1"), decimal.RequireFromString("65000"))
		require.ErrorIs(t, err, ErrExchangeInfoUnavail)

		// Client with nil ExchangeInfoCache wraps ErrExchangeInfoUnavail.
		signer := auth.NewSigner("k", "s")
		c, err := NewClient(spotServer.URL, signer, rest.NewClient(spotServer.URL, signer, rest.WithMaxRetries(0)), zerolog.Nop())
		require.NoError(t, err)
		_, err = c.ValidateAndRoundMarketOrder(context.Background(), "BTCUSDT", decimal.RequireFromString("1"), decimal.RequireFromString("65000"))
		require.ErrorIs(t, err, ErrExchangeInfoUnavail)
	})

	t.Run("R3 HIGH-4: PrepareValidatedSpotMarketOrder token prevents forgery and submits with zero second cache lookup", func(t *testing.T) {
		var infoCalls atomic.Int32
		var postCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/exchangeInfo":
				if infoCalls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
						{"symbol":"DOGEUSDT","status":"TRADING","baseAsset":"DOGE","baseAssetPrecision":8,
						 "quoteAsset":"USDT","quoteAssetPrecision":8,
						 "filters":[
							{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
							{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"0"},
							{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
						 ]}
					]}`))
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/order":
				postCalls.Add(1)
				_, _ = w.Write([]byte(`{"symbol":"DOGEUSDT","orderId":42,"clientOrderId":"tok-1","transactTime":1711929605000,"origQty":"150000","executedQty":"150000","cummulativeQuoteQty":"22500","status":"FILLED","type":"MARKET","side":"BUY"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		signer := auth.NewSigner("k", "s")
		rc := rest.NewClient(server.URL, signer, rest.WithMaxRetries(0))
		clientA, err := NewClient(server.URL, signer, rc, zerolog.Nop())
		require.NoError(t, err)
		clientB, err := NewClient(server.URL, signer, rc, zerolog.Nop())
		require.NoError(t, err)
		// Tiny TTL so cache is already expired before PlaceValidatedSpotMarketOrder runs.
		clientA.SetExchangeInfoCache(NewExchangeInfoCache(rc, nil, time.Nanosecond, zerolog.Nop()))

		// Forged zero-value token must be rejected.
		_, err = clientA.PlaceValidatedSpotMarketOrder(context.Background(), ValidatedSpotMarketOrder{})
		require.ErrorIs(t, err, ErrMarketFilterInvalid)

		validated, err := clientA.PrepareValidatedSpotMarketOrder(
			context.Background(),
			SpotOrderRequest{
				Symbol:           "DOGEUSDT",
				Side:             "BUY",
				Type:             "MARKET",
				Quantity:         decimal.RequireFromString("150000.9"),
				NewClientOrderID: "tok-1",
				NewOrderRespType: "FULL",
			},
			decimal.RequireFromString("0.15"),
		)
		require.NoError(t, err)
		assert.Equal(t, "150000", validated.Quantity().String())
		assert.Equal(t, int32(1), infoCalls.Load())

		// Token from clientA cannot be submitted through clientB.
		_, err = clientB.PlaceValidatedSpotMarketOrder(context.Background(), validated)
		require.ErrorIs(t, err, ErrMarketFilterInvalid)

		// Even though cache TTL expired and /exchangeInfo now returns 500, PlaceValidatedSpotMarketOrder
		// makes zero second cache refresh and posts directly.
		time.Sleep(2 * time.Millisecond)
		resp, err := clientA.PlaceValidatedSpotMarketOrder(context.Background(), validated)
		require.NoError(t, err)
		assert.Equal(t, int64(42), resp.OrderID)
		assert.Equal(t, int32(1), infoCalls.Load())
		assert.Equal(t, int32(1), postCalls.Load())
	})

	t.Run("R4 H3: exact arbitrary-precision QuoRem flooring never rounds UP on >16-digit decimals", func(t *testing.T) {
		// 0.99999999999999999 with stepSize=1 and minQty=1 (DOGEUSDT):
		// Div(1).Floor() rounded UP to 1 due to DivisionPrecision=16; QuoRem must floor to 0 -> ErrQtyBelowMin.
		_, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"DOGEUSDT",
			decimal.RequireFromString("0.99999999999999999"),
			decimal.RequireFromString("10"),
		)
		require.ErrorIs(t, err, ErrQtyBelowMin)

		// 0.14999999999999999999 with stepSize=0.001 (BTCUSDT):
		// Must floor to 0.149 <= requested quantity, never 0.150.
		reqQty := decimal.RequireFromString("0.14999999999999999999")
		rounded, err := cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"BTCUSDT",
			reqQty,
			decimal.RequireFromString("65000"),
		)
		require.NoError(t, err)
		assert.True(t, rounded.LessThanOrEqual(reqQty), "rounded %s exceeded requested %s", rounded, reqQty)
		assert.Equal(t, "0.149", rounded.String())
	})

	t.Run("R4 H4: validates LOT_SIZE and MARKET_LOT_SIZE independently when both are declared", func(t *testing.T) {
		h4Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"timezone":"UTC","serverTime":1,"symbols":[
				{"symbol":"MKTOMITMAX","status":"TRADING","baseAsset":"M1","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"MKTZEROMAX","status":"TRADING","baseAsset":"M2","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"0","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"LOTOMITMAX","status":"TRADING","baseAsset":"L1","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"LOTZEROMAX","status":"TRADING","baseAsset":"L2","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"0","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"MKTOMITSTEP","status":"TRADING","baseAsset":"MS","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]},
				{"symbol":"DOGEVALID","status":"TRADING","baseAsset":"DOGE","baseAssetPrecision":8,
				 "quoteAsset":"USDT","quoteAssetPrecision":8,
				 "filters":[
					{"filterType":"LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"1"},
					{"filterType":"MARKET_LOT_SIZE","minQty":"1","maxQty":"9000000","stepSize":"0"},
					{"filterType":"NOTIONAL","minNotional":"5","maxNotional":"1000000","applyMinToMarket":true,"applyMaxToMarket":true}
				 ]}
			]}`))
		}))
		defer h4Server.Close()

		h4Cache := NewExchangeInfoCache(rest.NewClient(h4Server.URL, nil), nil, time.Hour, zerolog.Nop())

		for _, sym := range []string{"MKTOMITMAX", "MKTZEROMAX", "LOTOMITMAX", "LOTZEROMAX", "MKTOMITSTEP"} {
			_, err := h4Cache.ValidateAndRoundMarketOrder(
				context.Background(),
				sym,
				decimal.RequireFromString("150000"),
				decimal.RequireFromString("0.15"),
			)
			require.ErrorIs(t, err, ErrMarketFilterInvalid, "symbol %s must fail closed", sym)
		}

		// Valid explicit-zero MARKET_LOT_SIZE.stepSize fallback to LOT_SIZE.stepSize still works.
		rounded, err := h4Cache.ValidateAndRoundMarketOrder(
			context.Background(),
			"DOGEVALID",
			decimal.RequireFromString("150000.9"),
			decimal.RequireFromString("0.15"),
		)
		require.NoError(t, err)
		assert.Equal(t, "150000", rounded.String())
	})
}
