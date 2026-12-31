package binance

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"router/internal/auth"
	"router/internal/rest"
)

// Client wraps the general REST client with Binance-specific functionality
type Client struct {
	baseURL    string
	signer     *auth.Signer
	restClient *rest.Client
	isFutures  bool
	logger     zerolog.Logger

	// Account info cache
	accountCache      *AccountResponse
	accountCacheTime  time.Time
	accountCacheTTL   time.Duration
	accountCacheMutex sync.RWMutex

	// Exchange info cache
	exchangeInfoCache *ExchangeInfoCache
}

func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) IsFutures() bool {
	return c.isFutures
}

func (c *Client) SetExchangeInfoCache(cache *ExchangeInfoCache) {
	c.exchangeInfoCache = cache
}

// convertFills converts REST fills to our Fill type
func convertFills(restFills []rest.Fill) []Fill {
	fills := make([]Fill, len(restFills))
	for i, f := range restFills {
		fills[i] = Fill{
			Price:           f.Price,
			Qty:             f.Qty,
			Commission:      f.Commission,
			CommissionAsset: f.CommissionAsset,
			TradeID:         f.TradeID,
		}
	}
	return fills
}

func spotAverageFillPrice(response *rest.OrderResponse) decimal.Decimal {
	if response == nil || !response.ExecutedQty.IsPositive() {
		return decimal.Zero
	}
	if response.CummulativeQuoteQty.IsPositive() {
		return response.CummulativeQuoteQty.Div(response.ExecutedQty)
	}

	totalQty := decimal.Zero
	totalQuote := decimal.Zero
	for _, fill := range response.Fills {
		if !fill.Qty.IsPositive() {
			continue
		}
		totalQty = totalQty.Add(fill.Qty)
		totalQuote = totalQuote.Add(fill.Price.Mul(fill.Qty))
	}
	if totalQty.IsPositive() {
		return totalQuote.Div(totalQty)
	}
	return decimal.Zero
}

func futuresAverageFillPrice(response *rest.FuturesOrderResponse) decimal.Decimal {
	if response == nil || !response.ExecutedQty.IsPositive() {
		return decimal.Zero
	}
	if response.AvgPrice.IsPositive() {
		return response.AvgPrice
	}
	if response.CumQuote.IsPositive() {
		return response.CumQuote.Div(response.ExecutedQty)
	}
	return decimal.Zero
}

func orderObservationMillis(updateTime, transactTime int64) int64 {
	if updateTime > 0 {
		return updateTime
	}
	if transactTime > 0 {
		return transactTime
	}
	return 0
}

func queriedFuturesAverageFillPrice(response *rest.OrderResponse) decimal.Decimal {
	if response == nil || !response.ExecutedQty.IsPositive() {
		return decimal.Zero
	}
	if response.AvgPrice.IsPositive() {
		return response.AvgPrice
	}
	if response.CumQuote.IsPositive() {
		return response.CumQuote.Div(response.ExecutedQty)
	}
	if response.CummulativeQuoteQty.IsPositive() {
		return response.CummulativeQuoteQty.Div(response.ExecutedQty)
	}
	return decimal.Zero
}

func convertTrades(restTrades []rest.Trade) []Trade {
	trades := make([]Trade, len(restTrades))
	for i, trade := range restTrades {
		trades[i] = Trade{
			Symbol:          trade.Symbol,
			TradeID:         trade.TradeID,
			OrderID:         trade.OrderID,
			Price:           trade.Price,
			Qty:             trade.Qty,
			Commission:      trade.Commission,
			CommissionAsset: trade.CommissionAsset,
			Time:            time.UnixMilli(trade.Time).UTC(),
			IsBuyer:         trade.IsBuyer,
		}
	}
	return trades
}

// NewClient creates a new Binance-specific client
func NewClient(baseURL string, signer *auth.Signer, restClient *rest.Client, logger zerolog.Logger) (*Client, error) {
	if signer == nil {
		return nil, fmt.Errorf("signer is required")
	}
	if restClient == nil {
		return nil, fmt.Errorf("rest client is required")
	}
	if baseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}

	return &Client{
		baseURL:         baseURL,
		signer:          signer,
		restClient:      restClient,
		accountCacheTTL: 30 * time.Second,
		logger:          logger,
	}, nil
}

