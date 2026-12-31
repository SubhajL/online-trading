package binance

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"router/internal/rest"
)

// ExchangeInfoCache caches exchange info for symbols
type ExchangeInfoCache struct {
	spotClient    *rest.Client
	futuresClient *rest.Client
	cache         map[string]*SymbolInfo
	futuresCache  map[string]*SymbolInfo
	cacheMu       sync.RWMutex
	cacheTime     time.Time
	cacheTTL      time.Duration
	logger        zerolog.Logger
}

// SymbolInfo contains trading rules for a symbol
type SymbolInfo struct {
	Symbol                   string
	BaseAsset                string
	QuoteAsset               string
	BaseAssetPrecision       int
	QuoteAssetPrecision      int
	PricePrecision           int
	QuantityPrecision        int
	MinPrice                 decimal.Decimal
	MaxPrice                 decimal.Decimal
	TickSize                 decimal.Decimal
	MinQuantity              decimal.Decimal
	MaxQuantity              decimal.Decimal
	StepSize                 decimal.Decimal
	MarketMinQty             decimal.Decimal
	MarketMaxQty             decimal.Decimal
	MarketStepSize           decimal.Decimal
	MinNotional              decimal.Decimal
	MaxNotional              decimal.Decimal
	ApplyMinNotionalToMarket bool
	ApplyMaxNotionalToMarket bool
	HasLotSize               bool
	HasMarketLotSize         bool
	HasNotionalFilter        bool
	FilterParseErr           error
	IsFutures                bool
}

// Filter represents a symbol filter from exchange info
type Filter struct {
	FilterType  string          `json:"filterType"`
	MinPrice    decimal.Decimal `json:"minPrice,omitempty"`
	MaxPrice    decimal.Decimal `json:"maxPrice,omitempty"`
	TickSize    decimal.Decimal `json:"tickSize,omitempty"`
	MinQty      decimal.Decimal `json:"minQty,omitempty"`
	MaxQty      decimal.Decimal `json:"maxQty,omitempty"`
	StepSize    decimal.Decimal `json:"stepSize,omitempty"`
	MinNotional decimal.Decimal `json:"minNotional,omitempty"`
}

// Rounding-boundary and filter-validation errors are surfaced explicitly so
// callers can distinguish deterministic order rejections from transient outages.
var (
	ErrQtyBelowMin          = errors.New("quantity below symbol minimum")
	ErrQtyAboveMax          = errors.New("quantity above symbol maximum")
	ErrExchangeInfoUnavail  = errors.New("exchange info unavailable")
	ErrSymbolNotFound       = errors.New("symbol not found")
	ErrMarketFilterInvalid  = errors.New("market order filter validation failed")
	ErrNotionalBelowMinimum = errors.New("order notional below minimum")
	ErrNotionalAboveMaximum = errors.New("order notional exceeds maximum")
)

// RoundDir selects the tick-rounding direction for trigger-sensitive prices.
type RoundDir int

const (
	RoundNearest RoundDir = iota
	RoundDown
	RoundUp
)

// NewExchangeInfoCache creates a new exchange info cache
func NewExchangeInfoCache(spotClient, futuresClient *rest.Client, cacheTTL time.Duration, logger zerolog.Logger) *ExchangeInfoCache {
	return &ExchangeInfoCache{
		spotClient:    spotClient,
		futuresClient: futuresClient,
		cache:         make(map[string]*SymbolInfo),
		futuresCache:  make(map[string]*SymbolInfo),
		cacheTTL:      cacheTTL,
		logger:        logger,
	}
}

