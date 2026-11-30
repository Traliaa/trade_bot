package models

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// EntryIntent is committed before OKX can accept an entry. The ID is also the
// eventual trade GUID, so the same intent cannot create two records.
type EntryIntent struct {
	ID        uuid.UUID `json:"-"`
	UserID    int64     `json:"-"`
	InstID    string    `json:"-"`
	Account   string    `json:"-"`
	CreatedAt time.Time `json:"-"`

	PosSide       string  `json:"pos_side"`
	Strategy      string  `json:"strategy"`
	Timeframe     string  `json:"timeframe"`
	Size          float64 `json:"size"`
	StopLoss      float64 `json:"stop_loss"`
	TakeProfit    float64 `json:"take_profit"`
	SignalPrice   float64 `json:"signal_price"`
	ContractValue float64 `json:"contract_value"`
	Leverage      int64   `json:"leverage"`
}

func (i EntryIntent) ClientID() string {
	return strings.ReplaceAll(i.ID.String(), "-", "")
}
