package logistics

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/db"
)

// Prepaid delivery: payment type ON-ORDER, taken from the wallet the buyer app holds with us.
const (
	paymentOnOrder = "ON-ORDER"
	paymentPaid    = "PAID"
	codeLowBalance = codeConditionsUnmet
)

// walletBalance reports the buyer app's balance, and false if it has no wallet.
func (s *Service) walletBalance(ctx context.Context, bapID string) (float64, bool, error) {
	var balance float64
	err := s.pool.QueryRow(ctx, `SELECT balance::float8 FROM logistics_wallets WHERE bap_id = $1`, bapID).Scan(&balance)
	if db.IsNoRows(err) {
		return 0, false, nil
	}
	return balance, err == nil, err
}

func walletTags(balance float64) []any {
	return []any{map[string]any{"code": "wallet_balance", "list": []any{
		map[string]string{"code": "currency", "value": "INR"},
		map[string]string{"code": "value", "value": inr(balance).Value},
	}}}
}

func prepaid(order map[string]any) bool {
	payment, _ := order["payment"].(map[string]any)
	kind, _ := payment["type"].(string)
	return kind == paymentOnOrder
}

// debit takes an order's price from the buyer's wallet and returns what is left.
func debit(ctx context.Context, tx pgx.Tx, bapID, orderID string, amount float64) (float64, error) {
	var left float64
	err := tx.QueryRow(ctx, `
		UPDATE logistics_wallets SET balance = balance - $2, updated_at = now()
		WHERE bap_id = $1 AND balance >= $2 RETURNING balance::float8`, bapID, amount).Scan(&left)
	if db.IsNoRows(err) {
		return 0, refuse(codeLowBalance, "the wallet balance is too low")
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO logistics_wallet_entries (order_id, kind, bap_id, amount) VALUES ($1, 'debit', $2, $3)`,
		orderID, bapID, amount)
	return left, err
}

// refundUnused gives a prepaid buyer back what a cancelled order will not be charged. It is safe to
// call more than once: an order is refunded only once.
func (s *Service) refundUnused(ctx context.Context, orderID string) {
	_, err := s.pool.Exec(ctx, `
		WITH due AS (
			SELECT e.order_id, e.bap_id, e.amount - (COALESCE(o.cancel_charge, 0) + o.return_charge) AS amount
			FROM logistics_wallet_entries e JOIN logistics_orders o ON o.id = e.order_id
			WHERE e.order_id = $1 AND e.kind = 'debit' AND o.state = 'Cancelled'
		), added AS (
			INSERT INTO logistics_wallet_entries (order_id, kind, bap_id, amount)
			SELECT order_id, 'refund', bap_id, amount FROM due WHERE amount > 0
			ON CONFLICT (order_id, kind) DO NOTHING RETURNING bap_id, amount
		)
		UPDATE logistics_wallets w SET balance = w.balance + added.amount, updated_at = now()
		FROM added WHERE w.bap_id = added.bap_id`, orderID)
	if err != nil {
		slog.Error("refund prepaid order", "order", orderID, "err", err)
	}
}
