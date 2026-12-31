package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"router/internal/auth"
	"router/internal/binance"
	"router/internal/orders"
	"router/internal/rest"
)

func TestSpotPortfolioProviderUsesFreshAccountAndMarksAssets(t *testing.T) {
	var accountCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/account":
			call := accountCalls.Add(1)
			usdtFree := "1000.0"
			if call >= 2 {
				usdtFree = "12000.5"
			}
			_, _ = w.Write([]byte(`{
				"canTrade": true,
				"updateTime": 1711929600000,
				"balances": [
					{"asset":"BTC","free":"0.5","locked":"0.1"},
					{"asset":"USDT","free":"` + usdtFree + `","locked":"500"},
					{"asset":"XYZ","free":"10","locked":"0"},
					{"asset":"ZERO","free":"0","locked":"0"}
				]
			}`))
		case "/api/v3/ticker/price":
			_, _ = w.Write([]byte(`[
				{"symbol":"BTCUSDT","price":"65000"},
				{"symbol":"ETHUSDT","price":"3000"}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	signer := auth.NewSigner("key", "secret")
	restClient := rest.NewClient(server.URL, signer)
	spotClient, err := binance.NewClient(server.URL, signer, restClient, zerolog.Nop())
	require.NoError(t, err)

	// Warm the 30s cache with stale balance ("1000.0") via cached GetAccountInfo.
	cachedAcct, err := spotClient.GetAccountInfo(context.Background())
	require.NoError(t, err)
	require.Equal(t, int32(1), accountCalls.Load())
	require.NotNil(t, cachedAcct)

	provider := NewBinanceSpotPortfolioProvider(spotClient, "mainnet")
	portfolio, err := provider.GetSpotPortfolio(context.Background())
	require.NoError(t, err)

	// Must bypass the 30s account cache and issue a fresh call.
	assert.Equal(t, int32(2), accountCalls.Load())
	assert.Equal(t, "mainnet", portfolio.ExecutionEnv)
	assert.True(t, portfolio.CanTrade)
	assert.Equal(t, []string{"XYZ"}, portfolio.UnpricedAssets)
	assert.True(t, portfolio.AvailableUSDT.Equal(decimal.RequireFromString("12000.5")), "got %s", portfolio.AvailableUSDT)
	// BTC (0.6 * 65000 = 39000) + USDT (12500.5) = 51500.5
	assert.True(t, portfolio.TotalEquityUSD.Equal(decimal.RequireFromString("51500.5")), "got %s", portfolio.TotalEquityUSD)
	require.Len(t, portfolio.Balances, 3) // ZERO excluded
	assert.Equal(t, "BTC", portfolio.Balances[0].Asset)
	require.NotNil(t, portfolio.Balances[0].USDTMark)
	assert.True(t, portfolio.Balances[0].USDTMark.Equal(decimal.RequireFromString("65000")))
	assert.Equal(t, "USDT", portfolio.Balances[1].Asset)
	assert.Equal(t, "XYZ", portfolio.Balances[2].Asset)
	assert.Nil(t, portfolio.Balances[2].USDTMark)
	assert.Nil(t, portfolio.Balances[2].USDValue)
}

type stubSpotPortfolioProvider struct {
	resp orders.SpotPortfolioResponse
	err  error
}

func (s *stubSpotPortfolioProvider) GetSpotPortfolio(_ context.Context) (orders.SpotPortfolioResponse, error) {
	return s.resp, s.err
}

func TestSpotPortfolioHandlerMatchesSharedContractFixture(t *testing.T) {
	rawFixture, err := os.ReadFile(filepath.Join("..", "..", "..", "engine", "tests", "fixtures", "place_order_contract.json"))
	require.NoError(t, err)
	var fixture struct {
		SpotPortfolioResponse orders.SpotPortfolioResponse `json:"spot_portfolio_response"`
	}
	require.NoError(t, json.Unmarshal(rawFixture, &fixture))

	handler := NewSpotPortfolioHandler(&stubSpotPortfolioProvider{resp: fixture.SpotPortfolioResponse}, zerolog.Nop())

	t.Run("GET returns canonical contract JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/internal/spot-portfolio", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var got orders.SpotPortfolioResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, "mainnet", got.ExecutionEnv)
		assert.Equal(t, time.Date(2026, 4, 1, 0, 0, 2, 0, time.UTC), got.ObservedAt.UTC())
		assert.True(t, got.CanTrade)
		assert.Equal(t, []string{"XYZ"}, got.UnpricedAssets)
		assert.True(t, got.TotalEquityUSD.Equal(decimal.RequireFromString("51500.5")))
		assert.True(t, got.AvailableUSDT.Equal(decimal.RequireFromString("12000.5")))
	})

	t.Run("POST rejected with 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/internal/spot-portfolio", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})
}
