package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsMissingTableRecognizesPostgresUndefinedTable(t *testing.T) {
	err := &pgconn.PgError{Code: "42P01"}
	if !isMissingTable(err, "installed_plugins") {
		t.Fatalf("isMissingTable(%v, installed_plugins) = false, want true", err)
	}
}

func TestInstalledPluginReadsTolerateMissingTable(t *testing.T) {
	s, err := Open("sqlite://"+t.TempDir()+"/t.db", nil)
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.DB.Exec(`DROP TABLE installed_plugins`); err != nil {
		t.Fatalf("drop installed_plugins: %v", err)
	}

	ctx := context.Background()
	plugins, err := s.ListInstalledPlugins(ctx)
	if err != nil || plugins != nil {
		t.Fatalf("ListInstalledPlugins() = (%#v, %v), want (nil, nil)", plugins, err)
	}
	plugin, err := s.InstalledPlugin(ctx, "missing")
	if plugin != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("InstalledPlugin(missing) = (%#v, %v), want (nil, ErrNotFound)", plugin, err)
	}
	plugin, err = s.InstalledPluginByServiceTokenID(ctx, "missing")
	if plugin != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("InstalledPluginByServiceTokenID(missing) = (%#v, %v), want (nil, ErrNotFound)", plugin, err)
	}
}

func TestInstalledPluginStateReadToleratesMissingTable(t *testing.T) {
	s, err := Open("sqlite://"+t.TempDir()+"/t.db", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.DB.Exec(`DROP TABLE installed_plugin_state`); err != nil {
		t.Fatal(err)
	}
	if state, err := s.InstalledPluginState(context.Background(), "missing"); state != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("InstalledPluginState(missing) = (%#v, %v), want (nil, ErrNotFound)", state, err)
	}
}

func TestInstalledPluginState(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			defer func() { _ = s.Close() }()
			ctx := context.Background()
			now := s.NowMs()
			token := &ServiceToken{
				ID: "st_plugin_state", Name: "plugin-state", TokenHash: "hash-plugin-state",
				ScopesJSON: `["members"]`, CreatedAt: now,
			}
			plugin := &InstalledPlugin{
				ID: "state-plugin", Version: "1", SealedSecret: "sealed", Port: 7310,
				Status: "running", InstalledAt: now, UpdatedAt: now,
			}
			if err := s.CreatePluginInstall(ctx, token, plugin); err != nil {
				t.Fatal(err)
			}
			assertMissing := func() {
				t.Helper()
				if got, err := s.InstalledPluginState(ctx, plugin.ID); got != nil || !errors.Is(err, ErrNotFound) {
					t.Fatalf("state = (%+v, %v), want (nil, ErrNotFound)", got, err)
				}
			}
			assertMissing()
			save := func(state InstalledPluginState, expected int64) {
				t.Helper()
				if err := s.SetInstalledPluginState(ctx, &state, expected); err != nil {
					t.Fatal(err)
				}
			}
			assertConflict := func(state InstalledPluginState, expected int64) {
				t.Helper()
				if err := s.SetInstalledPluginState(ctx, &state, expected); !errors.Is(err, ErrConflict) {
					t.Fatalf("set state with expected generation %d: %v, want ErrConflict", expected, err)
				}
			}
			assertState := func(want InstalledPluginState) {
				t.Helper()
				if got, err := s.InstalledPluginState(ctx, plugin.ID); err != nil || *got != want {
					t.Fatalf("state = (%+v, %v), want %+v", got, err, want)
				}
			}
			first := InstalledPluginState{PluginID: plugin.ID, SealedArchive: "first", Digest: "a", Generation: 1, UpdatedAt: now}
			assertConflict(first, 1)
			assertMissing()
			save(first, 0)
			assertState(first)
			assertConflict(InstalledPluginState{PluginID: plugin.ID, SealedArchive: "re-sealed", Digest: "a", UpdatedAt: now + 1}, 0)
			assertState(first)
			next := InstalledPluginState{PluginID: plugin.ID, SealedArchive: "next", Digest: "b", Generation: 2, UpdatedAt: now + 2}
			save(next, first.Generation)
			assertConflict(first, first.Generation)
			assertState(next)
			back := first
			back.Generation = 3
			save(back, next.Generation)
			assertConflict(next, first.Generation)
			assertState(back)
			if err := s.DeleteInstalledPluginState(ctx, plugin.ID); err != nil {
				t.Fatal(err)
			}
			assertMissing()
			save(next, 0)
			if err := s.DeleteInstalledPlugin(ctx, plugin.ID); err != nil {
				t.Fatal(err)
			}
			assertMissing()
		})
	}
}

