package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// handleReceiveSettingsSync takes the settings and logging targets of another
// node, each one that changed after this node's copy.
func (s *Server) handleReceiveSettingsSync(w http.ResponseWriter, r *http.Request) {
	if _, ok := r.Context().Value("cluster_node_id").(string); !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var payload cluster.SettingsSyncPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	applied := s.applySettings(ctx, payload.Settings)
	if applied > 0 && s.settingsManager != nil {
		s.settingsManager.Forget()
	}
	targets, err := s.applyLoggingTargets(ctx, payload.LoggingTargets)
	if err != nil {
		logrus.WithError(err).Warn("Settings sync batch not stored whole: a change could not be checked")
		http.Error(w, "Failed to check a synced change", http.StatusInternalServerError)
		return
	}
	if (applied > 0 || targets > 0) && s.loggingManager != nil {
		s.loggingManager.Reconfigure()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"settings": applied, "logging_targets": targets})
}

func (s *Server) applySettings(ctx context.Context, settings []cluster.SettingRow) int {
	applied := 0
	for _, st := range settings {
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO system_settings (key, value, type, category, description, editable, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
			WHERE excluded.updated_at > system_settings.updated_at
		`, st.Key, st.Value, st.Type, st.Category, st.Description, boolToInt(st.Editable), st.CreatedAt, st.UpdatedAt)
		if err != nil {
			logrus.WithError(err).WithField("key", st.Key).Warn("Failed to store a synchronized setting")
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			applied++
		}
	}
	return applied
}

func (s *Server) applyLoggingTargets(ctx context.Context, targets []cluster.LoggingTargetRow) (int, error) {
	applied := 0
	for _, t := range targets {
		superseded, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeLoggingTarget, t.ID, t.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if superseded {
			continue
		}
		// A target of the same name under another id, as the migration of the
		// old settings leaves one on each node: every node keeps the later one,
		// or the one of the smaller id when both are as late.
		var otherID string
		var otherUpdatedAt int64
		err = s.db.QueryRowContext(ctx, `SELECT id, updated_at FROM logging_targets WHERE name = ? AND id != ?`,
			t.Name, t.ID).Scan(&otherID, &otherUpdatedAt)
		switch {
		case err == nil:
			if otherUpdatedAt > t.UpdatedAt || (otherUpdatedAt == t.UpdatedAt && otherID < t.ID) {
				continue
			}
			if _, err := s.db.ExecContext(ctx, `DELETE FROM logging_targets WHERE id = ?`, otherID); err != nil {
				logrus.WithError(err).WithField("target", t.Name).Warn("Failed to replace a logging target of the same name")
				continue
			}
		case !errors.Is(err, sql.ErrNoRows):
			logrus.WithError(err).WithField("target", t.Name).Warn("Failed to read the logging targets")
			continue
		}
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO logging_targets (
				id, name, type, enabled, protocol, host, port, tag, format,
				tls_enabled, tls_cert, tls_key, tls_ca, tls_skip_verify,
				filter_level, auth_token, url, batch_size, flush_interval, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name, type = excluded.type, enabled = excluded.enabled,
				protocol = excluded.protocol, host = excluded.host, port = excluded.port,
				tag = excluded.tag, format = excluded.format, tls_enabled = excluded.tls_enabled,
				tls_cert = excluded.tls_cert, tls_key = excluded.tls_key, tls_ca = excluded.tls_ca,
				tls_skip_verify = excluded.tls_skip_verify, filter_level = excluded.filter_level,
				auth_token = excluded.auth_token, url = excluded.url, batch_size = excluded.batch_size,
				flush_interval = excluded.flush_interval, updated_at = excluded.updated_at
			WHERE excluded.updated_at > logging_targets.updated_at
		`, t.ID, t.Name, t.Type, boolToInt(t.Enabled), t.Protocol, t.Host, t.Port, t.Tag, t.Format,
			boolToInt(t.TLSEnabled), t.TLSCert, t.TLSKey, t.TLSCA, boolToInt(t.TLSSkipVerify),
			t.FilterLevel, t.AuthToken, t.URL, t.BatchSize, t.FlushInterval, t.CreatedAt, t.UpdatedAt)
		if err != nil {
			logrus.WithError(err).WithField("target", t.Name).Warn("Failed to store a synchronized logging target")
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			applied++
		}
	}
	return applied, nil
}

// triggerSettingsSync sends the settings and logging targets to the other
// nodes now.
func (s *Server) triggerSettingsSync(ctx context.Context) {
	if s.settingsSyncMgr != nil {
		s.settingsSyncMgr.TriggerSync(ctx)
	}
}
