package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"trade_bot/internal/base"
	"trade_bot/internal/models"
	"trade_bot/internal/modules/config"
	okx "trade_bot/internal/modules/okx_client/service"
	"trade_bot/internal/modules/repository/pg"
	"trade_bot/internal/modules/runner_old/sessions"
	strategy "trade_bot/internal/modules/strategy/service"
	"trade_bot/pkg/db"

	tgbot "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

type entryTestTransport func(*http.Request) (*http.Response, error)

func (f entryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type entryTestNotifier struct{ messages []string }

func (n *entryTestNotifier) Send(_ context.Context, _ int64, msg string) (tgbot.Message, error) {
	n.messages = append(n.messages, msg)
	return tgbot.Message{}, nil
}
func (n *entryTestNotifier) SendF(_ context.Context, _ int64, format string, args ...any) (tgbot.Message, error) {
	n.messages = append(n.messages, fmt.Sprintf(format, args...))
	return tgbot.Message{}, nil
}

func TestExchangeExposureBlocksNewEntryAndFailedProtectionPersists(t *testing.T) {
	dsn := os.Getenv("TRADE_REPORT_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated loopback trade_report_test")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || poolCfg.ConnConfig.Host != "127.0.0.1" || poolCfg.ConnConfig.Database != "trade_report_test" {
		t.Fatal("local test DB only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, file := range []string{"0003_add_trade_history.sql", "0004_add_trade_fills.sql", "0007_instrument_entry_blocks.sql", "0008_add_research_entry_snapshot.sql", "0009_entry_intents.sql"} {
		raw, err := os.ReadFile("../../../../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		up := strings.Split(string(raw), "-- +goose Down")[0]
		up = strings.ReplaceAll(up, "CREATE TABLE public.instrument_entry_blocks", "CREATE TABLE IF NOT EXISTS public.instrument_entry_blocks")
		if _, err = pool.Exec(ctx, up); err != nil {
			t.Fatal(err)
		}
	}

	previousTransport := http.DefaultTransport
	defer func() { http.DefaultTransport = previousTransport }()
	repo := pg.NewUser(db.NewPgTxManager(pool))
	settings := models.Settings{TradingSettings: models.TradingSettings{OKXAPIKey: "test", OKXAPISecret: "test", OKXPassphrase: "test"}}
	user := &models.UserSettings{TelegramID: time.Now().UnixNano(), Settings: settings}
	client := okx.NewClient(user)
	var marketOrders int
	var exposureOpen bool
	http.DefaultTransport = entryTestTransport(func(r *http.Request) (*http.Response, error) {
		response := `{"code":"0","data":[]}`
		switch r.URL.Path {
		case "/api/v5/account/positions":
			if exposureOpen {
				response = `{"code":"0","data":[{"instId":"ETH-USDT-SWAP","posSide":"long","pos":"2","avgPx":"101","markPx":"101"}]}`
			}
		case "/api/v5/public/instruments":
			response = `{"code":"0","data":[{"instId":"ETH-USDT-SWAP","ctType":"linear","settleCcy":"USDT","ctValCcy":"ETH","lotSz":"1","minSz":"1","tickSz":"0.1","ctVal":"1","ctMult":"1"}]}`
		case "/api/v5/market/ticker":
			response = `{"code":"0","data":[{"last":"101"}]}`
		case "/api/v5/trade/order":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"reduceOnly":true`) {
				response = `{"code":"1","data":[{"sCode":"51000","sMsg":"close rejected"}]}`
			} else {
				var order struct {
					ClientID string `json:"clOrdId"`
				}
				if err := json.Unmarshal(raw, &order); err != nil {
					t.Fatal(err)
				}
				intents, err := repo.ListEntryIntents(ctx, user.TelegramID, client.EntryAccountFingerprint())
				if err != nil || len(intents) != 1 || intents[0].ClientID() != order.ClientID || len(order.ClientID) != 32 {
					t.Fatalf("market request lacked a committed entry intent: count=%d err=%v", len(intents), err)
				}
				marketOrders++
				exposureOpen = true
				response = `{"code":"0","data":[{"ordId":"accepted-entry","sCode":"0"}]}`
			}
		case "/api/v5/trade/fills":
			response = `{"code":"0","data":[{"instId":"ETH-USDT-SWAP","posSide":"long","side":"buy","ordId":"accepted-entry","fillPx":"101","fillSz":"2","fee":"-0.01","fillPnl":"0","tradeId":"entry-fill","ts":"1791356400001","fillTime":"1791356400000"}]}`
		case "/api/v5/trade/order-algo":
			response = `{"code":"1","data":[{"sCode":"51000","sMsg":"stop rejected"}]}`
		default:
			t.Fatalf("unexpected exchange request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})

	notifier := &entryTestNotifier{}
	logger := zap.NewNop()
	cfg := &config.Config{}
	sess := &sessions.UserSession{Base: base.Base{Logger: logger}, Config: cfg, User: user, Repo: repo, Okx: client, Notifier: notifier}
	sess.InitSettings(settings)
	r := &Service{Base: base.Base{Logger: logger}, Repository: repo, config: cfg, strategy: &strategy.Service{}}
	params := models.TradeParams{Direction: "BUY", Entry: 100, Size: 2, SL: 95, TP: 115, RiskDist: 5,
		SizeMeta: &models.SizeCalcResult{NormalizedSz: 2, LotSz: 1, MinSz: 1, CtVal: 1}}
	// The account already has an external position, even though its trade history is empty.
	exposureOpen = true
	r.executeEntry(ctx, sess, models.Signal{InstID: "BTC-USDT-SWAP", Price: 100}, &params, "buy")
	if marketOrders != 0 || r.ExecutionStats()["exchange_exposure"] != 1 {
		t.Fatalf("entry ignored the existing exposure: orders=%d stats=%v", marketOrders, r.ExecutionStats())
	}
	notifier.messages = nil
	exposureOpen = false
	r.executeEntry(ctx, sess, models.Signal{InstID: "ETH-USDT-SWAP", Price: 100}, &params, "buy")
	open, err := repo.ListOpenTrades(ctx, user.TelegramID)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Payload.OpenOrderID != "accepted-entry" || !open[0].Payload.EntryProtectionFailed || open[0].Payload.AlgoID != "" {
		t.Fatalf("accepted entry wasn't recorded as unprotected: %+v", open)
	}
	fills, err := repo.ListTradeFills(ctx, open[0].GUID)
	if err != nil || len(fills) != 1 || fills[0].FillSize != 2 || fills[0].FillPrice != 101 {
		t.Fatalf("entry execution wasn't recorded: %+v, %v", fills, err)
	}
	if len(sess.TrailStates) != 0 || len(notifier.messages) != 1 || !strings.Contains(notifier.messages[0], "SL не подтверждён") {
		t.Fatalf("unprotected trade was treated as a normal entry: trails=%d notices=%v", len(sess.TrailStates), notifier.messages)
	}

	r.executeEntry(ctx, sess, models.Signal{InstID: "BTC-USDT-SWAP", Price: 100}, &params, "buy")
	if marketOrders != 1 || r.ExecutionStats()["exchange_exposure"] != 2 {
		t.Fatalf("another entry bypassed the guard: orders=%d stats=%v", marketOrders, r.ExecutionStats())
	}
}
