package sessions

import (
	"reflect"
	"testing"
	"trade_bot/internal/models"
)

func TestExchangeExposureRequiresMatchingSideAndRecordedStop(t *testing.T) {
	positions := []models.OpenPosition{
		{Symbol: "D-USDT-SWAP", Side: "long", Size: 0},
		{Symbol: "C-USDT-SWAP", Side: "short", Size: 1},
		{Symbol: "B-USDT-SWAP", Side: "short", Size: 2},
		{Symbol: "A-USDT-SWAP", Side: "long", Size: 3},
	}
	trades := []models.TradeRecord{
		{InstID: "A-USDT-SWAP", Payload: models.TradePayload{PosSide: "long", AlgoID: "sl-a", ProfitRunnerActive: true}},
		{InstID: "B-USDT-SWAP", Payload: models.TradePayload{PosSide: "short"}},
		{InstID: "C-USDT-SWAP", Payload: models.TradePayload{PosSide: "long", AlgoID: "sl-c"}},
	}
	want := []string{"B-USDT-SWAP short: SL не сохранён", "C-USDT-SWAP short: нет открытой сделки в БД"}
	if got := exchangeExposureIssues(positions, trades); !reflect.DeepEqual(got, want) {
		t.Fatalf("issues = %v, want %v", got, want)
	}
}

func TestRecoverySkipsAnEntryWithFailedInitialProtection(t *testing.T) {
	trade := models.TradeRecord{Payload: models.TradePayload{
		PosSide: "short", EntryPrice: 100, EntrySize: 2, StopLoss: 105,
		EntryProtectionFailed: true,
	}}
	if state := trailStateFromTrade(trade); state != nil {
		t.Fatalf("restored an unprotected entry: %+v", state)
	}
}