// GetSymbolInfo retrieves symbol info with caching
func (e *ExchangeInfoCache) GetSymbolInfo(ctx context.Context, symbol string, isFutures bool) (*SymbolInfo, error) {
	e.cacheMu.RLock()
	if time.Since(e.cacheTime) < e.cacheTTL {
		info, exists := e.marketCache(isFutures)[symbol]
		e.cacheMu.RUnlock()
		if exists {
			return info, nil
		}
	} else {
		e.cacheMu.RUnlock()
	}

	// Cache miss or expired, refresh
	if err := e.refreshCache(ctx); err != nil {
		return nil, fmt.Errorf("failed to refresh exchange info: %w", err)
	}

	e.cacheMu.RLock()
	info, exists := e.marketCache(isFutures)[symbol]
	e.cacheMu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("%w: symbol %s not found on %s", ErrSymbolNotFound, symbol, boolToMarket(isFutures))
	}

	return info, nil
}

// marketCache must be called with cacheMu held.
func (e *ExchangeInfoCache) marketCache(isFutures bool) map[string]*SymbolInfo {
	if isFutures {
		return e.futuresCache
	}
	return e.cache
}

// RoundPrice rounds price according to symbol filters
func (e *ExchangeInfoCache) RoundPrice(ctx context.Context, symbol string, price decimal.Decimal, isFutures bool) (decimal.Decimal, error) {
	info, err := e.GetSymbolInfo(ctx, symbol, isFutures)
	if err != nil {
		return decimal.Zero, err
	}

	// Check price bounds
	if price.LessThan(info.MinPrice) {
		return info.MinPrice, nil
	}
	if price.GreaterThan(info.MaxPrice) {
		return info.MaxPrice, nil
	}

	// Round to tick size
	if info.TickSize.IsPositive() {
		ticks := price.Div(info.TickSize).Round(0)
		return ticks.Mul(info.TickSize), nil
	}

	// Fallback to precision rounding
	return price.Round(int32(info.PricePrecision)), nil
}

// RoundQuantity rounds quantity according to symbol filters
func (e *ExchangeInfoCache) RoundQuantity(ctx context.Context, symbol string, quantity decimal.Decimal, isFutures bool) (decimal.Decimal, error) {
	info, err := e.GetSymbolInfo(ctx, symbol, isFutures)
	if err != nil {
		return decimal.Zero, err
	}

	// Round to step size first, then enforce bounds: silently inflating a
	// below-minimum quantity to minQty would violate risk sizing.
	rounded := quantity
	if info.StepSize.IsPositive() {
		steps := quantity.Div(info.StepSize).Floor()
		rounded = steps.Mul(info.StepSize)
	} else if info.QuantityPrecision > 0 {
		rounded = quantity.Truncate(int32(info.QuantityPrecision))
	}

	if rounded.LessThan(info.MinQuantity) {
		return decimal.Zero, fmt.Errorf("%w: %s < %s for %s",
			ErrQtyBelowMin, rounded, info.MinQuantity, symbol)
	}
	if info.MaxQuantity.IsPositive() && rounded.GreaterThan(info.MaxQuantity) {
		return decimal.Zero, fmt.Errorf("%w: %s > %s for %s",
			ErrQtyAboveMax, rounded, info.MaxQuantity, symbol)
	}

	return rounded, nil
}

// RoundPriceDirectional rounds a price onto the tick grid in a fixed
// direction so that rounding can never move a stop or take-profit across
// its trigger relation.
func (e *ExchangeInfoCache) RoundPriceDirectional(ctx context.Context, symbol string, price decimal.Decimal, dir RoundDir, isFutures bool) (decimal.Decimal, error) {
	info, err := e.GetSymbolInfo(ctx, symbol, isFutures)
	if err != nil {
		return decimal.Zero, err
	}

	if !info.TickSize.IsPositive() {
		return price.Round(int32(info.PricePrecision)), nil
	}

	ticks := price.Div(info.TickSize)
	switch dir {
	case RoundDown:
		ticks = ticks.Floor()
	case RoundUp:
		ticks = ticks.Ceil()
	default:
		ticks = ticks.Round(0)
	}
	rounded := ticks.Mul(info.TickSize)

	if info.MinPrice.IsPositive() && rounded.LessThan(info.MinPrice) {
		return info.MinPrice, nil
	}
	if info.MaxPrice.IsPositive() && rounded.GreaterThan(info.MaxPrice) {
		return info.MaxPrice, nil
	}
	return rounded, nil
}

