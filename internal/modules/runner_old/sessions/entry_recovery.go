package sessions

import (
	"context"
	"errors"
	"math"
	"time"

	"trade_bot/internal/models"
	okx "trade_bot/internal/modules/okx_client/service"

	"go.uber.org/zap"
)

func definitiveEntryRejection(err error) bool {
	var rejected *okx.TradeError
	if !errors.As(err, &rejected) {
		return false
	}
	switch rejected.SCode {
	case "51000", "51008", "51155", "51186":
		return true
	default:
		return false
	}
}

const (
	recoveryNoIntent    = "no_entry_intent"
	recoveryOrder       = "order_unconfirmed"
	recoveryPosition    = "position_mismatch"
	recoveryStop        = "protection_unconfirmed"
	recoveryFills       = "fills_unconfirmed"
	recoveryUnavailable = "recovery_unavailable"
)

func matchingEntryOrder(intent models.EntryIntent, order okx.EntryOrder) bool {
	side := "buy"
	switch intent.PosSide {
	case "short":
		side = "sell"
	case "long":
	default:
		return false
	}
	return order.InstID == intent.InstID && order.ClientID == intent.ClientID() && order.OrderID != "" &&
		order.PosSide == intent.PosSide && order.Side == side && order.Mode == "cross" &&
		order.Type == "market" && !order.ReduceOnly && runnerPositive(intent.Size) &&
		matchingRecoveryValue(order.Size, intent.Size) && !order.CreatedAt.IsZero() &&
		!order.CreatedAt.Before(intent.CreatedAt.Add(-5*time.Second))
}

func matchingRecoveryValue(got, expected float64) bool {
	return runnerPositive(got) && runnerPositive(expected) && math.Abs(got-expected) <= expected*1e-9
}

func verifiedEntryPosition(intent models.EntryIntent, order okx.EntryOrder, positions []models.OpenPosition) (*models.OpenPosition, string) {
	terminalFill := order.State == "filled" && matchingRecoveryValue(order.FilledSize, order.Size)
	terminalPartial := order.State == "canceled" && runnerPositive(order.FilledSize) && order.FilledSize < order.Size
	if !matchingEntryOrder(intent, order) || (!terminalFill && !terminalPartial) || order.LastTradeID == "" ||
		order.FilledAt.Before(order.CreatedAt) {
		return nil, recoveryOrder
	}
	var live *models.OpenPosition
	for i := range positions {
		if positions[i].Symbol != intent.InstID {
			continue
		}
		if live != nil {
			return nil, recoveryPosition
		}
		live = &positions[i]
	}
	if live == nil || live.RawSide != intent.PosSide || live.MarginMode != "cross" ||
		live.LastTradeID != order.LastTradeID || !matchingRecoveryValue(live.Size, order.FilledSize) ||
		!matchingRecoveryValue(live.EntryPrice, order.AvgPrice) {
		return nil, recoveryPosition
	}
	return live, ""
}

func verifiedEntryRecovery(intent models.EntryIntent, order okx.EntryOrder, positions []models.OpenPosition, orders []okx.ProtectiveOrder) (models.TradeRecord, string) {
	live, reason := verifiedEntryPosition(intent, order, positions)
	if reason != "" {
		return models.TradeRecord{}, reason
	}
	risk := models.CalcRiskDist(order.AvgPrice, intent.StopLoss, intent.PosSide)
	if !runnerPositive(intent.StopLoss) || !runnerPositive(intent.TakeProfit) || !runnerPositive(risk) ||
		!runnerPositive(live.Last) || !runnerPositive(intent.ContractValue) {
		return models.TradeRecord{}, recoveryStop
	}
	long := intent.PosSide == "long"
	if (long && intent.TakeProfit <= order.AvgPrice) || (!long && intent.TakeProfit >= order.AvgPrice) {
		return models.TradeRecord{}, recoveryStop
	}
	var sl, tp okx.ProtectiveOrder
	for _, protection := range orders {
		// The normal trail code manages independent, full-size conditional orders.
		if protection.OrderType != "conditional" || protection.MarginMode != "cross" ||
			protection.ID == "" || !matchingRecoveryValue(protection.Size, live.Size) {
			return models.TradeRecord{}, recoveryStop
		}
		switch {
		case protection.SL > 0 && protection.TP == 0 && sl.ID == "":
			sl = protection
		case protection.TP > 0 && protection.SL == 0 && tp.ID == "" && matchingRecoveryValue(protection.TP, intent.TakeProfit):
			tp = protection
		default:
			return models.TradeRecord{}, recoveryStop
		}
	}
	if sl.ID == "" || (long && (sl.SL < intent.StopLoss || sl.SL >= live.Last)) ||
		(!long && (sl.SL > intent.StopLoss || sl.SL <= live.Last)) {
		return models.TradeRecord{}, recoveryStop
	}
	trade := models.TradeRecord{
		GUID: intent.ID, UserID: intent.UserID, InstID: intent.InstID, Strategy: intent.Strategy,
		Timeframe: intent.Timeframe, Status: models.TradeStatusOpen, CloseReason: models.CloseReasonUnknown,
		EntryAt: order.FilledAt, CreatedAt: order.FilledAt, UpdatedAt: time.Now().UTC(),
		Payload: models.TradePayload{
			PosSide: intent.PosSide, Side: order.Side, EntryPrice: order.AvgPrice, EntrySize: order.FilledSize,
			SignalPrice: intent.SignalPrice, StopLoss: intent.StopLoss, CurrentStopLoss: sl.SL,
			TakeProfit: intent.TakeProfit, AlgoID: sl.ID, TPAlgoID: tp.ID, OpenOrderID: order.OrderID,
			RiskDist: risk, CtVal: intent.ContractValue, Leverage: intent.Leverage,
			PlannedRiskUSDT: risk * order.FilledSize * intent.ContractValue,
		},
	}
	// This is an already improved live stop. Preserve protection flags and
	// leave runner activation to the normal current-price +3R check.
	if (long && sl.SL >= order.AvgPrice) || (!long && sl.SL <= order.AvgPrice) {
		trade.Payload.MovedToBE = true
	}
	return trade, ""
}

