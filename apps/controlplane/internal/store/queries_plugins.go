package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

func isMissingTable(err error, table string) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "no such table: "+table) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

func (s *Store) InstalledPlugin(ctx context.Context, id string) (*InstalledPlugin, error) {
	var plugin InstalledPlugin
	err := s.q().GetContext(ctx, &plugin, s.Rebind(`SELECT * FROM installed_plugins WHERE id=?`), id)
	if errors.Is(err, sql.ErrNoRows) || isMissingTable(err, "installed_plugins") {
		return nil, ErrNotFound
	}
	return &plugin, err
}

func (s *Store) InstalledPluginByServiceTokenID(ctx context.Context, tokenID string) (*InstalledPlugin, error) {
	var plugin InstalledPlugin
	err := s.q().GetContext(ctx, &plugin, s.Rebind(`SELECT * FROM installed_plugins WHERE service_token_id=?`), tokenID)
	if errors.Is(err, sql.ErrNoRows) || isMissingTable(err, "installed_plugins") {
		return nil, ErrNotFound
	}
	return &plugin, err
}

func (s *Store) ListInstalledPlugins(ctx context.Context) ([]InstalledPlugin, error) {
	var plugins []InstalledPlugin
	err := s.q().SelectContext(ctx, &plugins, `SELECT * FROM installed_plugins ORDER BY id`)
	if isMissingTable(err, "installed_plugins") {
		return nil, nil
	}
	return plugins, err
}

func (s *Store) SetInstalledPlugin(ctx context.Context, plugin *InstalledPlugin) error {
	return setInstalledPlugin(ctx, s, s.q(), plugin)
}

func (s *Store) SetInstalledPluginAndTokenScopes(ctx context.Context, plugin *InstalledPlugin, scopesJSON string) error {
	tx, err := s.DB.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, s.Rebind(`UPDATE service_tokens SET scopes=? WHERE id=?`),
		scopesJSON, plugin.ServiceTokenID)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil {
		return err
	} else if rows == 0 {
		return ErrNotFound
	}
	if err := setInstalledPlugin(ctx, s, tx, plugin); err != nil {
		return err
	}
	return tx.Commit()
}

type pluginExecContext interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func setInstalledPlugin(ctx context.Context, s *Store, q pluginExecContext, plugin *InstalledPlugin) error {
	_, err := q.ExecContext(ctx, s.Rebind(`
		INSERT INTO installed_plugins
			(id,version,asset_url,archive_sha256,binary_sha256,manifest_json,sealed_secret,service_token_id,port,status,error,upgrade_error,installed_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			version=excluded.version,
			asset_url=excluded.asset_url,
			archive_sha256=excluded.archive_sha256,
			binary_sha256=excluded.binary_sha256,
			manifest_json=excluded.manifest_json,
			sealed_secret=excluded.sealed_secret,
			service_token_id=excluded.service_token_id,
			port=excluded.port,
			status=excluded.status,
			error=excluded.error,
			upgrade_error=excluded.upgrade_error,
			installed_at=excluded.installed_at,
			updated_at=excluded.updated_at`),
		plugin.ID, plugin.Version, plugin.AssetURL, plugin.ArchiveSHA256, plugin.BinarySHA256, plugin.ManifestJSON,
		plugin.SealedSecret, plugin.ServiceTokenID,
		plugin.Port, plugin.Status, plugin.Error, plugin.UpgradeError, plugin.InstalledAt, plugin.UpdatedAt)
	return err
}

func (s *Store) UpdateInstalledPluginStatus(ctx context.Context, id, status, message string) error {
	_, err := s.q().ExecContext(ctx, s.Rebind(`
		UPDATE installed_plugins SET status=?, error=?, updated_at=? WHERE id=?`),
		status, message, s.NowMs(), id)
	return err
}

func (s *Store) UpdateInstalledPluginUpgradeError(ctx context.Context, id, message string) error {
	_, err := s.q().ExecContext(ctx, s.Rebind(`
		UPDATE installed_plugins SET upgrade_error=?, updated_at=? WHERE id=?`),
		message, s.NowMs(), id)
	return err
}

func (s *Store) DeleteInstalledPlugin(ctx context.Context, id string) error {
	_, err := s.q().ExecContext(ctx, s.Rebind(`DELETE FROM installed_plugins WHERE id=?`), id)
	return err
}

func (s *Store) UninstallPlugin(ctx context.Context, id string) error {
	tx, err := s.DB.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var tokenID string
	err = tx.GetContext(ctx, &tokenID, s.Rebind(`
		DELETE FROM installed_plugins WHERE id=? RETURNING service_token_id`), id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.Rebind(`
		UPDATE service_tokens SET revoked_at=? WHERE id=? AND revoked_at IS NULL`), s.NowMs(), tokenID); err != nil {
		return err
	}
	return tx.Commit()
}