// ValidateNotional checks if order value meets minimum notional requirement
func (e *ExchangeInfoCache) ValidateNotional(ctx context.Context, symbol string, price, quantity decimal.Decimal, isFutures bool) error {
	info, err := e.GetSymbolInfo(ctx, symbol, isFutures)
	if err != nil {
		return err
	}

	notional := price.Mul(quantity)
	if notional.LessThan(info.MinNotional) {
		return fmt.Errorf("order notional %s is below minimum %s", notional, info.MinNotional)
	}

	return nil
}

// ValidateAndRoundMarketOrder validates and floors quantity for a Spot MARKET order,
// failing closed if the cache or required MARKET_LOT_SIZE/LOT_SIZE/NOTIONAL filters
// are absent or malformed.
func (e *ExchangeInfoCache) ValidateAndRoundMarketOrder(ctx context.Context, symbol string, quantity, refPrice decimal.Decimal) (decimal.Decimal, error) {
	if e == nil {
		return decimal.Zero, fmt.Errorf("%w: exchange info cache not available", ErrExchangeInfoUnavail)
	}
	if !quantity.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: quantity must be positive", ErrMarketFilterInvalid)
	}
	if !refPrice.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: reference price must be positive", ErrMarketFilterInvalid)
	}

	info, err := e.GetSymbolInfo(ctx, symbol, false)
	if err != nil {
		if errors.Is(err, ErrSymbolNotFound) {
			return decimal.Zero, fmt.Errorf("%w: %v", ErrMarketFilterInvalid, err)
		}
		return decimal.Zero, fmt.Errorf("%w: %v", ErrExchangeInfoUnavail, err)
	}
	if info.FilterParseErr != nil {
		return decimal.Zero, fmt.Errorf("%w: malformed exchange filters for %s: %v", ErrMarketFilterInvalid, symbol, info.FilterParseErr)
	}
	minQty, maxQty, stepSize, hasLot, stepErr := effectiveMarketLotRules(info)
	if stepErr != nil {
		return decimal.Zero, fmt.Errorf("%w: invalid lot rules for %s: %v", ErrMarketFilterInvalid, symbol, stepErr)
	}
	if !hasLot {
		return decimal.Zero, fmt.Errorf("%w: missing MARKET_LOT_SIZE/LOT_SIZE filter for %s", ErrMarketFilterInvalid, symbol)
	}
	if !maxQty.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: missing positive maxQty filter for %s", ErrMarketFilterInvalid, symbol)
	}
	if minQty.IsPositive() && minQty.GreaterThan(maxQty) {
		return decimal.Zero, fmt.Errorf("%w: conflicting minQty %s > maxQty %s for %s", ErrMarketFilterInvalid, minQty, maxQty, symbol)
	}
	if !stepSize.IsPositive() && info.QuantityPrecision <= 0 {
		return decimal.Zero, fmt.Errorf("%w: missing quantity rounding rule for %s", ErrMarketFilterInvalid, symbol)
	}
	if !info.HasNotionalFilter {
		return decimal.Zero, fmt.Errorf("%w: missing NOTIONAL/MIN_NOTIONAL filter for %s", ErrMarketFilterInvalid, symbol)
	}
	if info.ApplyMinNotionalToMarket && !info.MinNotional.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: missing positive minNotional for %s", ErrMarketFilterInvalid, symbol)
	}
	if info.ApplyMaxNotionalToMarket && !info.MaxNotional.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: missing positive maxNotional for %s", ErrMarketFilterInvalid, symbol)
	}
	if info.ApplyMaxNotionalToMarket && info.MaxNotional.IsPositive() && info.MinNotional.IsPositive() && info.MaxNotional.LessThan(info.MinNotional) {
		return decimal.Zero, fmt.Errorf("%w: maxNotional %s < minNotional %s for %s", ErrMarketFilterInvalid, info.MaxNotional, info.MinNotional, symbol)
	}

	rounded := quantity
	if stepSize.IsPositive() {
		// Exact arbitrary-precision integer division avoids shopspring/decimal's
		// default DivisionPrecision=16 rounding up before Floor on >16-digit decimals.
		steps, _ := quantity.QuoRem(stepSize, 0)
		rounded = steps.Mul(stepSize)
	} else if info.QuantityPrecision > 0 {
		rounded = quantity.Truncate(int32(info.QuantityPrecision))
	}
	if rounded.GreaterThan(quantity) {
		return decimal.Zero, fmt.Errorf("%w: rounded quantity %s exceeds requested quantity %s for %s", ErrMarketFilterInvalid, rounded, quantity, symbol)
	}

	// Verify exact alignment on both LOT_SIZE and MARKET_LOT_SIZE step grids.
	if info.HasLotSize && info.StepSize.IsPositive() {
		if _, rem := rounded.QuoRem(info.StepSize, 0); !rem.IsZero() {
			return decimal.Zero, fmt.Errorf("%w: rounded quantity %s violates LOT_SIZE step %s for %s", ErrMarketFilterInvalid, rounded, info.StepSize, symbol)
		}
	}
	if info.HasMarketLotSize && info.MarketStepSize.IsPositive() {
		if _, rem := rounded.QuoRem(info.MarketStepSize, 0); !rem.IsZero() {
			return decimal.Zero, fmt.Errorf("%w: rounded quantity %s violates MARKET_LOT_SIZE step %s for %s", ErrMarketFilterInvalid, rounded, info.MarketStepSize, symbol)
		}
	}

	if !rounded.IsPositive() || (minQty.IsPositive() && rounded.LessThan(minQty)) {
		return decimal.Zero, fmt.Errorf("%w: %s < %s for %s",
			ErrQtyBelowMin, rounded, minQty, symbol)
	}
	if rounded.GreaterThan(maxQty) {
		return decimal.Zero, fmt.Errorf("%w: %s > %s for %s",
			ErrQtyAboveMax, rounded, maxQty, symbol)
	}

	notional := rounded.Mul(refPrice)
	if info.ApplyMinNotionalToMarket && notional.LessThan(info.MinNotional) {
		return decimal.Zero, fmt.Errorf("%w: order notional %s is below minimum %s for %s", ErrNotionalBelowMinimum, notional, info.MinNotional, symbol)
	}
	if info.ApplyMaxNotionalToMarket && notional.GreaterThan(info.MaxNotional) {
		return decimal.Zero, fmt.Errorf("%w: order notional %s exceeds maximum %s for %s", ErrNotionalAboveMaximum, notional, info.MaxNotional, symbol)
	}

	return rounded, nil
}

