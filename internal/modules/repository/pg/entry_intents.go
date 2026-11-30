package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"trade_bot/internal/models"

	"github.com/jackc/pgx/v5"
)

var ErrEntryIntentPending = errors.New("предыдущая заявка по инструменту требует сверки с OKX")

func (u *User) ReserveEntry(ctx context.Context, intent models.EntryIntent) error {
	return u.db.RunMaster(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO public.entry_intents (id, user_id, account, inst_id, created_at, plan)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (user_id, account, inst_id) DO NOTHING`,
			intent.ID, intent.UserID, intent.Account, intent.InstID, intent.CreatedAt, intent)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrEntryIntentPending
		}
		// Check after reserving, using a fresh statement snapshot. A concurrent
		// completion can commit its trade while this INSERT waits on the index.
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.trade_history
			WHERE user_id=$1 AND inst_id=$2 AND status='open')`, intent.UserID, intent.InstID).Scan(&open); err != nil {
			return err
		}
		if open {
			return ErrEntryIntentPending
		}
		return nil
	})
}

func (u *User) ListEntryIntents(ctx context.Context, userID int64, account string) (out []models.EntryIntent, err error) {
	err = u.db.RunMaster(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, inst_id, created_at, plan FROM public.entry_intents
			WHERE user_id=$1 AND account=$2 ORDER BY created_at, id`, userID, account)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var intent models.EntryIntent
			var plan []byte
			if err := rows.Scan(&intent.ID, &intent.InstID, &intent.CreatedAt, &plan); err != nil {
				return err
			}
			if err := json.Unmarshal(plan, &intent); err != nil {
				return err
			}
			intent.UserID, intent.Account = userID, account
			out = append(out, intent)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, err
}

func (u *User) DiscardEntryIntent(ctx context.Context, intent models.EntryIntent) error {
	return u.db.RunMaster(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM public.entry_intents WHERE id=$1 AND user_id=$2 AND account=$3`,
			intent.ID, intent.UserID, intent.Account)
		return err
	})
}

// CompleteEntry commits the trade together with its fills and consumes the
// reservation. A failed transaction leaves the reservation available to retry.
func (u *User) CompleteEntry(ctx context.Context, tr models.TradeRecord, fills []models.TradeFillRecord) (bool, error) {
	var recorded bool
	err := u.db.RunMaster(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM public.entry_intents WHERE id=$1 AND user_id=$2 AND inst_id=$3`,
			tr.GUID, tr.UserID, tr.InstID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		var conflict bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.trade_history WHERE user_id=$1
			AND inst_id=$2 AND (status='open' OR payload->>'open_order_id'=$3))`,
			tr.UserID, tr.InstID, tr.Payload.OpenOrderID).Scan(&conflict); err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("trade already recorded for instrument %s or order", tr.InstID)
		}
		if err := u.user.CreateTradeHistory(ctx, tx, tr); err != nil {
			return err
		}
		if err := u.user.UpsertTradeFills(ctx, tx, fills); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	return recorded && err == nil, err
}
