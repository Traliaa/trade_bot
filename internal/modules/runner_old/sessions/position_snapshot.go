package sessions

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
	"trade_bot/internal/models"
)

// UntrackedPositionSnapshot reads the worker's exchange snapshot for display.
// It does not add trade records or change the order and position guards.
func (s *UserSession) UntrackedPositionSnapshot(trades []models.TradeRecord, now time.Time) models.ExchangePositionSnapshot {
	s.ExchangeMu.RLock()
	at, positions, client := s.ExchangePositionsAt, s.positionSnapshot, s.positionSnapshotClient
	reasons, status := s.positionRecoveryReasons, s.positionRecoveryDefault
	s.ExchangeMu.RUnlock()

	view := models.ExchangePositionSnapshot{Untracked: []models.ExchangePositionView{}}
	if at.IsZero() || client != s.OkxClient() {
		return view
	}
	view.At = &at
	view.Stale = now.Sub(at) > 2*positionCacheRefreshInterval
	tracked := make(map[models.PosKey]bool, len(trades))
	for _, trade := range trades {
		tracked[models.PosKey{InstID: trade.InstID, PosSide: strings.ToLower(trade.Payload.PosSide)}] = true
	}
	// The published slice is immutable. RefreshPositions replaces it as a whole.
	for _, position := range positions {
		side := position.Side
		if position.Size < 0 {
			side = "short"
		}
		size := knownPositive(math.Abs(position.Size))
		key := models.PosKey{InstID: position.Symbol, PosSide: side}
		if size == 0 || position.Symbol == "" || (side != "long" && side != "short") ||
			tracked[key] {
			continue
		}
		reason, exists := reasons[key]
		if !exists {
			reason = status
		}
		view.Untracked = append(view.Untracked, models.ExchangePositionView{
			Symbol:         position.Symbol,
			Side:           side,
			MarginMode:     position.MarginMode,
			Size:           size,
			EntryPrice:     knownPositive(position.EntryPrice),
			CurrentPrice:   knownPositive(position.LastPrice),
			RecoveryReason: reason,
		})
	}
	slices.SortStableFunc(view.Untracked, func(a, b models.ExchangePositionView) int {
		return cmp.Or(cmp.Compare(a.Symbol, b.Symbol), cmp.Compare(a.Side, b.Side), cmp.Compare(a.MarginMode, b.MarginMode))
	})
	return view
}

func knownPositive(value float64) float64 {
	if value > 0 && !math.IsInf(value, 0) {
		return value
	}
	return 0
}