// decimalStepLCM computes the exact least common multiple of two positive decimal
// step sizes so any multiple of the returned step satisfies both grids simultaneously.
func decimalStepLCM(a, b decimal.Decimal) (decimal.Decimal, error) {
	if !a.IsPositive() || !b.IsPositive() {
		return decimal.Zero, fmt.Errorf("step sizes must be positive: a=%s b=%s", a, b)
	}
	if a.Equal(b) {
		return a, nil
	}

	normalize := func(d decimal.Decimal) (*big.Int, int32) {
		coeff := new(big.Int).Set(d.Coefficient())
		exp := d.Exponent()
		ten := big.NewInt(10)
		rem := new(big.Int)
		for coeff.Sign() > 0 {
			q, r := new(big.Int).QuoRem(coeff, ten, rem)
			if r.Sign() != 0 {
				break
			}
			coeff = q
			exp++
		}
		return coeff, exp
	}

	ma, ea := normalize(a)
	mb, eb := normalize(b)
	diff := int64(ea) - int64(eb)
	if diff < 0 {
		diff = -diff
	}
	if diff > 36 {
		return decimal.Zero, fmt.Errorf("step size exponent spread too large: a=%s b=%s", a, b)
	}

	commonExp := ea
	if eb < commonExp {
		commonExp = eb
	}

	scaleUp := func(m *big.Int, shift int32) *big.Int {
		if shift <= 0 {
			return m
		}
		factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(shift)), nil)
		return new(big.Int).Mul(m, factor)
	}

	intA := scaleUp(ma, ea-commonExp)
	intB := scaleUp(mb, eb-commonExp)
	g := new(big.Int).GCD(nil, nil, intA, intB)
	lcmInt := new(big.Int).Mul(new(big.Int).Quo(intA, g), intB)
	return decimal.NewFromBigInt(lcmInt, commonExp), nil
}

