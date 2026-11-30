package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"trade_bot/internal/base"
	"trade_bot/internal/helper"
	"trade_bot/internal/models"
	"trade_bot/internal/modules/config"
	"trade_bot/internal/modules/repository/pg"
	"trade_bot/internal/modules/runner_old/sessions"
	strategy "trade_bot/internal/modules/strategy/service"

	tgbot "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// Params - parameters.
type Params struct {
	fx.In
	Config *ModuleConfig
}
type TelegramNotifier interface {
	SendF(ctx context.Context, chatID int64, format string, args ...any) (tgbot.Message, error)
	Send(ctx context.Context, chatID int64, msg string) (tgbot.Message, error)
	Confirm(ctx context.Context, chatID int64, prompt string, timeout time.Duration) bool
}

type UserSettingsSnapshot struct {
	UserID   int64
	Settings *models.UserSettings
}

// Service хранит активных юзеров и раздаёт сигналы.
type Service struct {
	base.Base

	mu               sync.RWMutex
	lastSignal       *models.SignalSnapshot
	users            map[int64]*sessions.UserSession // userID -> сессия
	Repository       *pg.User
	TelegramNotifier TelegramNotifier
	config           *config.Config
	strategy         *strategy.Service
	diagnosticsMu    sync.Mutex
	diagnostics      map[string]uint64
	notices          map[string]noticeWindow
}

func NewService(
	params Params,
	Repository *pg.User,
	TelegramNotifier TelegramNotifier,
	strategy *strategy.Service,
) *Service {
	return &Service{
		users:            make(map[int64]*sessions.UserSession),
		Repository:       Repository,
		TelegramNotifier: TelegramNotifier,
		config:           params.Config.cfg,
		strategy:         strategy,
	}
}

// Start ...
func (r *Service) Start(ctx context.Context, sigs chan models.Signal, candles chan models.CandleTick) error {
	ctx, shouldStart, started, stopped := r.StartInit(ctx)
	if !shouldStart {
		return nil
	}

	go func() {
		started()
		defer stopped()

		r.Logger.Debug("Цикл запуска начат")
		defer r.Logger.Debug("Цикл запуска остановлен")

		r.RestoreEnabled(ctx)

		agg := NewCandleAgg()

		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			// 1) ingest 1m candles
			case ct, ok := <-candles:
				if !ok {
					return
				}
				if helper.NormTF(ct.TimeframeRaw) == "1m" {
					agg.Put(ct)
				}
				// 2) route signals
			case sig, ok := <-sigs:
				if !ok {
					return
				}
				r.OnSignal(ctx, sig)
				// 3) periodic drain
			case <-ticker.C:
				batch := agg.Drain()
				for _, ct := range batch {
					r.OnCandleClose(ctx, ct)
				}
			}
		}
	}()
	return nil
}

