package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"router/internal/binance"
	"router/internal/orders"
)

type spotPortfolioClient interface {
	GetAccountInfoFresh(ctx context.Context) (*binance.AccountResponse, error)
	GetTickerPrices(ctx context.Context) (map[string]decimal.Decimal, error)
}

type SpotPortfolioProvider interface {
	GetSpotPortfolio(ctx context.Context) (orders.SpotPortfolioResponse, error)
}

type BinanceSpotPortfolioProvider struct {
	spotClient   spotPortfolioClient
	executionEnv string
	nowFn        func() time.Time
}

func NewBinanceSpotPortfolioProvider(spotClient *binance.Client, executionEnv string) *BinanceSpotPortfolioProvider {
	var client spotPortfolioClient
	if spotClient != nil {
		client = spotClient
	}
	return &BinanceSpotPortfolioProvider{
		spotClient:   client,
		executionEnv: executionEnv,
		nowFn:        func() time.Time { return time.Now().UTC() },
	}
}

func (p *BinanceSpotPortfolioProvider) GetSpotPortfolio(ctx context.Context) (orders.SpotPortfolioResponse, error) {
	if p == nil || p.spotClient == nil {
		return orders.SpotPortfolioResponse{}, fmt.Errorf("spot client not configured")
	}

	account, err := p.spotClient.GetAccountInfoFresh(ctx)
	if err != nil {
		return orders.SpotPortfolioResponse{}, fmt.Errorf("fetch fresh spot account: %w", err)
	}
	if account == nil {
		return orders.SpotPortfolioResponse{}, fmt.Errorf("fresh spot account response is nil")
	}

	prices, err := p.spotClient.GetTickerPrices(ctx)
	if err != nil {
		return orders.SpotPortfolioResponse{}, fmt.Errorf("fetch spot ticker prices: %w", err)
	}

	balances := make([]orders.SpotPortfolioAsset, 0)
	unpriced := make([]string, 0)
	totalEquity := decimal.Zero
	availableUSDT := decimal.Zero
	one := decimal.NewFromInt(1)

	for _, bal := range account.Balances {
		asset := strings.ToUpper(strings.TrimSpace(bal.Asset))
		if asset == "" {
			continue
		}
		total := bal.Free.Add(bal.Locked)
		if !total.IsPositive() && asset != "USDT" {
			continue
		}

		entry := orders.SpotPortfolioAsset{
			Asset:  asset,
			Free:   bal.Free,
			Locked: bal.Locked,
			Total:  total,
		}

		if asset == "USDT" {
			availableUSDT = bal.Free
			mark := one
			val := total
			entry.USDTMark = &mark
			entry.USDValue = &val
			totalEquity = totalEquity.Add(val)
		} else if price, ok := prices[asset+"USDT"]; ok && price.IsPositive() {
			mark := price
			val := total.Mul(price)
			entry.USDTMark = &mark
			entry.USDValue = &val
			totalEquity = totalEquity.Add(val)
		} else {
			unpriced = append(unpriced, asset)
		}

		balances = append(balances, entry)
	}

	sort.Slice(balances, func(i, j int) bool {
		return balances[i].Asset < balances[j].Asset
	})
	sort.Strings(unpriced)

	return orders.SpotPortfolioResponse{
		ExecutionEnv:   p.executionEnv,
		ObservedAt:     p.nowFn().UTC(),
		CanTrade:       account.CanTrade,
		Balances:       balances,
		UnpricedAssets: unpriced,
		TotalEquityUSD: totalEquity,
		AvailableUSDT:  availableUSDT,
	}, nil
}

func NewSpotPortfolioHandler(provider SpotPortfolioProvider, logger zerolog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if provider == nil {
			writeError(w, http.StatusServiceUnavailable, "Spot portfolio provider unavailable")
			return
		}

		portfolio, err := provider.GetSpotPortfolio(r.Context())
		if err != nil {
			logger.Error().Err(err).Msg("Failed to fetch fresh spot portfolio")
			writeError(w, http.StatusServiceUnavailable, "Spot portfolio unavailable")
			return
		}

		writeJSON(w, http.StatusOK, portfolio)
	}
}
