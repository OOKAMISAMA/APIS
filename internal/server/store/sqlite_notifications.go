package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type sqliteNotificationRepo struct {
	store *SQLiteStore
}

var _ NotificationRepository = (*sqliteNotificationRepo)(nil)

const notificationChannelSelectColumns = `
	id, name, channel_type, target_encrypted, target_masked,
	secret_encrypted, has_secret, extra_config_json, events_json,
	allowed_private_cidrs, debounce_sec, enabled,
	last_delivery_status, last_delivery_at, last_delivery_error,
	created_at, updated_at`

const notificationDeliverySelectColumns = `
	id, channel_id, channel_name, event_type, entity_id,
	status, attempts, http_status, error_message, duration_ms, created_at`

func scanNotificationChannel(scanner rowScanner) (*NotificationChannel, error) {
	var (
		ch             NotificationChannel
		channelType    string
		hasSecret      int
		enabled        int
		lastDeliveryAt sql.NullInt64
		createdAt      int64
		updatedAt      int64
	)
	if err := scanner.Scan(
		&ch.ID,
		&ch.Name,
		&channelType,
		&ch.TargetEncrypted,
		&ch.TargetMasked,
		&ch.SecretEncrypted,
		&hasSecret,
		&ch.ExtraConfigJSON,
		&ch.EventsJSON,
		&ch.AllowedPrivateCIDRs,
		&ch.DebounceSec,
		&enabled,
		&ch.LastDeliveryStatus,
		&lastDeliveryAt,
		&ch.LastDeliveryError,
		&createdAt,
		&updatedAt,
	); err != nil {
		return nil, err
	}
	ch.ChannelType = NotificationChannelType(channelType)
	ch.HasSecret = hasSecret != 0
	ch.Enabled = enabled != 0
	ch.LastDeliveryAt = nullableTimeFromSQL(lastDeliveryAt)
	ch.CreatedAt = time.UnixMilli(createdAt).UTC()
	ch.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &ch, nil
}

func scanNotificationDelivery(scanner rowScanner) (*NotificationDelivery, error) {
	var (
		d         NotificationDelivery
		status    string
		createdAt int64
	)
	if err := scanner.Scan(
		&d.ID,
		&d.ChannelID,
		&d.ChannelName,
		&d.EventType,
		&d.EntityID,
		&status,
		&d.Attempts,
		&d.HTTPStatus,
		&d.ErrorMessage,
		&d.DurationMS,
		&createdAt,
	); err != nil {
		return nil, err
	}
	d.Status = NotificationDeliveryStatus(status)
	d.CreatedAt = time.UnixMilli(createdAt).UTC()
	return &d, nil
}

func normalizeJSONObjectString(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}", true
	}
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return "", false
	}
	return trimmed, true
}

func (r *sqliteNotificationRepo) CreateChannel(ctx context.Context, ch *NotificationChannel) error {
	if ch == nil ||
		strings.TrimSpace(ch.ID) == "" ||
		strings.TrimSpace(ch.Name) == "" ||
		!ch.ChannelType.IsValid() ||
		strings.TrimSpace(ch.TargetEncrypted) == "" ||
		ch.DebounceSec < 0 {
		return fmt.Errorf("create notification channel: %w", ErrInvalidInput)
	}
	extraJSON, ok := normalizeJSONObjectString(ch.ExtraConfigJSON)
	if !ok {
		return fmt.Errorf("create notification channel: invalid extra_config_json: %w", ErrInvalidInput)
	}
	eventsJSON, ok := normalizeJSONArrayString(ch.EventsJSON, "[]")
	if !ok {
		return fmt.Errorf("create notification channel: invalid events_json: %w", ErrInvalidInput)
	}

	nowMS := timeOrNowMillis(ch.CreatedAt)
	updatedMS := nowMS
	if !ch.UpdatedAt.IsZero() {
		updatedMS = ch.UpdatedAt.UTC().UnixMilli()
	}
	hasSecret := ch.HasSecret || strings.TrimSpace(ch.SecretEncrypted) != ""

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO notification_channels (
			id, name, channel_type, target_encrypted, target_masked,
			secret_encrypted, has_secret, extra_config_json, events_json,
			allowed_private_cidrs, debounce_sec, enabled,
			last_delivery_status, last_delivery_at, last_delivery_error,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(ch.ID),
		strings.TrimSpace(ch.Name),
		string(ch.ChannelType),
		ch.TargetEncrypted,
		ch.TargetMasked,
		ch.SecretEncrypted,
		boolToSQL(hasSecret),
		extraJSON,
		eventsJSON,
		strings.TrimSpace(ch.AllowedPrivateCIDRs),
		ch.DebounceSec,
		boolToSQL(ch.Enabled),
		ch.LastDeliveryStatus,
		nullableTimeToSQL(ch.LastDeliveryAt),
		ch.LastDeliveryError,
		nowMS,
		updatedMS,
	)
	if err != nil {
		return mapSQLiteErr("create notification channel", err)
	}
	return nil
}

