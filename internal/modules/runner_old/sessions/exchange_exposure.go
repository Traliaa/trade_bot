package sessions

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"trade_bot/internal/models"
)

var ErrUnreconciledExposure = errors.New("позиции OKX требуют сверки")

// Use the symbol and side to match exchange positions independently of the
// trail cache, which can be incomplete after a failed entry or a restart.
func exchangeExposureIssues(positions []models.OpenPosition, trades []models.TradeRecord) []string {
	hasTrackedStop := make(map[models.PosKey]bool, len(trades))
	for _, tr := range trades {
		key := models.PosKey{InstID: tr.InstID, PosSide: strings.ToLower(tr.Payload.PosSide)}
		hasTrackedStop[key] = strings.TrimSpace(tr.Payload.AlgoID) != ""
	}

	var issues []string
	for _, position := range positions {
		if position.Size == 0 {
			continue
		}
		side := strings.ToLower(position.Side)
		key := models.PosKey{InstID: position.Symbol, PosSide: side}
		hasStop, tracked := hasTrackedStop[key]
		switch {
		case !tracked:
			issues = append(issues, fmt.Sprintf("%s %s: нет открытой сделки в БД", position.Symbol, side))
		case !hasStop:
			issues = append(issues, fmt.Sprintf("%s %s: SL не сохранён", position.Symbol, side))
		}
	}
	slices.Sort(issues)
	return slices.Compact(issues)
}
