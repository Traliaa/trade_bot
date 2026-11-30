package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"trade_bot/internal/base"
	"trade_bot/internal/models"
	okx "trade_bot/internal/modules/okx_client/service"
	"trade_bot/internal/modules/repository/pg"
	"trade_bot/pkg/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

func TestRecoveryReplaysOnlyVerifiedEntryAfterRestart(t *testing.T) {
	dsn := os.Getenv("TRADE_REPORT_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated loopback trade_report_test")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "trade_report_test" {
		t.Fatal("local test DB only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := pg.NewUser(db.NewPgTxManager(pool))
	for _, migration := range []string{"0003_add_trade_history.sql", "0004_add_trade_fills.sql", "0008_add_research_entry_snapshot.sql", "0009_entry_intents.sql"} {
		raw, err := os.ReadFile("../../../../migrations/" + migration)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, strings.Split(string(raw), "-- +goose Down")[0]); err != nil {
			t.Fatal(err)
		}
	}
	user := &models.UserSettings{TelegramID: time.Now().UnixNano(), Settings: models.Settings{
		TradingSettings: models.TradingSettings{OKXAPIKey: "fixture", OKXAPISecret: "fixture", OKXPassphrase: "fixture"},
	}}
	client := okx.NewClient(user)
	intent := models.EntryIntent{
		ID: uuid.New(), Account: client.EntryAccountFingerprint(), UserID: user.TelegramID,
		InstID: "SOL-USDT-SWAP", Strategy: "donchian_v3_smart", Timeframe: "15m", PosSide: "short",
		Size: 2, StopLoss: 90, TakeProfit: 75, ContractValue: 1,
		CreatedAt: time.Now().UTC().Add(-time.Minute),
	}
	if err := repo.ReserveEntry(ctx, intent); err != nil {
		t.Fatal(err)
	}
	other := intent
	other.ID = uuid.New()
	if err := repo.ReserveEntry(ctx, other); !errors.Is(err, pg.ErrEntryIntentPending) {
		t.Fatalf("uncertain entry did not block a duplicate reservation: %v", err)
	}
	s := &UserSession{Base: base.Base{Logger: zap.NewNop()}, User: user, Repo: repo, Okx: client}
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	protectionPresent := false
	orderAt, fillAt := intent.CreatedAt.Add(time.Second).UnixMilli(), intent.CreatedAt.Add(2*time.Second).UnixMilli()
	http.DefaultTransport = protectionTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatalf("recovery sent an exchange mutation: %s", r.Method)
		}
		body := `{"code":"0","data":[]}`
		switch r.URL.Path {
		case "/api/v5/account/positions":
			body = `{"code":"0","data":[{"instId":"SOL-USDT-SWAP","posSide":"short","mgnMode":"cross","pos":"2","avgPx":"85","last":"68","tradeId":"last-fill"}]}`
		case "/api/v5/public/instruments":
			body = `{"code":"0","data":[{"instId":"SOL-USDT-SWAP","ctType":"linear","settleCcy":"USDT","ctValCcy":"SOL","lotSz":"1","minSz":"1","tickSz":"0.1","ctVal":"1","ctMult":"1"}]}`
		case "/api/v5/market/ticker":
			body = `{"code":"0","data":[{"last":"68"}]}`
		case "/api/v5/trade/order":
			if r.URL.Query().Get("clOrdId") != intent.ClientID() || r.URL.Query().Get("instId") != intent.InstID {
				t.Fatal("entry looked up by an unrelated client ID")
			}
			body = fmt.Sprintf(`{"code":"0","data":[{"ordId":"entry-order","clOrdId":"%s","instId":"SOL-USDT-SWAP","posSide":"short","side":"sell","ordType":"market","tdMode":"cross","reduceOnly":"false","sz":"2","accFillSz":"2","avgPx":"85","tradeId":"last-fill","cTime":"%d","fillTime":"%d","state":"filled"}]}`, intent.ClientID(), orderAt, fillAt)
		case "/api/v5/trade/fills":
			body = fmt.Sprintf(`{"code":"0","data":[{"instId":"SOL-USDT-SWAP","posSide":"short","side":"sell","ordId":"entry-order","fillPx":"85","fillSz":"2","fee":"-0.03","tradeId":"last-fill","ts":"%d","fillTime":"%d"}]}`, fillAt, fillAt)
		case "/api/v5/trade/orders-algo-pending":
			if protectionPresent && r.URL.Query().Get("ordType") == "conditional" {
				body = `{"code":"0","data":[{"instId":"SOL-USDT-SWAP","posSide":"short","side":"buy","tdMode":"cross","state":"live","sz":"2","algoId":"full-stop","slTriggerPx":"89","slTriggerPxType":"last","slOrdPx":"-1"}]}`
			}
		default:
			t.Fatalf("unexpected request path: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	s.refreshAndRecoverEntries(ctx)
	if entries, err := repo.ListOpenTrades(ctx, user.TelegramID); err != nil || len(entries) != 0 {
		t.Fatalf("restored a position with missing stop: entries=%d err=%v", len(entries), err)
	}
	view := s.UntrackedPositionSnapshot(nil, time.Now())
	if len(view.Untracked) != 1 || view.Untracked[0].RecoveryReason != recoveryStop {
		t.Fatalf("missing stop was not reported: %+v", view)
	}

	protectionPresent = true
	s.refreshAndRecoverEntries(ctx)
	s.refreshAndRecoverEntries(ctx)
	trades, err := repo.ListOpenTrades(ctx, user.TelegramID)
	if err != nil || len(trades) != 1 || trades[0].GUID != intent.ID || trades[0].Payload.TotalFees != -0.03 {
		t.Fatalf("recovery did not record exactly one verified trade: trades=%+v err=%v", trades, err)
	}
	if got := s.TrailStates[models.PosKey{InstID: intent.InstID, PosSide: intent.PosSide}]; got == nil || got.SL != 89 || got.RiskDist != 5 || got.ProfitRunnerActive {
		t.Fatalf("unexpected restored trail state: %+v", got)
	}
	if fills, err := repo.ListTradeFills(ctx, intent.ID); err != nil || len(fills) != 1 {
		t.Fatalf("verified fills were not committed: fills=%d err=%v", len(fills), err)
	}
	if intents, err := repo.ListEntryIntents(ctx, user.TelegramID, intent.Account); err != nil || len(intents) != 0 {
		t.Fatalf("completed intent remained: intents=%d err=%v", len(intents), err)
	}
}