func (r *sqliteNotificationRepo) GetChannelByID(ctx context.Context, id string) (*NotificationChannel, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("get notification channel: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+notificationChannelSelectColumns+` FROM notification_channels WHERE id = ?`,
		id,
	)
	ch, err := scanNotificationChannel(row)
	if err != nil {
		return nil, mapSQLiteErr("get notification channel", err)
	}
	return ch, nil
}

func (r *sqliteNotificationRepo) ListChannels(ctx context.Context) ([]*NotificationChannel, error) {
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+notificationChannelSelectColumns+`
		 FROM notification_channels
		 ORDER BY created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list notification channels: %w", err)
	}
	defer rows.Close()

	result := make([]*NotificationChannel, 0)
	for rows.Next() {
		ch, scanErr := scanNotificationChannel(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan notification channel: %w", scanErr)
		}
		result = append(result, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notification channels: %w", err)
	}
	return result, nil
}

func (r *sqliteNotificationRepo) ListEnabledChannelsByEvent(ctx context.Context, eventType string) ([]*NotificationChannel, error) {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return []*NotificationChannel{}, nil
	}
	rows, err := r.store.db.QueryContext(
		ctx,
		`SELECT `+notificationChannelSelectColumns+`
		 FROM notification_channels
		 WHERE enabled = 1
		   AND EXISTS (SELECT 1 FROM json_each(notification_channels.events_json) WHERE json_each.value = ?)
		 ORDER BY created_at ASC, id ASC`,
		eventType,
	)
	if err != nil {
		return nil, fmt.Errorf("list enabled notification channels by event: %w", err)
	}
	defer rows.Close()

	result := make([]*NotificationChannel, 0)
	for rows.Next() {
		ch, scanErr := scanNotificationChannel(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan enabled notification channel: %w", scanErr)
		}
		result = append(result, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate enabled notification channels: %w", err)
	}
	return result, nil
}

func (r *sqliteNotificationRepo) UpdateChannel(ctx context.Context, ch *NotificationChannel) error {
	if ch == nil ||
		strings.TrimSpace(ch.ID) == "" ||
		strings.TrimSpace(ch.Name) == "" ||
		!ch.ChannelType.IsValid() ||
		strings.TrimSpace(ch.TargetEncrypted) == "" ||
		ch.DebounceSec < 0 {
		return fmt.Errorf("update notification channel: %w", ErrInvalidInput)
	}
	extraJSON, ok := normalizeJSONObjectString(ch.ExtraConfigJSON)
	if !ok {
		return fmt.Errorf("update notification channel: invalid extra_config_json: %w", ErrInvalidInput)
	}
	eventsJSON, ok := normalizeJSONArrayString(ch.EventsJSON, "[]")
	if !ok {
		return fmt.Errorf("update notification channel: invalid events_json: %w", ErrInvalidInput)
	}
	hasSecret := ch.HasSecret || strings.TrimSpace(ch.SecretEncrypted) != ""

	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE notification_channels
		 SET name = ?,
		     channel_type = ?,
		     target_encrypted = ?,
		     target_masked = ?,
		     secret_encrypted = ?,
		     has_secret = ?,
		     extra_config_json = ?,
		     events_json = ?,
		     allowed_private_cidrs = ?,
		     debounce_sec = ?,
		     enabled = ?,
		     updated_at = ?
		 WHERE id = ?`,
		strings.TrimSpace(ch.Name),
		string(ch.ChannelType),
		ch.TargetEncrypted,
		ch.TargetMasked,
		ch.SecretEncrypted,
		boolToSQL(hasSecret),
		extraJSON,
		eventsJSON,
		strings.TrimSpace(ch.AllowedPrivateCIDRs),
		ch.DebounceSec,
		boolToSQL(ch.Enabled),
		timeOrNowMillis(ch.UpdatedAt),
		strings.TrimSpace(ch.ID),
	)
	if err != nil {
		return mapSQLiteErr("update notification channel", err)
	}
	return ensureRowsAffected(res, "update notification channel")
}