// effectiveMarketLotRules validates each declared lot filter independently and
// computes the intersection of applicable LOT_SIZE and MARKET_LOT_SIZE constraints
// for Spot MARKET orders, using the exact decimal LCM when both step grids are positive.
func effectiveMarketLotRules(info *SymbolInfo) (minQty, maxQty, stepSize decimal.Decimal, ok bool, err error) {
	if info == nil || (!info.HasMarketLotSize && !info.HasLotSize) {
		return decimal.Zero, decimal.Zero, decimal.Zero, false, nil
	}
	if info.HasLotSize {
		if !info.MaxQuantity.IsPositive() {
			return decimal.Zero, decimal.Zero, decimal.Zero, false, fmt.Errorf("LOT_SIZE requires positive maxQty (got %s)", info.MaxQuantity)
		}
		if info.MinQuantity.IsPositive() && info.MinQuantity.GreaterThan(info.MaxQuantity) {
			return decimal.Zero, decimal.Zero, decimal.Zero, false, fmt.Errorf("LOT_SIZE minQty %s > maxQty %s", info.MinQuantity, info.MaxQuantity)
		}
	}
	if info.HasMarketLotSize {
		if !info.MarketMaxQty.IsPositive() {
			return decimal.Zero, decimal.Zero, decimal.Zero, false, fmt.Errorf("MARKET_LOT_SIZE requires positive maxQty (got %s)", info.MarketMaxQty)
		}
		if info.MarketMinQty.IsPositive() && info.MarketMinQty.GreaterThan(info.MarketMaxQty) {
			return decimal.Zero, decimal.Zero, decimal.Zero, false, fmt.Errorf("MARKET_LOT_SIZE minQty %s > maxQty %s", info.MarketMinQty, info.MarketMaxQty)
		}
	}
	if info.HasMarketLotSize && info.HasLotSize {
		minQty = info.MarketMinQty
		if info.MinQuantity.GreaterThan(minQty) {
			minQty = info.MinQuantity
		}
		maxQty = info.MarketMaxQty
		if info.MaxQuantity.LessThan(maxQty) {
			maxQty = info.MaxQuantity
		}
		switch {
		case info.MarketStepSize.IsPositive() && info.StepSize.IsPositive():
			stepSize, err = decimalStepLCM(info.StepSize, info.MarketStepSize)
			if err != nil {
				return decimal.Zero, decimal.Zero, decimal.Zero, false, err
			}
		case info.MarketStepSize.IsPositive():
			stepSize = info.MarketStepSize
		default:
			stepSize = info.StepSize
		}
		return minQty, maxQty, stepSize, true, nil
	}
	if info.HasMarketLotSize {
		return info.MarketMinQty, info.MarketMaxQty, info.MarketStepSize, true, nil
	}
	return info.MinQuantity, info.MaxQuantity, info.StepSize, true, nil
}

