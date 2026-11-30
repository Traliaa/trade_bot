package sessions

import (
	"math"
	"testing"
	"time"
	"trade_bot/internal/models"
	okx "trade_bot/internal/modules/okx_client/service"
)

func TestExchangeSnapshotReportsOnlyUntrackedPositions(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	session := &UserSession{
		ExchangePositionsAt: now,
		positionSnapshot: []models.OpenPosition{
			{Symbol: "SOL-USDT-SWAP", Side: "short", Size: 0.16},
			{Symbol: "SOL-USDT-SWAP", Side: "long", Size: 0.20, EntryPrice: 85.28},
			{Symbol: "AAVE-USDT-SWAP", Side: "long", Size: -0.8},
			{Symbol: "ZERO-USDT-SWAP", Side: "long", Size: 0},
			{Symbol: "INVALID-USDT-SWAP", Side: "long", Size: math.NaN()},
		},
	}
	open := []models.TradeRecord{{InstID: "SOL-USDT-SWAP", Payload: models.TradePayload{PosSide: "short"}}}
	got := session.UntrackedPositionSnapshot(open, now)
	if got.At == nil || !got.At.Equal(now) || got.Stale {
		t.Fatalf("invalid freshness: %+v", got)
	}
	if len(got.Untracked) != 2 || got.Untracked[0].Symbol != "AAVE-USDT-SWAP" ||
		got.Untracked[0].Side != "short" || got.Untracked[0].Size != 0.8 ||
		got.Untracked[1].Side != "long" || got.Untracked[1].EntryPrice != 85.28 {
		t.Fatalf("unexpected untracked positions: %+v", got.Untracked)
	}

	got.Untracked[0].Size = 99
	stale := session.UntrackedPositionSnapshot(open, now.Add(11*time.Minute))
	if !stale.Stale || stale.Untracked[0].Size != 0.8 {
		t.Fatalf("stale snapshot corrupted or unmarked: %+v", stale)
	}
}

func TestExchangeSnapshotDistinguishesPendingAndEmpty(t *testing.T) {
	now := time.Now()
	session := &UserSession{}
	if got := session.UntrackedPositionSnapshot(nil, now); got.At != nil {
		t.Fatalf("unexpected snapshot before first refresh: %+v", got)
	}
	session.ExchangePositionsAt = now
	if got := session.UntrackedPositionSnapshot(nil, now); got.At == nil || got.Untracked == nil || len(got.Untracked) != 0 {
		t.Fatalf("expected a confirmed empty snapshot: %+v", got)
	}
}

func TestExchangeSnapshotBelongsToCurrentOKXClient(t *testing.T) {
	user := &models.UserSettings{}
	session := &UserSession{Okx: okx.NewClient(user)}
	session.ExchangePositionsAt = time.Now()
	session.positionSnapshot = []models.OpenPosition{{Symbol: "SOL-USDT-SWAP", Side: "short", Size: 1}}
	session.positionSnapshotClient = session.Okx

	session.UpdateOKXClient(user)
	if got := session.UntrackedPositionSnapshot(nil, time.Now()); len(got.Untracked) != 1 {
		t.Fatalf("unchanged credentials invalidated the snapshot: %+v", got)
	}

	user.Settings.TradingSettings.OKXAPIKey = "test-other-account"
	session.UpdateOKXClient(user)
	if got := session.UntrackedPositionSnapshot(nil, time.Now()); got.At != nil || len(got.Untracked) != 0 {
		t.Fatalf("old account's positions were published: %+v", got)
	}
}