func (r *sqliteNotificationRepo) SetChannelEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("set notification channel enabled: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE notification_channels SET enabled = ?, updated_at = ? WHERE id = ?`,
		boolToSQL(enabled),
		timeOrNowMillis(updatedAt),
		id,
	)
	if err != nil {
		return mapSQLiteErr("set notification channel enabled", err)
	}
	return ensureRowsAffected(res, "set notification channel enabled")
}

func (r *sqliteNotificationRepo) UpdateChannelDeliveryStatus(
	ctx context.Context,
	id string,
	status NotificationDeliveryStatus,
	deliveredAt time.Time,
	errMsg string,
) error {
	id = strings.TrimSpace(id)
	if id == "" || !status.IsValid() {
		return fmt.Errorf("update notification channel delivery status: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(
		ctx,
		`UPDATE notification_channels
		 SET last_delivery_status = ?,
		     last_delivery_at = ?,
		     last_delivery_error = ?
		 WHERE id = ?`,
		string(status),
		timeOrNowMillis(deliveredAt),
		errMsg,
		id,
	)
	if err != nil {
		return mapSQLiteErr("update notification channel delivery status", err)
	}
	return ensureRowsAffected(res, "update notification channel delivery status")
}

func (r *sqliteNotificationRepo) DeleteChannel(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("delete notification channel: %w", ErrInvalidInput)
	}
	res, err := r.store.db.ExecContext(ctx, `DELETE FROM notification_channels WHERE id = ?`, id)
	if err != nil {
		return mapSQLiteErr("delete notification channel", err)
	}
	return ensureRowsAffected(res, "delete notification channel")
}