type InstalledPluginState struct {
	PluginID      string `db:"plugin_id"`
	SealedArchive string `db:"sealed_archive"`
	Digest        string `db:"digest"`
	Generation    int64  `db:"generation"`
	UpdatedAt     int64  `db:"updated_at"`
}

func (s *Store) InstalledPluginState(ctx context.Context, id string) (*InstalledPluginState, error) {
	var state InstalledPluginState
	err := s.q().GetContext(ctx, &state, s.Rebind(`
		SELECT * FROM installed_plugin_state WHERE plugin_id=?`), id)
	if errors.Is(err, sql.ErrNoRows) || isMissingTable(err, "installed_plugin_state") {
		return nil, ErrNotFound
	}
	return &state, err
}

func (s *Store) SetInstalledPluginState(ctx context.Context, state *InstalledPluginState, expectedGeneration int64) error {
	var result sql.Result
	var err error
	if expectedGeneration == 0 {
		result, err = s.q().ExecContext(ctx, s.Rebind(`
			INSERT INTO installed_plugin_state (plugin_id, sealed_archive, digest, generation, updated_at)
			VALUES (?, ?, ?, 1, ?) ON CONFLICT (plugin_id) DO NOTHING`),
			state.PluginID, state.SealedArchive, state.Digest, state.UpdatedAt)
	} else {
		result, err = s.q().ExecContext(ctx, s.Rebind(`
			UPDATE installed_plugin_state SET sealed_archive=?, digest=?, generation=generation+1, updated_at=?
			WHERE plugin_id=? AND generation=?`),
			state.SealedArchive, state.Digest, state.UpdatedAt, state.PluginID, expectedGeneration)
	}
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) DeleteInstalledPluginState(ctx context.Context, id string) error {
	_, err := s.q().ExecContext(ctx, s.Rebind(`DELETE FROM installed_plugin_state WHERE plugin_id=?`), id)
	return err
}

func (s *Store) UpdateInstalledPluginStateError(ctx context.Context, id, previous, message string) error {
	_, err := s.q().ExecContext(ctx, s.Rebind(`
		UPDATE installed_plugins SET error=?, updated_at=? WHERE id=? AND error=?`),
		message, s.NowMs(), id, previous)
	return err
}

func (s *Store) ServiceTokenByID(ctx context.Context, id string) (*ServiceToken, error) {
	var token ServiceToken
	err := s.q().GetContext(ctx, &token, s.Rebind(`SELECT * FROM service_tokens WHERE id=?`), id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &token, err
}

func (s *Store) CreatePluginInstall(ctx context.Context, token *ServiceToken, plugin *InstalledPlugin) error {
	tx, err := s.DB.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existing ServiceToken
	err = tx.GetContext(ctx, &existing, s.Rebind(`SELECT * FROM service_tokens WHERE name=?`), token.Name)
	switch {
	case err == nil:
		if existing.RevokedAt == nil {
			return ErrConflict
		}
		token.ID = existing.ID
		_, err = tx.ExecContext(ctx, s.Rebind(`
			UPDATE service_tokens
			SET token_hash=?,scopes=?,group_ids=NULL,created_at=?,last_used_at=NULL,revoked_at=NULL
			WHERE id=?`),
			token.TokenHash, token.ScopesJSON, token.CreatedAt, token.ID)
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, s.Rebind(`
			INSERT INTO service_tokens (id,name,token_hash,scopes,group_ids,created_at)
			VALUES (?,?,?,?,?,?)`),
			token.ID, token.Name, token.TokenHash, token.ScopesJSON, token.GroupIDsJSON, token.CreatedAt)
	default:
		return err
	}
	if err != nil {
		return err
	}

	plugin.ServiceTokenID = token.ID
	_, err = tx.ExecContext(ctx, s.Rebind(`
		INSERT INTO installed_plugins
			(id,version,asset_url,archive_sha256,binary_sha256,manifest_json,sealed_secret,service_token_id,port,status,error,upgrade_error,installed_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			version=excluded.version,
			asset_url=excluded.asset_url,
			archive_sha256=excluded.archive_sha256,
			binary_sha256=excluded.binary_sha256,
			manifest_json=excluded.manifest_json,
			sealed_secret=excluded.sealed_secret,
			service_token_id=excluded.service_token_id,
			port=excluded.port,
			status=excluded.status,
			error=excluded.error,
			upgrade_error=excluded.upgrade_error,
			installed_at=excluded.installed_at,
			updated_at=excluded.updated_at`),
		plugin.ID, plugin.Version, plugin.AssetURL, plugin.ArchiveSHA256, plugin.BinarySHA256, plugin.ManifestJSON,
		plugin.SealedSecret, plugin.ServiceTokenID,
		plugin.Port, plugin.Status, plugin.Error, plugin.UpgradeError, plugin.InstalledAt, plugin.UpdatedAt)
	if err != nil {
		return err
	}
	return tx.Commit()
}