func (s *UserSession) recoverEntries(ctx context.Context) {
	s.ExchangeMu.RLock()
	positions, at, client := s.positionSnapshot, s.ExchangePositionsAt, s.positionSnapshotClient
	s.ExchangeMu.RUnlock()
	if client == nil || s.Repo == nil || client.EntryAccountFingerprint() == "" {
		return
	}

	intents, err := s.Repo.ListEntryIntents(ctx, s.User.TelegramID, client.EntryAccountFingerprint())
	results := make(map[models.PosKey]string, len(intents))
	status := recoveryNoIntent
	if err != nil {
		status = recoveryUnavailable
		s.Logger.Warn("entry recovery journal unavailable", zap.Error(err))
	}
	for _, intent := range intents {
		results[models.PosKey{InstID: intent.InstID, PosSide: intent.PosSide}] = s.recoverEntry(ctx, intent, client, positions)
	}
	s.ExchangeMu.Lock()
	defer s.ExchangeMu.Unlock()
	if s.positionSnapshotClient == client && s.ExchangePositionsAt.Equal(at) {
		s.positionRecoveryReasons = results
		s.positionRecoveryDefault = status
	}
}

func (s *UserSession) recoverEntry(ctx context.Context, intent models.EntryIntent, client *okx.Client, positions []models.OpenPosition) string {
	if ctx.Err() != nil || client != s.OkxClient() {
		return recoveryUnavailable
	}

	order, err := client.LookupEntryOrder(ctx, intent.InstID, intent.ClientID())
	if err != nil {
		return recoveryOrder
	}
	if order.State == "canceled" && order.FilledSize == 0 && matchingEntryOrder(intent, order) {
		if err := s.Repo.DiscardEntryIntent(ctx, intent); err != nil {
			return recoveryUnavailable
		}
		return recoveryNoIntent
	}
	if _, reason := verifiedEntryPosition(intent, order, positions); reason != "" {
		return reason
	}
	fills, err := client.RecentFills(ctx, intent.InstID, 100)
	if err != nil {
		return recoveryFills
	}
	entryFills := make([]models.TradeFill, 0)
	seen := make(map[string]bool)
	var fees float64
	for _, fill := range fills {
		if fill.OrderID != order.OrderID {
			continue
		}
		if fill.TradeID == "" || seen[fill.TradeID] || fill.InstID != intent.InstID ||
			fill.Side != order.Side || fill.PosSide != order.PosSide ||
			!runnerPositive(fill.FillSz) || !runnerPositive(fill.FillPx) || fill.FillTime.IsZero() ||
			math.IsNaN(fill.Fee) || math.IsInf(fill.Fee, 0) {
			return recoveryFills
		}
		seen[fill.TradeID] = true
		entryFills = append(entryFills, fill)
		fees += fill.Fee
	}
	price, size := fillVWAP(entryFills)
	if !seen[order.LastTradeID] || !matchingRecoveryValue(size, order.FilledSize) || !matchingRecoveryValue(price, order.AvgPrice) {
		return recoveryFills
	}

	protection, err := client.PendingProtection(ctx, intent.InstID, intent.PosSide)
	if err != nil {
		return recoveryStop
	}
	s.TrailExecMu.Lock()
	defer s.TrailExecMu.Unlock()
	if ctx.Err() != nil || client != s.OkxClient() {
		return recoveryUnavailable
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Read position identity again just before writing history. An external
	// fill between the initial snapshot and protection lookup invalidates it.
	live, err := client.OpenPositions(checkCtx)
	if err != nil {
		return recoveryUnavailable
	}
	tr, reason := verifiedEntryRecovery(intent, order, live, protection)
	if reason != "" {
		return reason
	}
	tr.Payload.TotalFees = fees
	recorded, err := s.Repo.CompleteEntry(checkCtx, tr, tradeFillRecordsForSession(tr, entryFills, models.TradeFillRoleEntry))
	if err != nil {
		s.Logger.Warn("could not persist recovered position", zap.String("instId", intent.InstID), zap.Error(err))
		return recoveryUnavailable
	}
	if recorded {
		st := trailStateFromTrade(tr)
		s.upsertTrailState(st)
		s.Logger.Info("exchange position recovered", zap.String("instId", intent.InstID), zap.String("posSide", intent.PosSide))
	}
	return ""
}