// PlaceSpotOrder places a spot order with standard validation (including the
// legacy 100000 quantity safety cap for callers that do not run full MARKET filters).
func (c *Client) PlaceSpotOrder(ctx context.Context, order SpotOrderRequest) (*OrderResponse, error) {
	return c.placeSpotOrderInternal(ctx, order, true)
}

// ValidatedSpotMarketOrder is an opaque token produced exclusively by
// (*Client).PrepareValidatedSpotMarketOrder after enforcing exchange
// MARKET_LOT_SIZE, LOT_SIZE, and NOTIONAL filters. Its unexported fields
// prevent callers outside package binance from bypassing the legacy 100000
// quantity cap while ensuring submission performs zero secondary cache lookups
// after SUBMITTING is claimed.
type ValidatedSpotMarketOrder struct {
	order          SpotOrderRequest
	referencePrice decimal.Decimal
	client         *Client
	validated      bool
}

// Quantity returns the exchange-filter-rounded order quantity.
func (v ValidatedSpotMarketOrder) Quantity() decimal.Decimal {
	return v.order.Quantity
}

// Order returns a copy of the validated SpotOrderRequest.
func (v ValidatedSpotMarketOrder) Order() SpotOrderRequest {
	return v.order
}

// PrepareValidatedSpotMarketOrder validates and rounds a Spot MARKET order against
// exchange MARKET_LOT_SIZE/LOT_SIZE/NOTIONAL filters BEFORE reservation/submission,
// returning an opaque ValidatedSpotMarketOrder token for PlaceValidatedSpotMarketOrder.
func (c *Client) PrepareValidatedSpotMarketOrder(
	ctx context.Context,
	order SpotOrderRequest,
	referencePrice decimal.Decimal,
) (ValidatedSpotMarketOrder, error) {
	if c == nil {
		return ValidatedSpotMarketOrder{}, fmt.Errorf("%w: binance client is nil", ErrExchangeInfoUnavail)
	}
	if c.isFutures {
		return ValidatedSpotMarketOrder{}, fmt.Errorf("%w: spot market order validation is not available on futures client", ErrMarketFilterInvalid)
	}
	if order.Type != "MARKET" {
		return ValidatedSpotMarketOrder{}, fmt.Errorf("%w: PrepareValidatedSpotMarketOrder requires MARKET order type (got %s)", ErrMarketFilterInvalid, order.Type)
	}
	rounded, err := c.ValidateAndRoundMarketOrder(ctx, order.Symbol, order.Quantity, referencePrice)
	if err != nil {
		return ValidatedSpotMarketOrder{}, err
	}
	validatedOrder := order
	validatedOrder.Quantity = rounded
	if err := c.validateSpotOrderWithCap(validatedOrder, false); err != nil {
		return ValidatedSpotMarketOrder{}, fmt.Errorf("%w: %v", ErrMarketFilterInvalid, err)
	}
	return ValidatedSpotMarketOrder{
		order:          validatedOrder,
		referencePrice: referencePrice,
		client:         c,
		validated:      true,
	}, nil
}

// PlaceValidatedSpotMarketOrder submits a previously validated Spot MARKET order
// directly with zero secondary ExchangeInfoCache lookups, permitting large valid
// quantities (such as DOGE/TRX/XLM > 100000) strictly within exchange limits.
func (c *Client) PlaceValidatedSpotMarketOrder(
	ctx context.Context,
	validated ValidatedSpotMarketOrder,
) (*OrderResponse, error) {
	if c == nil {
		return nil, fmt.Errorf("binance client is nil")
	}
	if !validated.validated || validated.client != c {
		return nil, fmt.Errorf("%w: order was not prepared by this client via PrepareValidatedSpotMarketOrder", ErrMarketFilterInvalid)
	}
	return c.placeSpotOrderInternal(ctx, validated.order, false)
}