func (r *Service) OnSignal(ctx context.Context, sig models.Signal) {
	r.countDecision("signals_received")
	if r.strategy != nil && !r.strategy.EntryAllowed(sig.InstID) {
		r.countDecision("universe_or_stale_stream")
		return
	}
	r.mu.Lock()
	r.lastSignal = &models.SignalSnapshot{Symbol: sig.InstID, Side: sig.Side, Price: sig.Price, CreatedAt: sig.CreatedAt}
	r.mu.Unlock()
	r.mu.RLock()
	defer r.mu.RUnlock()

	r.Logger.Info("signal",
		zap.String("instId", sig.InstID),
		zap.String("tf", sig.TF),
		zap.String("side", string(sig.Side)),
		zap.Float64("price", sig.Price),
	)
	if sig.Strategy == models.StrategyDonchianV3 &&
		sig.Side == models.SideSell &&
		!r.config.Strategy.V3.AllowShorts {
		r.countDecision("shorts_disabled")
		r.Logger.Info("short signal blocked by v3 safety profile", zap.String("instId", sig.InstID))
		return
	}

	for _, sess := range r.users {
		r.countDecision("account_candidates")
		if err := sess.CheckEntryAllowed(ctx, sig.InstID); err != nil {
			if errors.Is(err, sessions.ErrEntryBlocked) {
				r.countDecision("instrument_restricted")
			} else {
				r.countDecision("restriction_check_failed")
				r.Logger.Warn("entry restriction check failed; entry skipped", zap.Error(err), zap.String("instId", sig.InstID))
			}
			continue
		}
		// 1. лимит по открытым позициям
		maxOpenPositions := sess.User.Settings.TradingSettings.MaxOpenPositions
		if sig.Strategy == models.StrategyDonchianV3 {
			capPositions := r.config.Strategy.V3.MaxOpenPositions
			if capPositions > 0 && (maxOpenPositions <= 0 || maxOpenPositions > capPositions) {
				maxOpenPositions = capPositions
			}
		}
		if maxOpenPositions > 0 {
			sess.TrailMu.RLock()
			openCount := len(sess.TrailStates)
			sess.TrailMu.RUnlock()
			if openCount >= maxOpenPositions {
				r.notifyReject(ctx, sess, "position_limit",
					"⚠️ [%s] Лимит открытых позиций (%d) достигнут, сигнал пропущен",
					sig.InstID, maxOpenPositions,
				)
				continue
			}
		}

		sess.TrailMu.RLock()
		longs, shorts := countOpenSides(sess.TrailStates)

		side := strings.ToLower(string(sig.Side))
		isLong := side == "buy" || side == "long"
		isShort := side == "sell" || side == "short"

		posSide := "long"
		if isShort {
			posSide = "short"
		}
		hasSameInst := hasOpenInstID(sess.TrailStates, sig.InstID)
		hasSameInstSide := hasOpenInstIDSide(sess.TrailStates, sig.InstID, posSide)
		sess.TrailMu.RUnlock()

		// 1.05 Один инструмент = одна открытая позиция.
		if hasSameInst {
			r.notifyReject(ctx, sess, "position_exists",
				"⚠️ [%s] Уже есть открытая позиция по инструменту, сигнал пропущен",
				sig.InstID,
			)
			continue
		}

		// Дополнительный guard на ту же сторону.
		if hasSameInstSide {
			r.notifyReject(ctx, sess, "position_exists",
				"⚠️ [%s] Уже есть открытая %s позиция, сигнал пропущен",
				sig.InstID,
				strings.ToUpper(posSide),
			)
			continue
		}

		// 1.1 лимит по стороне
		if isLong &&
			sess.User.Settings.TradingSettings.MaxLongPositions > 0 &&
			longs >= sess.User.Settings.TradingSettings.MaxLongPositions {

			r.notifyReject(ctx, sess, "long_limit",
				"⚠️ [%s] Лимит LONG позиций (%d) достигнут, сигнал пропущен",
				sig.InstID,
				sess.User.Settings.TradingSettings.MaxLongPositions,
			)
			continue
		}

		if isShort &&
			sess.User.Settings.TradingSettings.MaxShortPositions > 0 &&
			shorts >= sess.User.Settings.TradingSettings.MaxShortPositions {

			r.notifyReject(ctx, sess, "short_limit",
				"⚠️ [%s] Лимит SHORT позиций (%d) достигнут, сигнал пропущен",
				sig.InstID,
				sess.User.Settings.TradingSettings.MaxShortPositions,
			)
			continue
		}

		var (
			params *models.TradeParams
			err    error
		)
		switch sig.Strategy {
		case models.StrategyDonchianV3:
			params, err = sess.CalcTradeParamsV3(ctx, sig, sig.LTFCandles, sig.HTFCandles)
			if err != nil {
				r.countDecision("parameter_error")
				sess.Notifier.SendF(ctx, sess.User.TelegramID,
					"❗️ [%s] Ошибка расчёта параметров сделки: %v",
					sig.InstID, err,
				)
				continue
			}
		default:
			params, err = sess.CalcTradeParams(ctx, sig.InstID, string(sig.Side), sig.Price)
			if err != nil {
				r.countDecision("parameter_error")
				sess.Notifier.SendF(ctx, sess.User.TelegramID,
					"❗️ [%s] Ошибка расчёта параметров сделки: %v",
					sig.InstID, err,
				)
				continue
			}
		}

		r.executeEntry(ctx, sess, sig, params, side)
	}
}

