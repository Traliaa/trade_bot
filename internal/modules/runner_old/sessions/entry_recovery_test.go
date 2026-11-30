package sessions

import (
	"testing"
	"time"

	"trade_bot/internal/models"
	okx "trade_bot/internal/modules/okx_client/service"

	"github.com/google/uuid"
)

func TestVerifiedEntryRecovery(t *testing.T) {
	start := time.Now().Add(-time.Minute)
	intent := models.EntryIntent{
		ID: uuid.New(), UserID: 1, InstID: "SOL-USDT-SWAP", PosSide: "short",
		Strategy: "donchian_v3_smart", Timeframe: "15m", CreatedAt: start,
		Size: 2, StopLoss: 90, TakeProfit: 75, ContractValue: 1,
	}
	order := okx.EntryOrder{
		ClientID: intent.ClientID(), OrderID: "order", InstID: intent.InstID,
		PosSide: "short", Side: "sell", Mode: "cross", Type: "market",
		State: "filled", Size: 2, FilledSize: 2, AvgPrice: 85,
		LastTradeID: "last", CreatedAt: start.Add(time.Second), FilledAt: start.Add(2 * time.Second),
	}
	position := models.OpenPosition{Symbol: intent.InstID, RawSide: "short", MarginMode: "cross",
		Size: 2, EntryPrice: 85, Last: 68, LastTradeID: "last"}
	stop := okx.ProtectiveOrder{ID: "sl", OrderType: "conditional", Size: 2, SL: 89, MarginMode: "cross"}
	got, reason := verifiedEntryRecovery(intent, order, []models.OpenPosition{position}, []okx.ProtectiveOrder{stop})
	if reason != "" || got.GUID != intent.ID || got.Payload.RiskDist != 5 ||
		got.Payload.StopLoss != 90 || got.Payload.CurrentStopLoss != 89 || got.Payload.AlgoID != "sl" ||
		got.Payload.OpenOrderID != "order" || got.Payload.ProfitRunnerActive {
		t.Fatalf("restored incorrect entry: trade=%+v reason=%s", got, reason)
	}

	t.Run("terminal partial fill with complete protection", func(t *testing.T) {
		partial, live, protection := order, position, stop
		partial.State, partial.FilledSize, live.Size, protection.Size = "canceled", 1, 1, 1
		got, reason := verifiedEntryRecovery(intent, partial, []models.OpenPosition{live}, []okx.ProtectiveOrder{protection})
		if reason != "" || got.Payload.EntrySize != 1 || got.Payload.RiskDist != 5 {
			t.Fatalf("terminal partial fill was not restored: trade=%+v reason=%s", got, reason)
		}
	})

	for _, tc := range []struct {
		name   string
		change func(*okx.EntryOrder, *[]models.OpenPosition, *[]okx.ProtectiveOrder)
	}{
		{"missing stop", func(_ *okx.EntryOrder, _ *[]models.OpenPosition, s *[]okx.ProtectiveOrder) { *s = nil }},
		{"partial stop", func(_ *okx.EntryOrder, _ *[]models.OpenPosition, s *[]okx.ProtectiveOrder) { (*s)[0].Size = 1 }},
		{"weaker stop", func(_ *okx.EntryOrder, _ *[]models.OpenPosition, s *[]okx.ProtectiveOrder) { (*s)[0].SL = 91 }},
		{"already reached stop", func(_ *okx.EntryOrder, p *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { (*p)[0].Last = 90 }},
		{"position modified", func(_ *okx.EntryOrder, p *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) {
			(*p)[0].LastTradeID = "different"
		}},
		{"different size", func(_ *okx.EntryOrder, p *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { (*p)[0].Size = 1 }},
		{"ambiguous legs", func(_ *okx.EntryOrder, p *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { *p = append(*p, (*p)[0]) }},
		{"net position", func(_ *okx.EntryOrder, p *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { (*p)[0].RawSide = "net" }},
		{"unrelated order", func(o *okx.EntryOrder, _ *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { o.ClientID = "different" }},
		{"pending order", func(o *okx.EntryOrder, _ *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) {
			o.State = "partially_filled"
		}},
		{"reduce-only order", func(o *okx.EntryOrder, _ *[]models.OpenPosition, _ *[]okx.ProtectiveOrder) { o.ReduceOnly = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, positions, stops := order, []models.OpenPosition{position}, []okx.ProtectiveOrder{stop}
			tc.change(&o, &positions, &stops)
			if trade, reason := verifiedEntryRecovery(intent, o, positions, stops); reason == "" || trade.GUID != uuid.Nil {
				t.Fatalf("accepted unverified recovery: %+v", trade)
			}
		})
	}
}