func (c *Client) placeSpotOrderInternal(ctx context.Context, order SpotOrderRequest, enforceHardcodedCap bool) (*OrderResponse, error) {
	if err := c.validateSpotOrderWithCap(order, enforceHardcodedCap); err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", order.Symbol).
			Str("side", order.Side).
			Str("type", order.Type).
			Msg("Spot order validation failed")
		return nil, err
	}

	c.logger.Debug().
		Str("symbol", order.Symbol).
		Str("side", order.Side).
		Str("type", order.Type).
		Str("quantity", order.Quantity.String()).
		Str("price", order.Price.String()).
		Str("client_order_id", order.NewClientOrderID).
		Msg("Placing spot order")

	// Convert to REST client order request
	req := &rest.OrderRequest{
		Symbol:           order.Symbol,
		Side:             order.Side,
		Type:             order.Type,
		Quantity:         order.Quantity,
		Price:            order.Price,
		StopPrice:        order.StopPrice,
		TimeInForce:      order.TimeInForce,
		NewClientOrderID: order.NewClientOrderID,
		NewOrderRespType: order.NewOrderRespType,
	}

	// Place order using REST client
	restResp, err := c.restClient.PlaceOrder(ctx, req)
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", order.Symbol).
			Str("side", order.Side).
			Str("type", order.Type).
			Msg("Failed to place spot order")
		return nil, fmt.Errorf("failed to place spot order: %w", err)
	}

	// Convert REST response to our response type
	response := &OrderResponse{
		Symbol:           restResp.Symbol,
		OrderID:          restResp.OrderID,
		ClientOrderID:    restResp.ClientOrderID,
		TransactTime:     orderObservationMillis(restResp.UpdateTime, restResp.TransactTime),
		Price:            restResp.Price,
		OrigQty:          restResp.OrigQty,
		ExecutedQty:      restResp.ExecutedQty,
		AverageFillPrice: spotAverageFillPrice(restResp),
		Status:           restResp.Status,
		TimeInForce:      restResp.TimeInForce,
		Type:             restResp.Type,
		Side:             restResp.Side,
		Fills:            convertFills(restResp.Fills),
	}

	c.logger.Info().
		Str("symbol", response.Symbol).
		Int64("order_id", response.OrderID).
		Str("client_order_id", response.ClientOrderID).
		Str("status", response.Status).
		Str("side", response.Side).
		Str("type", response.Type).
		Msg("Spot order placed successfully")

	return response, nil
}

// PlaceFuturesOrder places a futures order with validation
func (c *Client) PlaceFuturesOrder(ctx context.Context, order FuturesOrderRequest) (*OrderResponse, error) {
	if err := c.validateFuturesOrder(order); err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", order.Symbol).
			Str("side", order.Side).
			Str("type", order.Type).
			Msg("Futures order validation failed")
		return nil, err
	}

	c.logger.Debug().
		Str("symbol", order.Symbol).
		Str("side", order.Side).
		Str("type", order.Type).
		Str("quantity", order.Quantity.String()).
		Str("price", order.Price.String()).
		Bool("reduce_only", order.ReduceOnly).
		Bool("close_position", order.ClosePosition).
		Str("client_order_id", order.NewClientOrderID).
		Msg("Placing futures order")

	// Convert to REST client futures order request
	req := &rest.FuturesOrderRequest{
		Symbol:           order.Symbol,
		Side:             order.Side,
		Type:             order.Type,
		Quantity:         order.Quantity,
		Price:            order.Price,
		StopPrice:        order.StopPrice,
		TimeInForce:      order.TimeInForce,
		ReduceOnly:       order.ReduceOnly,
		ClosePosition:    order.ClosePosition,
		PositionSide:     order.PositionSide,
		NewClientOrderID: order.NewClientOrderID,
	}

	// Place order using REST client
	restResp, err := c.restClient.PlaceFuturesOrder(ctx, req)
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", order.Symbol).
			Str("side", order.Side).
			Str("type", order.Type).
			Msg("Failed to place futures order")
		return nil, fmt.Errorf("failed to place futures order: %w", err)
	}

	// Convert REST response to our response type
	response := &OrderResponse{
		Symbol:           restResp.Symbol,
		OrderID:          restResp.OrderID,
		ClientOrderID:    restResp.ClientOrderID,
		TransactTime:     orderObservationMillis(restResp.UpdateTime, restResp.TransactTime),
		Price:            restResp.Price,
		OrigQty:          restResp.OrigQty,
		ExecutedQty:      restResp.ExecutedQty,
		AverageFillPrice: futuresAverageFillPrice(restResp),
		Status:           restResp.Status,
		TimeInForce:      restResp.TimeInForce,
		Type:             restResp.Type,
		Side:             restResp.Side,
		Fills:            []Fill{}, // Futures response doesn't include Fills in the same way
	}

	c.logger.Info().
		Str("symbol", response.Symbol).
		Int64("order_id", response.OrderID).
		Str("client_order_id", response.ClientOrderID).
		Str("status", response.Status).
		Str("side", response.Side).
		Str("type", response.Type).
		Msg("Futures order placed successfully")

	return response, nil
}

