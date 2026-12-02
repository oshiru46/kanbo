package store

import (
	"context"
	"database/sql"
)

// SettingNotifications turns desktop notifications on ("on", the default) or off ("off").
const SettingNotifications = "notifications"

// ClaimNotification records that the notification identified by key is being sent, and reports whether this
// call is the one that should send it: a key is only ever claimed once, which is what keeps a reminder from
// repeating every minute and across restarts.
func (s *Store) ClaimNotification(ctx context.Context, key, taskID, text string) (claimed bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		now := nowMS()
		res, err := tx.ExecContext(ctx, `INSERT INTO notifications(key,task_id,at) VALUES(?,?,?) ON CONFLICT(key) DO NOTHING`, key, taskID, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		claimed = true
		return logActivity(ctx, tx, "notified", taskID, "通知："+text, now)
	})
	return claimed, err
}

// ReleaseNotification forgets a claimed notification that could not be delivered, so it is tried again.
func (s *Store) ReleaseNotification(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM notifications WHERE key=?`, key)
	return err
}