func (r *sqliteNotificationRepo) CreateDelivery(ctx context.Context, d *NotificationDelivery) error {
	if d == nil ||
		strings.TrimSpace(d.ID) == "" ||
		strings.TrimSpace(d.ChannelID) == "" ||
		strings.TrimSpace(d.EventType) == "" ||
		!d.Status.IsValid() {
		return fmt.Errorf("create notification delivery: %w", ErrInvalidInput)
	}
	attempts := d.Attempts
	if attempts < 0 {
		attempts = 0
	}
	durationMS := d.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}

	_, err := r.store.db.ExecContext(
		ctx,
		`INSERT INTO notification_deliveries (
			id, channel_id, channel_name, event_type, entity_id,
			status, attempts, http_status, error_message, duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(d.ID),
		strings.TrimSpace(d.ChannelID),
		d.ChannelName,
		strings.TrimSpace(d.EventType),
		strings.TrimSpace(d.EntityID),
		string(d.Status),
		attempts,
		d.HTTPStatus,
		d.ErrorMessage,
		durationMS,
		timeOrNowMillis(d.CreatedAt),
	)
	if err != nil {
		return mapSQLiteErr("create notification delivery", err)
	}
	return nil
}

// RecordDeliveryResult atomically inserts a delivery audit record and updates the
// owning channel's last delivery summary when status is success or failed.
func (r *sqliteNotificationRepo) RecordDeliveryResult(ctx context.Context, d *NotificationDelivery) error {
	if d == nil ||
		strings.TrimSpace(d.ID) == "" ||
		strings.TrimSpace(d.ChannelID) == "" ||
		strings.TrimSpace(d.EventType) == "" ||
		!d.Status.IsValid() {
		return fmt.Errorf("record notification delivery: %w", ErrInvalidInput)
	}
	attempts := d.Attempts
	if attempts < 0 {
		attempts = 0
	}
	durationMS := d.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	createdMS := timeOrNowMillis(d.CreatedAt)

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO notification_deliveries (
				id, channel_id, channel_name, event_type, entity_id,
				status, attempts, http_status, error_message, duration_ms, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			strings.TrimSpace(d.ID),
			strings.TrimSpace(d.ChannelID),
			d.ChannelName,
			strings.TrimSpace(d.EventType),
			strings.TrimSpace(d.EntityID),
			string(d.Status),
			attempts,
			d.HTTPStatus,
			d.ErrorMessage,
			durationMS,
			createdMS,
		); err != nil {
			return mapSQLiteErr("insert notification delivery", err)
		}

		if d.Status == NotificationDeliverySuccess || d.Status == NotificationDeliveryFailed {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE notification_channels
				 SET last_delivery_status = ?,
				     last_delivery_at = ?,
				     last_delivery_error = ?
				 WHERE id = ?`,
				string(d.Status),
				createdMS,
				d.ErrorMessage,
				strings.TrimSpace(d.ChannelID),
			); err != nil {
				return mapSQLiteErr("update channel last delivery", err)
			}
		}
		return nil
	})
}

func (r *sqliteNotificationRepo) ListDeliveries(ctx context.Context, filter NotificationDeliveryFilter) ([]*NotificationDelivery, int, error) {
	var (
		clauses []string
		args    []any
	)
	if v := strings.TrimSpace(filter.ChannelID); v != "" {
		clauses = append(clauses, "channel_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.EventType); v != "" {
		clauses = append(clauses, "event_type = ?")
		args = append(args, v)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, string(filter.Status))
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var total int
	if err := r.store.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM notification_deliveries`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count notification deliveries: %w", err)
	}
	if total == 0 {
		return []*NotificationDelivery{}, 0, nil
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	querySQL := `SELECT ` + notificationDeliverySelectColumns + ` FROM notification_deliveries` + whereSQL + ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)

	rows, err := r.store.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list notification deliveries: %w", err)
	}
	defer rows.Close()

	result := make([]*NotificationDelivery, 0, minInt(limit, total))
	for rows.Next() {
		d, scanErr := scanNotificationDelivery(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan notification delivery: %w", scanErr)
		}
		result = append(result, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate notification deliveries: %w", err)
	}
	return result, total, nil
}

// PruneDeliveries removes delivery rows older than olderThan and/or exceeding the
// newest keepMax rows.
func (r *sqliteNotificationRepo) PruneDeliveries(ctx context.Context, olderThan time.Time, keepMax int) (int64, error) {
	if olderThan.IsZero() && keepMax <= 0 {
		return 0, nil
	}

	var totalDeleted int64
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if !olderThan.IsZero() {
			res, err := tx.ExecContext(
				ctx,
				`DELETE FROM notification_deliveries WHERE created_at < ?`,
				olderThan.UTC().UnixMilli(),
			)
			if err != nil {
				return fmt.Errorf("prune aged notification deliveries: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("prune aged notification deliveries rows affected: %w", err)
			}
			totalDeleted += n
		}

		if keepMax > 0 {
			res, err := tx.ExecContext(
				ctx,
				`DELETE FROM notification_deliveries
				 WHERE id IN (
					SELECT id FROM notification_deliveries
					ORDER BY created_at DESC, id DESC
					LIMIT -1 OFFSET ?
				 )`,
				keepMax,
			)
			if err != nil {
				return fmt.Errorf("prune excess notification deliveries: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("prune excess notification deliveries rows affected: %w", err)
			}
			totalDeleted += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return totalDeleted, nil
}