// GetAccountInfo retrieves account information with caching
func (c *Client) GetAccountInfo(ctx context.Context) (*AccountResponse, error) {
	c.accountCacheMutex.RLock()
	if c.accountCache != nil && time.Since(c.accountCacheTime) < c.accountCacheTTL {
		cached := c.accountCache
		c.accountCacheMutex.RUnlock()
		return cached, nil
	}
	c.accountCacheMutex.RUnlock()

	c.accountCacheMutex.Lock()
	defer c.accountCacheMutex.Unlock()

	// Double-check pattern
	if c.accountCache != nil && time.Since(c.accountCacheTime) < c.accountCacheTTL {
		return c.accountCache, nil
	}

	// Get account info from REST client
	restAccount, err := c.restClient.GetAccount(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get account info: %w", err)
	}

	// Convert REST response to our type
	account := &AccountResponse{
		MakerCommission:  restAccount.MakerCommission,
		TakerCommission:  restAccount.TakerCommission,
		BuyerCommission:  restAccount.BuyerCommission,
		SellerCommission: restAccount.SellerCommission,
		CanTrade:         restAccount.CanTrade,
		CanWithdraw:      restAccount.CanWithdraw,
		CanDeposit:       restAccount.CanDeposit,
		UpdateTime:       restAccount.UpdateTime,
		AccountType:      restAccount.AccountType,
		Balances:         convertBalances(restAccount.Balances),
	}

	c.accountCache = account
	c.accountCacheTime = time.Now()

	return account, nil
}

// GetAccountInfoFresh bypasses the account cache for safety-critical verification.
func (c *Client) GetAccountInfoFresh(ctx context.Context) (*AccountResponse, error) {
	restAccount, err := c.restClient.GetAccount(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get fresh account info: %w", err)
	}
	account := &AccountResponse{
		MakerCommission:  restAccount.MakerCommission,
		TakerCommission:  restAccount.TakerCommission,
		BuyerCommission:  restAccount.BuyerCommission,
		SellerCommission: restAccount.SellerCommission,
		CanTrade:         restAccount.CanTrade,
		CanWithdraw:      restAccount.CanWithdraw,
		CanDeposit:       restAccount.CanDeposit,
		UpdateTime:       restAccount.UpdateTime,
		AccountType:      restAccount.AccountType,
		Balances:         convertBalances(restAccount.Balances),
	}
	c.accountCacheMutex.Lock()
	c.accountCache = account
	c.accountCacheTime = time.Now()
	c.accountCacheMutex.Unlock()
	return account, nil
}

// convertBalances converts REST balances to our Balance type
func convertBalances(restBalances []rest.Balance) []Balance {
	balances := make([]Balance, len(restBalances))
	for i, b := range restBalances {
		balances[i] = Balance{
			Asset:  b.Asset,
			Free:   b.Free,
			Locked: b.Locked,
		}
	}
	return balances
}

