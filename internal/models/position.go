package models

import "time"

type V2State struct {
	// LTF
	Highs    []float64
	Lows     []float64
	WLTF     int
	ReadyLTF bool

	// HTF
	EmaFast  emaState
	EmaSlow  emaState
	WHTF     int
	ReadyHTF bool
	Trend    Trend

	// anti-spam
	LastSignalEnd time.Time

	// ожидание входа по ретесту
	Pending       PendingEntry
	CooldownUntil time.Time

	// простые индикаторы силы
	BodyEma float64
	AtrEma  float64

	// NEW: последние свечи для v3
	LTFCandles []CandleTick
	HTFCandles []CandleTick
}

// OpenPosition — приведённый вид позиций под интерфейс бота
// (значения мапятся из формата OKX /api/v5/account/positions).
type OpenPosition struct {
	Symbol        string  // instId
	PositionType  int     // 1 = long, 2 = short
	HoldVol       float64 // pos
	HoldAvgPrice  float64 // avgPx
	CtVal         float64
	Leverage      int     // lever
	Realised      float64 // пока не заполняем (0)
	Contracts     float64
	BaseQty       float64
	Size          float64 // deprecated / same as contracts for now
	EntryPrice    float64
	LastPrice     float64
	AvgPx         float64 `json:"avgPx,string"`
	MarkPx        float64 `json:"markPx,string"`
	Last          float64 `json:"last,string"`
	UnrealizedPnL float64 `json:"upl,string"`
	UnrealizedPct float64 `json:"uplRatio,string"`
	Side          string
	MarginMode    string `json:"-"`
	RawSide       string `json:"-"`
	LastTradeID   string `json:"-"`

	Qty     float64
	Entry   float64
	SL      float64
	TP      float64
	Status  string // OPEN/CLOSED
	Updated time.Time
}

// ExchangePositionView is a read-only position without a trade record.
type ExchangePositionView struct {
	Symbol         string  `json:"symbol"`
	Side           string  `json:"side"`
	MarginMode     string  `json:"margin_mode,omitempty"`
	Size           float64 `json:"size"`
	EntryPrice     float64 `json:"entry_price,omitempty"`
	CurrentPrice   float64 `json:"current_price,omitempty"`
	RecoveryReason string  `json:"recovery_reason,omitempty"`
}

type ExchangePositionSnapshot struct {
	At        *time.Time             `json:"at"`
	Stale     bool                   `json:"stale"`
	Untracked []ExchangePositionView `json:"untracked"`
}

type PositionTrailState struct {
	InstID  string
	PosSide string // "long"/"short"

	Entry    float64
	SL       float64
	TP       float64
	RiskDist float64
	TickSz   float64

	AlgoID   string
	TPAlgoID string
	Size     float64

	MFE float64 // long: max price; short: min price

	MovedToBE    bool
	LockedProfit bool

	OpenedAt time.Time // ✅ когда открыли позицию (для тайм-стопа)

	LastTrailEnd         time.Time
	LastTrailAt          time.Time
	TookPartial          bool
	ProfitRunnerActive   bool
	RunnerPartialPending bool
	RunnerPartialSize    float64

	// 👇 НОВОЕ
	CloseReason    CloseReason
	ClosingAt      *time.Time
	IsStale        bool      `json:"is_stale,omitempty"`
	StaleSince     time.Time `json:"stale_since,omitempty"`
	StaleMarkedAtR float64   `json:"stale_marked_at_r,omitempty"`
}

func (st *PositionTrailState) UpdateMFE(high, low float64) {
	if st.PosSide == "long" {
		if high > st.MFE {
			st.MFE = high
		}
		return
	}
	// short
	if st.MFE == 0 || low < st.MFE {
		st.MFE = low
	}
}

func (st *PositionTrailState) MaybeTrailOnClosedCandle(
	high float64,
	low float64,
	end time.Time,
) (newSL float64, ok bool) {
	// защита: 1 апдейт на свечу
	if !st.LastTrailEnd.IsZero() && st.LastTrailEnd.Equal(end) {
		return 0, false
	}

	// обновляем MFE по закрытой свече
	st.UpdateMFE(high, low)

	R := st.RiskDist
	if R <= 0 {
		return 0, false
	}

	// helpers
	improve := func(candidate float64) bool {
		if st.PosSide == "long" {
			return candidate > st.SL
		}
		return candidate < st.SL
	}

	// 1) BE+ после 1R
	if !st.MovedToBE {
		if st.PosSide == "long" && st.MFE >= st.Entry+1.0*R {
			cand := st.Entry + 0.05*R
			if improve(cand) {
				st.MovedToBE = true
				st.LastTrailEnd = end
				st.LastTrailAt = end
				return cand, true
			}
		}
		if st.PosSide == "short" && st.MFE <= st.Entry-1.0*R {
			cand := st.Entry - 0.05*R
			if improve(cand) {
				st.MovedToBE = true
				st.LastTrailEnd = end
				st.LastTrailAt = end
				return cand, true
			}
		}
	}

	// 2) “почти TP”: 80% пути -> SL в +0.5R
	if !st.LockedProfit && st.TP > 0 {
		var progress float64
		if st.PosSide == "long" {
			denom := (st.TP - st.Entry)
			if denom > 0 {
				progress = (st.MFE - st.Entry) / denom
			}
		} else {
			denom := (st.Entry - st.TP)
			if denom > 0 {
				progress = (st.Entry - st.MFE) / denom
			}
		}

		if progress >= 0.80 {
			var cand float64
			if st.PosSide == "long" {
				cand = st.Entry + 0.5*R
			} else {
				cand = st.Entry - 0.5*R
			}
			if improve(cand) {
				st.LockedProfit = true
				st.LastTrailEnd = end
				st.LastTrailAt = end
				return cand, true
			}
		}
	}

	return 0, false
}