// refreshCache updates the cache with latest exchange info
func (e *ExchangeInfoCache) refreshCache(ctx context.Context) error {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()

	// Check if another goroutine already refreshed
	if time.Since(e.cacheTime) < e.cacheTTL {
		return nil
	}

	e.logger.Debug().Msg("Refreshing exchange info cache")

	newCache := make(map[string]*SymbolInfo)

	// Fetch spot exchange info
	if e.spotClient != nil {
		e.logger.Debug().Msg("Fetching spot exchange info")
		spotInfo, err := e.spotClient.GetExchangeInfo(ctx)
		if err != nil {
			e.logger.Error().Err(err).Msg("Failed to get spot exchange info")
			return fmt.Errorf("failed to get spot exchange info: %w", err)
		}

		for _, symbol := range spotInfo.Symbols {
			if symbol.Status != "TRADING" {
				continue
			}

			info := &SymbolInfo{
				Symbol:              symbol.Symbol,
				BaseAsset:           symbol.BaseAsset,
				QuoteAsset:          symbol.QuoteAsset,
				BaseAssetPrecision:  symbol.BaseAssetPrecision,
				QuoteAssetPrecision: symbol.QuoteAssetPrecision,
				IsFutures:           false,
			}
			applyRawFilters(info, symbol.Filters)

			newCache[symbol.Symbol] = info
		}
	}

	// A futures outage must not take down spot ordering: keep the previous
	// futures entries and refresh spot only.
	newFuturesCache := e.futuresCache
	if e.futuresClient != nil {
		e.logger.Debug().Msg("Fetching futures exchange info")
		futuresInfo, err := e.futuresClient.GetFuturesExchangeInfo(ctx)
		if err != nil {
			e.logger.Error().Err(err).Msg("Failed to get futures exchange info; keeping previous futures entries")
			futuresInfo = &rest.FuturesExchangeInfo{}
		} else {
			newFuturesCache = make(map[string]*SymbolInfo)
		}

		for _, symbol := range futuresInfo.Symbols {
			if symbol.Status != "TRADING" {
				continue
			}

			info := &SymbolInfo{
				Symbol:            symbol.Symbol,
				BaseAsset:         symbol.BaseAsset,
				QuoteAsset:        symbol.QuoteAsset,
				PricePrecision:    symbol.PricePrecision,
				QuantityPrecision: symbol.QuantityPrecision,
				IsFutures:         true,
			}
			applyRawFilters(info, symbol.Filters)

			newFuturesCache[symbol.Symbol] = info
		}
	}

	e.cache = newCache
	e.futuresCache = newFuturesCache
	e.cacheTime = time.Now()

	e.logger.Info().
		Int("spot_symbol_count", len(newCache)).
		Int("futures_symbol_count", len(newFuturesCache)).
		Msg("Exchange info cache refreshed")

	return nil
}