// CancelOrder cancels an existing order.
func (c *Client) CancelOrder(ctx context.Context, symbol string, orderID int64) (*CancelResponse, error) {
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if orderID <= 0 {
		return nil, fmt.Errorf("order ID must be positive")
	}

	c.logger.Info().
		Str("symbol", symbol).
		Int64("order_id", orderID).
		Msg("Canceling order")

	var (
		err        error
		cancelResp *rest.CancelResponse
	)
	if c.isFutures {
		err = c.restClient.CancelFuturesOrder(ctx, symbol, orderID)
	} else {
		cancelResp, err = c.restClient.CancelOrder(ctx, symbol, orderID)
	}
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", symbol).
			Int64("order_id", orderID).
			Msg("Failed to cancel order")
		return nil, err
	}

	c.logger.Info().
		Str("symbol", symbol).
		Int64("order_id", orderID).
		Msg("Order canceled successfully")

	if cancelResp == nil {
		return nil, nil
	}

	return &CancelResponse{
		Symbol:        cancelResp.Symbol,
		OrderID:       cancelResp.OrderID,
		ClientOrderID: cancelResp.ClientOrderID,
		Price:         cancelResp.Price,
		OrigQty:       cancelResp.OrigQty,
		ExecutedQty:   cancelResp.ExecutedQty,
		Status:        cancelResp.Status,
		TimeInForce:   cancelResp.TimeInForce,
		Type:          cancelResp.Type,
		Side:          cancelResp.Side,
	}, nil
}

// GetOpenOrders retrieves open orders for a symbol
func (c *Client) GetOpenOrders(ctx context.Context, symbol string) ([]*Order, error) {
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}

	c.logger.Debug().
		Str("symbol", symbol).
		Msg("Retrieving open orders")

	// Get open orders from REST client
	var restOrders []rest.Order
	var err error
	if c.isFutures {
		restOrders, err = c.restClient.GetFuturesOpenOrders(ctx, symbol)
	} else {
		restOrders, err = c.restClient.GetOpenOrders(ctx, symbol)
	}
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", symbol).
			Msg("Failed to get open orders")
		return nil, fmt.Errorf("failed to get open orders: %w", err)
	}

	// Convert REST orders to our Order type
	orders := make([]*Order, len(restOrders))
	for i, o := range restOrders {
		orders[i] = &Order{
			Symbol:        o.Symbol,
			OrderID:       o.OrderID,
			ClientOrderID: o.ClientOrderID,
			Price:         o.Price,
			OrigQty:       o.OrigQty,
			ExecutedQty:   o.ExecutedQty,
			Status:        o.Status,
			TimeInForce:   o.TimeInForce,
			Type:          o.Type,
			Side:          o.Side,
			Time:          o.Time,
			UpdateTime:    o.UpdateTime,
		}
	}

	c.logger.Debug().
		Str("symbol", symbol).
		Int("order_count", len(orders)).
		Msg("Retrieved open orders")

	return orders, nil
}

// GetAllOpenOrders retrieves every open order directly from the exchange.
func (c *Client) GetAllOpenOrders(ctx context.Context) ([]*Order, error) {
	var (
		restOrders []rest.Order
		err        error
	)
	if c.isFutures {
		restOrders, err = c.restClient.GetAllFuturesOpenOrders(ctx)
	} else {
		restOrders, err = c.restClient.GetAllOpenOrders(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get all open orders: %w", err)
	}
	orders := make([]*Order, len(restOrders))
	for i, order := range restOrders {
		orders[i] = &Order{
			Symbol:        order.Symbol,
			OrderID:       order.OrderID,
			ClientOrderID: order.ClientOrderID,
			Price:         order.Price,
			OrigQty:       order.OrigQty,
			ExecutedQty:   order.ExecutedQty,
			Status:        order.Status,
			TimeInForce:   order.TimeInForce,
			Type:          order.Type,
			Side:          order.Side,
			OrderListID:   order.OrderListID,
			StopPrice:     order.StopPrice,
			ReduceOnly:    order.ReduceOnly,
			ClosePosition: order.ClosePosition,
			PositionSide:  order.PositionSide,
			Time:          order.Time,
			UpdateTime:    order.UpdateTime,
		}
	}
	return orders, nil
}

// GetSpotSymbolsFresh bypasses exchange-info caches for emergency asset discovery.
func (c *Client) GetSpotSymbolsFresh(ctx context.Context) ([]SymbolInfo, error) {
	if c.isFutures {
		return nil, fmt.Errorf("spot symbols not available on futures client")
	}
	exchangeInfo, err := c.restClient.GetExchangeInfo(ctx)
	if err != nil {
		return nil, err
	}
	symbols := make([]SymbolInfo, 0, len(exchangeInfo.Symbols))
	for _, symbol := range exchangeInfo.Symbols {
		if symbol.Status != "TRADING" {
			continue
		}
		info := SymbolInfo{
			Symbol:              symbol.Symbol,
			BaseAsset:           symbol.BaseAsset,
			QuoteAsset:          symbol.QuoteAsset,
			BaseAssetPrecision:  symbol.BaseAssetPrecision,
			QuoteAssetPrecision: symbol.QuoteAssetPrecision,
		}
		applyRawFilters(&info, symbol.Filters)
		symbols = append(symbols, info)
	}
	return symbols, nil
}

// GetOrder retrieves a single spot order by exchange order ID.
func (c *Client) GetOrder(ctx context.Context, symbol string, orderID int64) (*Order, error) {
	if c.isFutures {
		return nil, fmt.Errorf("single-order lookup not available on futures client")
	}
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if orderID <= 0 {
		return nil, fmt.Errorf("order ID must be positive")
	}

	restOrder, err := c.restClient.GetOrder(ctx, symbol, orderID)
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", symbol).
			Int64("order_id", orderID).
			Msg("Failed to get order")
		return nil, fmt.Errorf("failed to get order: %w", err)
	}

	order := &Order{
		Symbol:        restOrder.Symbol,
		OrderID:       restOrder.OrderID,
		ClientOrderID: restOrder.ClientOrderID,
		Price:         restOrder.Price,
		OrigQty:       restOrder.OrigQty,
		ExecutedQty:   restOrder.ExecutedQty,
		Status:        restOrder.Status,
		TimeInForce:   restOrder.TimeInForce,
		Type:          restOrder.Type,
		Side:          restOrder.Side,
		Time:          restOrder.Time,
		UpdateTime:    restOrder.UpdateTime,
	}

	return order, nil
}

