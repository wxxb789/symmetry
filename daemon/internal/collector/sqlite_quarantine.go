package collector

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// putQuarantineReceipts persists the receipts of one committed page inside the
// caller's transaction, so a crash between cursor advancement and sink delivery
// can never lose evidence. Re-inserting an identical receipt (same deterministic
// ReceiptID) is a no-op, and delivered rows of the same source are pruned here so
// the table stays bounded by undelivered evidence.
func putQuarantineReceipts(ctx context.Context, tx *sql.Tx, sourceID string, receipts []QuarantineReceipt) error {
	if len(receipts) > 0 {
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		for _, receipt := range receipts {
			raw, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO collector_quarantine_receipts (receipt_id, source_id, receipt_json, created_at)
				 VALUES (?, ?, ?, ?) ON CONFLICT(receipt_id) DO NOTHING`,
				receipt.ReceiptID, sourceID, raw, createdAt); err != nil {
				return classifySQLite(err)
			}
		}
	}
	_, err := tx.ExecContext(ctx,
		"DELETE FROM collector_quarantine_receipts WHERE source_id = ? AND delivered_at IS NOT NULL", sourceID)
	return classifySQLite(err)
}

func (s *SQLiteCursorStore) ListPendingQuarantineReceipts(ctx context.Context) ([]QuarantineReceipt, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT receipt_json FROM collector_quarantine_receipts
		 WHERE delivered_at IS NULL ORDER BY created_at, receipt_id`)
	if err != nil {
		return nil, classifySQLite(err)
	}
	defer rows.Close()
	var receipts []QuarantineReceipt
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, classifySQLite(err)
		}
		var receipt QuarantineReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, classifySQLite(rows.Err())
}

func (s *SQLiteCursorStore) MarkQuarantineReceiptDelivered(ctx context.Context, receiptID, deliveredAt string) error {
	if receiptID == "" {
		return nil
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE collector_quarantine_receipts SET delivered_at = ? WHERE receipt_id = ? AND delivered_at IS NULL",
			deliveredAt, receiptID)
		return classifySQLite(err)
	})
}