func (r *Service) executeEntry(ctx context.Context, sess *sessions.UserSession, sig models.Signal, params *models.TradeParams, side string) {
	// Match the session's ordering for reconciliation and protective orders.
	sess.TrailExecMu.Lock()
	defer sess.TrailExecMu.Unlock()

	r.countDecision("order_attempts")
	res, openErr := sess.OpenPositionWithTpSl(ctx, sig, params)
	if res == nil {
		if errors.Is(openErr, pg.ErrEntryIntentPending) {
			r.notifyReject(ctx, sess, "entry_intent_pending", "⚠️ [%s] Предыдущая заявка требует сверки с OKX.", sig.InstID)
			return
		}
		if errors.Is(openErr, sessions.ErrUnreconciledExposure) {
			r.notifyReject(ctx, sess, "exchange_exposure", "⚠️ Новые входы приостановлены: %v", openErr)
			return
		}
		r.countDecision("order_error")
		var blocked *sessions.EntryBlockedError
		if errors.As(openErr, &blocked) {
			r.countDecision("instrument_restricted")
			if blocked.PersistenceErr != nil {
				r.Logger.Error("persist instrument restriction failed", zap.Error(blocked.PersistenceErr), zap.String("instId", sig.InstID))
			}
			if blocked.First {
				sess.Notifier.SendF(ctx, sess.User.TelegramID, "⛔️ [%s] OKX запретила торговлю для этого аккаунта (51155). Новые входы исключены; сопровождение открытых позиций продолжается.", sig.InstID)
			}
			return
		}
		sess.Notifier.SendF(ctx, sess.User.TelegramID,
			"❗️ [%s] Ошибка открытия ордера: %v",
			sig.InstID, openErr,
		)
		return
	}

	r.countDecision("opened")
	if openErr != nil {
		r.countDecision("entry_protection_failed")
		r.Logger.Error("accepted entry has no confirmed stop", zap.Error(openErr), zap.String("instId", sig.InstID))
	}
	now := res.EntryAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	trade := models.TradeRecord{
		GUID:        res.EntryID,
		UserID:      sess.User.TelegramID,
		InstID:      sig.InstID,
		Strategy:    string(sig.Strategy),
		Timeframe:   sig.TF,
		Status:      models.TradeStatusOpen,
		CloseReason: models.CloseReasonUnknown,
		EntryAt:     now,
		CreatedAt:   now,
		UpdatedAt:   now,
		Payload: models.TradePayload{
			PosSide:               res.PosSide,
			Side:                  side,
			EntryPrice:            res.Entry,
			SignalPrice:           sig.Price,
			EntrySize:             params.Size,
			StopLoss:              params.SL,
			TakeProfit:            params.TP,
			Leverage:              int64(sess.User.Settings.TradingSettings.Leverage),
			OpenOrderID:           res.OrderID,
			EntryProtectionFailed: openErr != nil,
			AlgoID:                res.SLAlgoID,
			RiskDist:              params.RiskDist,
			PlannedRiskUSDT:       actualRiskUSDT(params),
			CtVal:                 params.SizeMeta.CtVal,
			TPAlgoID:              res.TPAlgoID,
			EntrySlippageBps:      entrySlippageBps(sig.Price, res.Entry, res.PosSide),
			TotalFees:             entryFillFees(res.Fills),
			ConfigSnapshot:        tradeConfigSnapshot(sess, r.strategy),

			EntrySignalScore:       sig.Diagnostics.Score,
			EntryOppositeScore:     sig.Diagnostics.OppositeScore,
			EntryRetestLevel:       sig.Diagnostics.RetestLevel,
			EntryRetestDistancePct: sig.Diagnostics.RetestDistancePct,
			EntryClosePos:          sig.Diagnostics.ClosePos,
			EntryImpulseBodyPct:    sig.Diagnostics.ImpulseBodyPct,
			EntryHTFBias:           string(sig.Diagnostics.HTFBias),
			EntryChannelWidthPct:   sig.Diagnostics.ChannelWidthPct,
			EntryCompressed:        sig.Diagnostics.Compressed,
			EntryVolatilityOK:      sig.Diagnostics.VolatilityOK,
			EntryVolumeRatio:       sig.Diagnostics.VolumeRatio,
			EntryRetestScore:       sig.Diagnostics.RetestScore,
			EntryCloseScore:        sig.Diagnostics.CloseScore,
			EntryReclaimScore:      sig.Diagnostics.ReclaimScore,
			EntryImpulseScore:      sig.Diagnostics.ImpulseScore,
			EntryStructureScore:    sig.Diagnostics.StructureScore,
		},
	}

	recorder := researchEntryRecorder{
		cfg: r.config.ResearchCapture, build: cachedResearchBuild,
		newID: newResearchCaptureID, count: r.countDecision,
		create: func(ctx context.Context, trade models.TradeRecord) error {
			recorded, err := r.Repository.CompleteEntry(ctx, trade, tradeFillRecords(trade, res.Fills, models.TradeFillRoleEntry))
			if err == nil && !recorded {
				return errors.New("entry reservation unavailable")
			}
			return err
		},
	}
	// An external entry is irreversible. Allow a bounded attempt to record
	// its outcome even if the signal context was canceled in the meantime.
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	saveErr := recorder.save(saveCtx, trade, params, res)
	if saveErr != nil {
		r.countDecision("entry_history_failed")
		r.Logger.Error("create trade history failed",
			zap.Error(saveErr),
			zap.String("instId", sig.InstID),
		)
	}

	cancelSave()

	if saveErr == nil && openErr == nil && res.SLAlgoID != "" {
		key := models.PosKey{InstID: sig.InstID, PosSide: res.PosSide}

		sess.TrailMu.Lock()
		if sess.TrailStates == nil {
			sess.TrailStates = make(map[models.PosKey]*models.PositionTrailState)
		}
		sess.TrailStates[key] = &models.PositionTrailState{
			InstID:   sig.InstID,
			PosSide:  res.PosSide,
			Entry:    res.Entry,
			SL:       params.SL,
			TP:       params.TP,
			RiskDist: params.RiskDist,
			TickSz:   params.TickSize,
			AlgoID:   res.SLAlgoID,
			TPAlgoID: res.TPAlgoID,
			Size:     params.Size,
			MFE:      res.Entry,
			OpenedAt: now,
		}
		sess.TrailMu.Unlock()
	}

	switch {
	case openErr != nil && saveErr != nil:
		sess.Notifier.SendF(ctx, sess.User.TelegramID,
			"⚠️ [%s] OKX приняла вход, SL не подтверждён и история не сохранена. Проверь позицию на бирже: %v", sig.InstID, openErr)
	case openErr != nil:
		sess.Notifier.SendF(ctx, sess.User.TelegramID,
			"⚠️ [%s] OKX приняла вход, SL не подтверждён. Проверь позицию на бирже: %v", sig.InstID, openErr)
	case saveErr != nil:
		sess.Notifier.SendF(ctx, sess.User.TelegramID,
			"⚠️ [%s] Вход принят, но не удалось записать сделку. Проверь позицию на бирже.", sig.InstID)
	default:
		sess.Notifier.Send(ctx, sess.User.TelegramID, formatOpenPositionMessage(sig, res, params))
	}
}