func (c *Client) GetMyTrades(ctx context.Context, symbol string, orderID int64) ([]Trade, error) {
	if c.isFutures {
		return nil, fmt.Errorf("trade lookup not available on futures client")
	}
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if orderID <= 0 {
		return nil, fmt.Errorf("order ID must be positive")
	}

	restTrades, err := c.restClient.GetMyTrades(ctx, symbol, orderID)
	if err != nil {
		c.logger.Error().
			Err(err).
			Str("symbol", symbol).
			Int64("order_id", orderID).
			Msg("Failed to get spot trades")
		return nil, fmt.Errorf("failed to get spot trades: %w", err)
	}

	return convertTrades(restTrades), nil
}

type FuturesAccountResponse struct {
	Positions []FuturesPosition `json:"positions"`
}

type FuturesPosition struct {
	Symbol       string          `json:"symbol"`
	PositionAmt  decimal.Decimal `json:"positionAmt"`
	PositionSide string          `json:"positionSide"`
}

func (c *Client) GetFuturesAccountInfo(ctx context.Context) (*FuturesAccountResponse, error) {
	if !c.isFutures {
		return nil, fmt.Errorf("futures account info not available on spot client")
	}

	account, err := c.restClient.GetFuturesAccount(ctx)
	if err != nil {
		return nil, err
	}

	positions := make([]FuturesPosition, 0, len(account.Positions))
	for _, p := range account.Positions {
		positions = append(positions, FuturesPosition{
			Symbol:       p.Symbol,
			PositionAmt:  p.PositionAmt,
			PositionSide: p.PositionSide,
		})
	}

	return &FuturesAccountResponse{Positions: positions}, nil
}

func (c *Client) GetFuturesAccount(ctx context.Context) (*rest.FuturesAccountResponse, error) {
	if !c.isFutures {
		return nil, fmt.Errorf("futures account not available on spot client")
	}
	return c.restClient.GetFuturesAccount(ctx)
}

// Validation functions

func (c *Client) validateSpotOrder(order SpotOrderRequest) error {
	return c.validateSpotOrderWithCap(order, true)
}