func TestInstalledPluginCredentialsAndTokenReuse(t *testing.T) {
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			defer func() { _ = s.Close() }()
			ctx := context.Background()
			now := s.NowMs()
			token := &ServiceToken{
				ID: "st_plugin_" + name, Name: "plugin-autotournament",
				TokenHash: "hash-first-" + name, ScopesJSON: `["members"]`, CreatedAt: now,
			}
			plugin := &InstalledPlugin{
				ID: "autotournament", Version: "0.1.0", SealedSecret: "sealed",
				AssetURL: "https://example.test/plugin.tar.gz", ArchiveSHA256: "archive-digest",
				BinarySHA256: "binary-digest", ManifestJSON: `{"id":"autotournament"}`,
				Port: 7310, Status: "installing", InstalledAt: now, UpdatedAt: now,
			}
			if err := s.CreatePluginInstall(ctx, token, plugin); err != nil {
				t.Fatal(err)
			}
			if plugin.ServiceTokenID != token.ID {
				t.Fatalf("service token id = %q, want %q", plugin.ServiceTokenID, token.ID)
			}
			if err := s.CreatePluginInstall(ctx, &ServiceToken{
				ID: "st_conflict_" + name, Name: token.Name, TokenHash: "hash-conflict-" + name,
				ScopesJSON: `["members"]`, CreatedAt: now,
			}, &InstalledPlugin{ID: "other", Version: "1", SealedSecret: "other", Port: 7000, Status: "installing", InstalledAt: now, UpdatedAt: now}); !errors.Is(err, ErrConflict) {
				t.Fatalf("active token-name conflict = %v, want ErrConflict", err)
			}
			if err := s.RevokeServiceToken(ctx, token.ID); err != nil {
				t.Fatal(err)
			}
			replacement := &ServiceToken{
				ID: "st_replacement_" + name, Name: token.Name,
				TokenHash: "hash-second-" + name, ScopesJSON: `["members","servers"]`, CreatedAt: now + 1,
			}
			plugin.SealedSecret = "sealed-again"
			plugin.UpdatedAt = now + 1
			if err := s.CreatePluginInstall(ctx, replacement, plugin); err != nil {
				t.Fatal(err)
			}
			if replacement.ID != token.ID || plugin.ServiceTokenID != token.ID {
				t.Fatalf("reused token ids = %q/%q, want %q", replacement.ID, plugin.ServiceTokenID, token.ID)
			}
			got, err := s.InstalledPluginByServiceTokenID(ctx, token.ID)
			if err != nil || got.SealedSecret != "sealed-again" || got.AssetURL != plugin.AssetURL ||
				got.ArchiveSHA256 != plugin.ArchiveSHA256 || got.BinarySHA256 != plugin.BinarySHA256 ||
				got.ManifestJSON != plugin.ManifestJSON {
				t.Fatalf("installed plugin = %+v, error = %v", got, err)
			}
			storedToken, err := s.ServiceTokenByID(ctx, token.ID)
			if err != nil || storedToken.TokenHash != replacement.TokenHash || storedToken.RevokedAt != nil {
				t.Fatalf("reused service token = %+v, error = %v", storedToken, err)
			}
			if err := s.SetInstalledPluginAndTokenScopes(ctx, plugin, `["members","servers"]`); err != nil {
				t.Fatal(err)
			}
			storedToken, err = s.ServiceTokenByID(ctx, token.ID)
			if err != nil || !storedToken.Allows("servers") {
				t.Fatalf("updated service token scopes = %+v, error = %v", storedToken, err)
			}
			if err := s.UpdateInstalledPluginStatus(ctx, plugin.ID, "running", ""); err != nil {
				t.Fatal(err)
			}
			got, err = s.InstalledPlugin(ctx, plugin.ID)
			if err != nil || got.Status != "running" {
				t.Fatalf("updated installed plugin = %+v, error = %v", got, err)
			}
			if err := s.DeleteInstalledPlugin(ctx, plugin.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.InstalledPlugin(ctx, plugin.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleted plugin lookup error = %v, want ErrNotFound", err)
			}
		})
	}
}