func entryFillFees(fills []models.TradeFill) float64 {
	var total float64
	for _, fill := range fills {
		total += fill.Fee
	}
	return total
}

func actualRiskUSDT(params *models.TradeParams) float64 {
	if params == nil || params.SizeMeta == nil || params.Size <= 0 || params.SizeMeta.RawRiskSz <= 0 {
		return 0
	}
	// RawRiskSz is the contract size corresponding to the configured account
	// risk for both linear and inverse instruments. Scaling it to the actual
	// filled size preserves the correct risk unit without duplicating contract
	// PnL formulas here.
	return params.SizeMeta.RiskUSDT * params.Size / params.SizeMeta.RawRiskSz
}

func entrySlippageBps(signalPrice, fillPrice float64, posSide string) float64 {
	if signalPrice <= 0 || fillPrice <= 0 {
		return 0
	}
	if posSide == "short" {
		return (signalPrice - fillPrice) / signalPrice * 10_000
	}
	return (fillPrice - signalPrice) / signalPrice * 10_000
}

func tradeFillRecords(trade models.TradeRecord, fills []models.TradeFill, role models.TradeFillRole) []models.TradeFillRecord {
	out := make([]models.TradeFillRecord, 0, len(fills))
	for _, fill := range fills {
		out = append(out, models.TradeFillRecord{
			TradeGUID:   trade.GUID,
			TradeID:     fill.TradeID,
			OrderID:     fill.OrderID,
			AlgoID:      fill.AlgoID,
			InstID:      fill.InstID,
			PosSide:     fill.PosSide,
			Side:        fill.Side,
			Role:        role,
			FillPrice:   fill.FillPx,
			FillSize:    fill.FillSz,
			Fee:         fill.Fee,
			RealizedPnL: fill.RealizedPnL,
			FilledAt:    fill.FillTime,
		})
	}
	return out
}