func (c *Client) validateSpotOrderWithCap(order SpotOrderRequest, enforceHardcodedCap bool) error {
	if order.Symbol == "" {
		return fmt.Errorf("symbol is required")
	}
	if order.Side != "BUY" && order.Side != "SELL" {
		return fmt.Errorf("invalid side: %s", order.Side)
	}
	validTypes := map[string]bool{
		"MARKET":            true,
		"LIMIT":             true,
		"STOP_LOSS":         true,
		"STOP_LOSS_LIMIT":   true,
		"TAKE_PROFIT":       true,
		"TAKE_PROFIT_LIMIT": true,
		"LIMIT_MAKER":       true,
	}
	if !validTypes[order.Type] {
		return fmt.Errorf("invalid order type: %s", order.Type)
	}
	if order.Quantity.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("quantity must be positive")
	}

	// Check for extremely large quantities when not validated against exchange filters.
	if enforceHardcodedCap {
		maxQuantity := decimal.RequireFromString("100000")
		if order.Quantity.GreaterThan(maxQuantity) {
			return fmt.Errorf("insufficient balance for quantity: %s", order.Quantity.String())
		}
	}

	if order.Type == "LIMIT" && order.Price.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("price must be positive for limit orders")
	}

	// Validate stop price for stop orders
	stopTypes := map[string]bool{
		"STOP_LOSS":         true,
		"STOP_LOSS_LIMIT":   true,
		"TAKE_PROFIT":       true,
		"TAKE_PROFIT_LIMIT": true,
	}
	if stopTypes[order.Type] && order.StopPrice.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("stopPrice must be positive for %s orders", order.Type)
	}

	// Validate price for stop limit orders
	if (order.Type == "STOP_LOSS_LIMIT" || order.Type == "TAKE_PROFIT_LIMIT") && order.Price.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("price must be positive for %s orders", order.Type)
	}

	return nil
}

func (c *Client) validateFuturesOrder(order FuturesOrderRequest) error {
	if order.Symbol == "" {
		return fmt.Errorf("symbol is required")
	}
	if order.Side != "BUY" && order.Side != "SELL" {
		return fmt.Errorf("invalid side: %s", order.Side)
	}
	switch order.Type {
	case "MARKET", "LIMIT", "STOP_MARKET":
	default:
		return fmt.Errorf("invalid order type: %s", order.Type)
	}
	if order.Quantity.LessThanOrEqual(decimal.Zero) && !order.ClosePosition {
		return fmt.Errorf("quantity must be positive")
	}

	// Check for extremely large quantities that would indicate margin issues
	maxQuantity := decimal.RequireFromString("100000")
	if order.Quantity.GreaterThan(maxQuantity) {
		return fmt.Errorf("insufficient margin for quantity: %s", order.Quantity.String())
	}

	if order.Type == "LIMIT" && order.Price.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("price must be positive for limit orders")
	}

	if order.Type == "STOP_MARKET" && order.StopPrice.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("stopPrice must be positive for stop orders")
	}

	return nil
}

// RoundPrice rounds a price according to symbol rules
func (c *Client) RoundPrice(ctx context.Context, symbol string, price decimal.Decimal) (decimal.Decimal, error) {
	if c.exchangeInfoCache == nil {
		return price, nil // No rounding if cache not available
	}
	return c.exchangeInfoCache.RoundPrice(ctx, symbol, price, c.isFutures)
}

// RoundPriceDirection rounds a price onto the tick grid in a fixed
// direction (see ExchangeInfoCache.RoundPriceDirectional).
func (c *Client) RoundPriceDirection(ctx context.Context, symbol string, price decimal.Decimal, dir RoundDir) (decimal.Decimal, error) {
	if c.exchangeInfoCache == nil {
		return price, nil // No rounding if cache not available
	}
	return c.exchangeInfoCache.RoundPriceDirectional(ctx, symbol, price, dir, c.isFutures)
}

// StepSize returns the lot step size for a symbol, or zero when no
// exchange info cache is wired (permissive test mode).
func (c *Client) StepSize(ctx context.Context, symbol string) (decimal.Decimal, error) {
	if c.exchangeInfoCache == nil {
		return decimal.Zero, nil
	}
	info, err := c.exchangeInfoCache.GetSymbolInfo(ctx, symbol, c.isFutures)
	if err != nil {
		return decimal.Zero, err
	}
	return info.StepSize, nil
}