// applyRawFilters populates trading rules from exchangeInfo filters.
func applyRawFilters(info *SymbolInfo, rawFilters []rest.RawFilter) {
	parseNonNegative := func(filterType, field, v string, recordErr bool) decimal.Decimal {
		if v == "" {
			return decimal.Zero
		}
		d, err := decimal.NewFromString(v)
		if err != nil {
			if recordErr && info.FilterParseErr == nil {
				info.FilterParseErr = fmt.Errorf("%s.%s=%q: %w", filterType, field, v, err)
			}
			return decimal.Zero
		}
		if d.IsNegative() {
			if recordErr && info.FilterParseErr == nil {
				info.FilterParseErr = fmt.Errorf("%s.%s=%q must be non-negative", filterType, field, v)
			}
			return decimal.Zero
		}
		return d
	}
	parseRequiredNonNegative := func(filterType, field, v string) decimal.Decimal {
		if v == "" {
			if info.FilterParseErr == nil {
				info.FilterParseErr = fmt.Errorf("%s.%s is required", filterType, field)
			}
			return decimal.Zero
		}
		return parseNonNegative(filterType, field, v, true)
	}

	for _, f := range rawFilters {
		switch f.FilterType {
		case "PRICE_FILTER":
			info.MinPrice = parseNonNegative(f.FilterType, "minPrice", f.MinPrice, false)
			info.MaxPrice = parseNonNegative(f.FilterType, "maxPrice", f.MaxPrice, false)
			info.TickSize = parseNonNegative(f.FilterType, "tickSize", f.TickSize, false)
			if info.PricePrecision == 0 {
				info.PricePrecision = calculatePrecision(info.TickSize)
			}
		case "LOT_SIZE":
			info.HasLotSize = true
			info.MinQuantity = parseRequiredNonNegative(f.FilterType, "minQty", f.MinQty)
			info.MaxQuantity = parseRequiredNonNegative(f.FilterType, "maxQty", f.MaxQty)
			info.StepSize = parseRequiredNonNegative(f.FilterType, "stepSize", f.StepSize)
			if info.QuantityPrecision == 0 {
				info.QuantityPrecision = calculatePrecision(info.StepSize)
			}
		case "MARKET_LOT_SIZE":
			info.HasMarketLotSize = true
			info.MarketMinQty = parseRequiredNonNegative(f.FilterType, "minQty", f.MinQty)
			info.MarketMaxQty = parseRequiredNonNegative(f.FilterType, "maxQty", f.MaxQty)
			info.MarketStepSize = parseRequiredNonNegative(f.FilterType, "stepSize", f.StepSize)
		case "MIN_NOTIONAL":
			info.HasNotionalFilter = true
			// Spot uses minNotional, futures uses notional.
			if f.MinNotional != "" {
				info.MinNotional = parseNonNegative(f.FilterType, "minNotional", f.MinNotional, true)
			} else {
				info.MinNotional = parseNonNegative(f.FilterType, "notional", f.Notional, true)
			}
			if f.ApplyToMarket != nil {
				info.ApplyMinNotionalToMarket = *f.ApplyToMarket
			} else {
				info.ApplyMinNotionalToMarket = true
			}
		case "NOTIONAL":
			info.HasNotionalFilter = true
			info.MinNotional = parseNonNegative(f.FilterType, "minNotional", f.MinNotional, true)
			info.MaxNotional = parseNonNegative(f.FilterType, "maxNotional", f.MaxNotional, true)
			switch {
			case f.ApplyMinToMarket != nil:
				info.ApplyMinNotionalToMarket = *f.ApplyMinToMarket
			case f.ApplyToMarket != nil:
				info.ApplyMinNotionalToMarket = *f.ApplyToMarket
			default:
				info.ApplyMinNotionalToMarket = true
			}
			switch {
			case f.ApplyMaxToMarket != nil:
				info.ApplyMaxNotionalToMarket = *f.ApplyMaxToMarket
			case f.ApplyToMarket != nil:
				info.ApplyMaxNotionalToMarket = *f.ApplyToMarket
			default:
				info.ApplyMaxNotionalToMarket = info.MaxNotional.IsPositive()
			}
		}
	}
}

// calculatePrecision calculates decimal precision from step size
func calculatePrecision(stepSize decimal.Decimal) int {
	if stepSize.IsZero() {
		return 8 // Default precision
	}

	// Count decimal places
	str := stepSize.String()
	dotIndex := -1
	for i, c := range str {
		if c == '.' {
			dotIndex = i
			break
		}
	}

	if dotIndex == -1 {
		return 0
	}

	// Count non-zero digits after decimal
	precision := 0
	for i := dotIndex + 1; i < len(str); i++ {
		if str[i] != '0' {
			precision = i - dotIndex
		}
	}

	return precision
}

// boolToMarket converts boolean to market type string
func boolToMarket(isFutures bool) string {
	if isFutures {
		return "futures"
	}
	return "spot"
}