func tradeConfigSnapshot(sess *sessions.UserSession, strategyService *strategy.Service) models.TradeConfigSnapshot {
	settings := sess.SettingsSnapshot()
	tuning, _, _ := strategyService.CurrentTuning()
	trailing := settings.TrailingConfig
	return models.TradeConfigSnapshot{
		RiskPct:              sess.EffectiveRiskPct(settings.TradingSettings.RiskPct),
		Leverage:             settings.TradingSettings.Leverage,
		MinConfirmScore:      tuning.V3MinConfirmScore,
		RetestTolerancePct:   tuning.V3RetestTolerancePct,
		ImpulseBodyMinPct:    tuning.V3ImpulseBodyMinPct,
		ImpulseBodyMaxPct:    sess.Config.Strategy.V3.ImpulseBodyMaxPct,
		VolumeMinRatio:       tuning.V3VolumeMinRatio,
		AllowShorts:          sess.Config.Strategy.V3.AllowShorts,
		MaxOpenPositions:     sess.Config.Strategy.V3.MaxOpenPositions,
		BETriggerR:           trailing.BETriggerR,
		BEOffsetR:            trailing.BEOffsetR,
		LockTriggerR:         trailing.LockTriggerR,
		LockOffsetR:          trailing.LockOffsetR,
		PartialEnabled:       trailing.PartialEnabled,
		PartialTriggerR:      trailing.PartialTriggerR,
		PartialCloseFrac:     trailing.PartialCloseFrac,
		EarlyTimeStopBars:    trailing.EarlyTimeStopBars,
		EarlyTimeStopMinMFER: trailing.EarlyTimeStopMinMFER,
		TimeStopBars:         trailing.TimeStopBars,
		TimeStopMinCurrentR:  trailing.TimeStopMinCurrentR,
		StaleAfterBars:       trailing.StaleAfterBars,
	}
}

// AutoTuneNow запускает тюн немедленно и возвращает результат для UI.
func (r *Service) AutoTuneNow(ctx context.Context) (models.TuneDecision, models.RuntimeTuning, time.Time, time.Time, bool, models.TuneMode) {
	mode := r.strategy.TuneMode() // или eng.TuneMode()
	var dec models.TuneDecision
	if r.config.Strategy.Name == "donchian_v3_smart" {
		if mode == models.TuneOff {
			dec.Why = models.TuneWhyOff
		} else if !r.strategy.IsWarmupDone() {
			dec.Why = models.TuneWhyWarmup
		} else {
			dec = r.strategy.AutoTuneV3Now(mode)
		}
	} else {
		dec = r.strategy.AutoTuneNow()
	}
	cur, lastSignalAt, lastTuneAt := r.strategy.CurrentTuning()
	warmupDone := r.strategy.IsWarmupDone()

	return dec, cur, lastSignalAt, lastTuneAt, warmupDone, mode
}

func (r *Service) ToggleTuneMode(ctx context.Context) models.TuneMode {
	// если режим хранится в стратегии — просто toggle там
	newMode := r.strategy.ToggleTuneMode()

	return newMode
}
func (r *Service) TuneMode(ctx context.Context) models.TuneMode {
	// если режим хранится в стратегии — просто toggle там
	newMode := r.strategy.TuneMode()

	return newMode
}

func (r *Service) StrategyRejects(reset bool) models.RejectSnapshot {
	return r.strategy.RejectSnapshot(reset)
}
func (r *Service) StrategyTuning() (models.RuntimeTuning, time.Time, time.Time) {
	return r.strategy.CurrentTuning()
}
func (r *Service) ListRecentTrades(ctx context.Context, userID int64, limit int) ([]models.TradeRecord, error) {
	return r.Repository.ListRecentTrades(ctx, userID, int32(limit))
}
func (r *Service) ListTradeFills(ctx context.Context, userID int64, guid uuid.UUID) ([]models.TradeFillRecord, error) {
	trade, err := r.Repository.GetByGUID(ctx, guid)
	if err != nil {
		return nil, err
	}
	if trade == nil || trade.UserID != userID {
		return nil, fmt.Errorf("trade not found")
	}
	return r.Repository.ListTradeFills(ctx, guid)
}
func (r *Service) ListOpenTrades(ctx context.Context, userID int64) ([]models.TradeRecord, error) {
	return r.Repository.ListOpenTrades(ctx, userID)
}

func (r *Service) GetUserStatus(ctx context.Context, userID int64) (models.UserStatus, error) {
	openTrades, err := r.Repository.ListOpenTrades(ctx, userID)
	if err != nil {
		return models.UserStatus{}, err
	}

	status := models.UserStatus{
		BotRunning: false,
		Account:    models.AccountSnapshot{},
		OpenTrades: openTrades,
	}

	r.mu.RLock()
	sess, ok := r.users[userID]
	if r.lastSignal != nil {
		signal := *r.lastSignal
		status.LastSignal = &signal
	}
	r.mu.RUnlock()

	if ok && sess != nil {
		status.BotRunning = true
		status.Account = sess.AccountSnapshot()
		exchangePositions := sess.UntrackedPositionSnapshot(openTrades, time.Now())
		status.ExchangePositions = &exchangePositions
	}

	return status, nil
}
func (r *Service) GetTradeStats(ctx context.Context, userID int64) (models.TradeStats, error) {
	return r.Repository.GetTradeStats(ctx, userID)
}