// RoundQuantity rounds a quantity according to symbol rules
func (c *Client) RoundQuantity(ctx context.Context, symbol string, quantity decimal.Decimal) (decimal.Decimal, error) {
	if c.exchangeInfoCache == nil {
		return quantity, nil // No rounding if cache not available
	}
	return c.exchangeInfoCache.RoundQuantity(ctx, symbol, quantity, c.isFutures)
}

// ValidateNotional validates order notional value
func (c *Client) ValidateNotional(ctx context.Context, symbol string, price, quantity decimal.Decimal) error {
	if c.exchangeInfoCache == nil {
		return nil // Skip validation if cache not available
	}
	return c.exchangeInfoCache.ValidateNotional(ctx, symbol, price, quantity, c.isFutures)
}

// ValidateAndRoundMarketOrder validates and floors a Spot MARKET order failing closed if cache is absent.
func (c *Client) ValidateAndRoundMarketOrder(ctx context.Context, symbol string, quantity, refPrice decimal.Decimal) (decimal.Decimal, error) {
	if c == nil || c.exchangeInfoCache == nil {
		return decimal.Zero, fmt.Errorf("%w: exchange info cache not available", ErrExchangeInfoUnavail)
	}
	if c.isFutures {
		return decimal.Zero, fmt.Errorf("%w: spot market order validation is not available on futures client", ErrMarketFilterInvalid)
	}
	return c.exchangeInfoCache.ValidateAndRoundMarketOrder(ctx, symbol, quantity, refPrice)
}

// GetSymbolInfo returns cached exchange trading rules for a symbol.
func (c *Client) GetSymbolInfo(ctx context.Context, symbol string) (*SymbolInfo, error) {
	if c.exchangeInfoCache == nil {
		return nil, fmt.Errorf("exchange info cache not available")
	}
	return c.exchangeInfoCache.GetSymbolInfo(ctx, symbol, c.isFutures)
}

// GetOrderByClientID queries an order by its client order id, used to resolve
// ambiguous or duplicate submits without re-POSTing.
func (c *Client) GetOrderByClientID(
	ctx context.Context,
	symbol, clientOrderID string,
) (*OrderResponse, error) {
	if c.restClient == nil {
		return nil, fmt.Errorf("rest client not available")
	}
	restResp, err := c.restClient.GetOrderByClientID(ctx, symbol, clientOrderID, c.isFutures)
	if err != nil {
		return nil, fmt.Errorf("failed to query order by client id: %w", err)
	}

	averageFillPrice := spotAverageFillPrice(restResp)
	if c.isFutures {
		averageFillPrice = queriedFuturesAverageFillPrice(restResp)
	}

	return &OrderResponse{
		Symbol:           restResp.Symbol,
		OrderID:          restResp.OrderID,
		ClientOrderID:    restResp.ClientOrderID,
		TransactTime:     orderObservationMillis(restResp.UpdateTime, restResp.TransactTime),
		Price:            restResp.Price,
		OrigQty:          restResp.OrigQty,
		ExecutedQty:      restResp.ExecutedQty,
		AverageFillPrice: averageFillPrice,
		Status:           restResp.Status,
		TimeInForce:      restResp.TimeInForce,
		Type:             restResp.Type,
		Side:             restResp.Side,
		Fills:            convertFills(restResp.Fills),
	}, nil
}

// GetTickerLastPrice returns the last traded price for a spot symbol (e.g. BTCUSDT).
func (c *Client) GetTickerLastPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	if c.restClient == nil {
		return decimal.Zero, fmt.Errorf("rest client not available")
	}
	ticker, err := c.restClient.GetTickerPrice(ctx, symbol)
	if err != nil {
		return decimal.Zero, err
	}
	return ticker.Price, nil
}

// GetTickerPrices returns last traded prices for all spot symbols.
func (c *Client) GetTickerPrices(ctx context.Context) (map[string]decimal.Decimal, error) {
	if c.restClient == nil {
		return nil, fmt.Errorf("rest client not available")
	}
	tickers, err := c.restClient.GetTickerPrices(ctx)
	if err != nil {
		return nil, err
	}

	prices := make(map[string]decimal.Decimal, len(tickers))
	for _, ticker := range tickers {
		if ticker.Symbol == "" {
			continue
		}
		prices[ticker.Symbol] = ticker.Price
	}
	return prices, nil
}
