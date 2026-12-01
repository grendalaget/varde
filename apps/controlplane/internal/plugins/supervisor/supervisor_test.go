package supervisor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grendalaget/varde/apps/controlplane/internal/enroll"
	"github.com/grendalaget/varde/apps/controlplane/internal/plugins"
	"github.com/grendalaget/varde/apps/controlplane/internal/secrets"
	"github.com/grendalaget/varde/apps/controlplane/internal/store"
)

func TestExtractRejectsTraversalAndSymlink(t *testing.T) {
	for _, test := range []struct {
		name string
		hdr  *tar.Header
		data []byte
	}{
		{name: "traversal", hdr: &tar.Header{Name: "../outside", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, data: []byte("x")},
		{name: "symlink", hdr: &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "target"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive := writeTestArchive(t, []archiveEntry{{header: test.hdr, data: test.data}})
			path := filepath.Join(t.TempDir(), "plugin.tar.gz")
			if err := os.WriteFile(path, archive, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := extractTarGz(path, t.TempDir()); err == nil {
				t.Fatal("extractTarGz succeeded for unsafe archive")
			}
		})
	}
}

func TestDownloadRejectsSHA256Mismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not the pinned asset"))
	}))
	defer server.Close()
	supervisor := &Supervisor{opts: Options{DataDir: t.TempDir(), HTTPClient: server.Client()}}
	_, _, err := supervisor.downloadAndExtract(context.Background(), plugins.CatalogEntry{
		ID: "test-plugin", Version: "1.0.0",
	}, plugins.Asset{URL: server.URL, SHA256: "1" + strings.Repeat("0", 63)}, filepath.Join(t.TempDir(), "plugins", "test-plugin", "1.0.0"))
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("download error = %v, want SHA-256 mismatch", err)
	}
}

func TestPluginStateReplicatesAcrossLeaders(t *testing.T) {
	ctx := context.Background()
	const id = "test-plugin"
	manifest := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.0.0","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin"}`)
	archive := releaseArchive(t, buildTestPlugin(t), manifest)
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer assetServer.Close()
	catalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: id, Name: "Test plugin", Description: "Replicated state test", Version: "1.0.0",
		Scopes: []string{"members"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
			URL: assetServer.URL, SHA256: pluginStateDigest(archive),
		}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open("sqlite://"+filepath.Join(t.TempDir(), "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := bytes.Repeat([]byte("r"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	newSupervisor := func(leader *mutableTestLeader) *Supervisor {
		t.Helper()
		s, err := New(Options{
			DataDir: t.TempDir(), Store: db, Registry: mustEmptyRegistry(t), Catalog: catalog,
			Secrets: manager, HTTPClient: assetServer.Client(), Leader: leader,
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	waitFor := func(message string, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(message)
	}
	readState := func() store.InstalledPluginState {
		t.Helper()
		state, err := db.InstalledPluginState(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return *state
	}

	firstLeader, secondLeader := &mutableTestLeader{}, &mutableTestLeader{}
	firstLeader.value.Store(true)
	first, second := newSupervisor(firstLeader), newSupervisor(secondLeader)
	defer first.stopAll()
	defer second.stopAll()
	installed, err := first.Install(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	firstState := filepath.Join(first.pluginDir(id), "state", "groups")
	if err := os.Mkdir(firstState, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"group":"settings from first leader"}`)
	temp, groups := filepath.Join(firstState, "pending"), filepath.Join(firstState, "groups.json")
	if err := os.WriteFile(temp, data, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temp, groups); err != nil {
		t.Fatal(err)
	}
	first.reconcile(ctx)
	waitFor("reconcile did not persist plugin state", func() bool {
		_, err := db.InstalledPluginState(ctx, id)
		return err == nil
	})
	snapshot := readState()
	newTime := time.Now().Add(time.Hour)
	if err := os.Chtimes(groups, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	first.stopAll()
	if got := readState(); got != snapshot {
		t.Fatal("unchanged snapshot was rewritten after a modification time change")
	}
	if marker, err := os.ReadFile(filepath.Join(first.pluginDir(id), "state.synced")); err != nil || string(marker) != strconv.FormatInt(snapshot.Generation, 10) {
		t.Fatalf("saved state marker = %q, error = %v, want %d", marker, err, snapshot.Generation)
	}
	firstLeader.value.Store(false)

	secondState := filepath.Join(second.pluginDir(id), "state")
	if err := os.MkdirAll(secondState, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(secondState, "stale")
	if err := os.WriteFile(stale, []byte("local-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	second.reconcile(ctx)
	if _, err := os.Stat(stale); err != nil || readState() != snapshot {
		t.Fatalf("replica touched plugin state: stale file stat error = %v", err)
	}
	secondLeader.value.Store(true)
	second.reconcile(ctx)
	if err := second.startInstalled(installed, true); err != nil {
		t.Fatal(err)
	}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/list", installed.Port)
	if body := getTestURL(t, listURL); !strings.Contains(body, `"title":"start 2"`) {
		t.Fatalf("promoted plugin did not see the snapshot on startup: %s", body)
	}
	restored := filepath.Join(secondState, "groups", "groups.json")
	if got, err := os.ReadFile(restored); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("restored state = %s, error = %v, want %s", got, err, data)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale state survived restore: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(restored)
		if err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("restored file mode: %v, error = %v", info, err)
		}
	}

	large := filepath.Join(secondState, "large")
	if err := os.WriteFile(large, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, maxPluginStateBytes); err != nil {
		t.Fatal(err)
	}
	second.reconcile(ctx)
	waitFor("oversized snapshot did not set the plugin's error message", func() bool {
		row, err := db.InstalledPlugin(ctx, id)
		return err == nil && row.Status == runningStatus && row.Error == errPluginStateTooLarge.Error()
	})
	if readState() != snapshot {
		t.Fatal("oversized state overwrote the previous snapshot")
	}
	_ = getTestURL(t, listURL)
	newer := []byte(`{"group":"newer local settings not yet replicated"}`)
	if err := os.WriteFile(restored, newer, 0o640); err != nil {
		t.Fatal(err)
	}
	second.stopAll()
	if err := second.startInstalled(installed, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(restored); err != nil || !bytes.Equal(got, newer) {
		t.Fatalf("same-machine restart lost newer local state: %q, %v", got, err)
	}
	if err := os.Remove(large); err != nil {
		t.Fatal(err)
	}
	second.stopAll()
	promotedSnapshot := readState()
	if promotedSnapshot.Digest == snapshot.Digest {
		t.Fatal("shutdown did not flush the promoted plugin's changed state")
	}
	if err := os.WriteFile(restored, data, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondState, "starts"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	second.persistPluginState(ctx, id, secondState, &pluginState{
		digest: promotedSnapshot.Digest, generation: promotedSnapshot.Generation,
	})
	repeated := readState()
	if repeated.Digest != snapshot.Digest || repeated.Generation <= promotedSnapshot.Generation {
		t.Fatal("second leader did not save the original bytes as a new generation")
	}
	secondLeader.value.Store(false)
	firstLeader.value.Store(true)
	if err := os.WriteFile(groups, []byte("former leader's changes"), 0o640); err != nil {
		t.Fatal(err)
	}
	oldState := &pluginState{digest: snapshot.Digest, generation: snapshot.Generation}
	first.persistPluginState(ctx, id, filepath.Dir(firstState), oldState)
	if got := readState(); got != repeated || !oldState.needsRestore || oldState.generation != 0 {
		t.Fatal("stale save changed the other leader's snapshot or retained the stale generation")
	}
	if err := first.startInstalled(installed, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(groups); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("former leader did not restore the winning snapshot: %q, %v", got, err)
	}
}

func TestRestorePluginStateRejectsInvalidArchive(t *testing.T) {
	for _, header := range []*tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg},
		{Name: "path/../escape", Typeflag: tar.TypeReg},
		{Name: "/absolute", Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "current"},
	} {
		t.Run(header.Name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			current := filepath.Join(dir, "current")
			if err := os.WriteFile(current, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			archive := writeTestArchive(t, []archiveEntry{
				{header: &tar.Header{Name: "valid", Typeflag: tar.TypeReg}},
				{header: header},
			})
			zr, err := gzip.NewReader(bytes.NewReader(archive))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = zr.Close() }()
			var raw bytes.Buffer
			if _, err := raw.ReadFrom(zr); err != nil {
				t.Fatal(err)
			}
			if err := replacePluginState(dir, archive, pluginStateDigest(raw.Bytes())); err == nil {
				t.Fatal("restored an invalid plugin state archive")
			}
			if got, err := os.ReadFile(current); err != nil || string(got) != "keep" {
				t.Fatalf("failed restore changed existing data: %q, %v", got, err)
			}
		})
	}
}

func TestRestoreEmptyPluginState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stale"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := snapshotPluginState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := replacePluginState(dir, writeTestArchive(t, nil), pluginStateDigest(raw)); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("restored empty state has entries %v, error = %v", entries, err)
	}
}

func TestInstallRestartAndUninstall(t *testing.T) {
	binary := buildTestPlugin(t)
	manifest := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.0.0","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin","pages":[{"id":"home","title":"Home","list":{"endpoint":"/list"}}]}`)
	archive := releaseArchive(t, binary, manifest)
	hash := sha256.Sum256(archive)
	digest := hex.EncodeToString(hash[:])
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer assetServer.Close()
	catalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: "test-plugin", Name: "Test plugin", Description: "Supervisor integration test",
		Version: "1.0.0", Scopes: []string{"members", "servers"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {URL: assetServer.URL, SHA256: digest}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := bytes.Repeat([]byte("k"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	registry, err := plugins.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := New(Options{
		DataDir: root, ControlPlaneURL: "http://127.0.0.1:8080", Store: db,
		Registry: registry, Catalog: catalog, Secrets: manager, HTTPClient: assetServer.Client(),
		HealthTimeout: 5 * time.Second, RestartMin: 500 * time.Millisecond,
		RestartMax: 500 * time.Millisecond, ReconcileInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		supervisor.Run(ctx)
		close(runDone)
	}()
	defer func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(3 * time.Second):
			t.Error("supervisor did not stop")
		}
	}()

	installed, err := supervisor.Install(ctx, "test-plugin")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if installed.Status != runningStatus {
		t.Fatalf("installed status = %q, want %q", installed.Status, runningStatus)
	}
	if len(installed.BinarySHA256) != 64 {
		t.Fatalf("installed binary SHA-256 = %q, want 64 hex characters", installed.BinarySHA256)
	}
	if installed.Version != "1.0.0" || installed.AssetURL != assetServer.URL ||
		installed.ArchiveSHA256 != digest || installed.ManifestJSON != string(manifest) {
		t.Fatalf("installed version pin = version %q, URL %q, archive digest %q, manifest %q",
			installed.Version, installed.AssetURL, installed.ArchiveSHA256, installed.ManifestJSON)
	}
	if _, ok := registry.Get("test-plugin"); !ok {
		t.Fatal("installed plugin was not registered")
	}
	stateDir := filepath.Join(root, "plugins", "test-plugin", "state")
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("state directory mode = %o, want 700", info.Mode().Perm())
	}

	port := installed.Port
	listURL := fmt.Sprintf("http://127.0.0.1:%d/list", port)
	if body := getTestURL(t, listURL); !strings.Contains(body, `"title":"start 1"`) {
		t.Fatalf("plugin list response = %s", body)
	}
	binaryPath := filepath.Join(root, "plugins", "test-plugin", "1.0.0", binaryName("test-plugin"))
	crashURL := fmt.Sprintf("http://127.0.0.1:%d/crash", port)
	if body := getTestURL(t, crashURL); !strings.Contains(body, "restarting") {
		t.Fatalf("plugin crash response = %s", body)
	}
	crashDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(crashDeadline) {
		latest, err := db.InstalledPlugin(ctx, "test-plugin")
		if err == nil && latest.Status == errorStatus {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest, err := db.InstalledPlugin(ctx, "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	if latest.Status != errorStatus {
		t.Fatalf("plugin status after crash = %q, want %q", latest.Status, errorStatus)
	}
	if err := os.WriteFile(binaryPath, []byte("tampered binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if body, err := tryGetTestURL(listURL); err == nil && strings.Contains(body, `"title":"start 2"`) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if body := getTestURL(t, listURL); !strings.Contains(body, `"title":"start 2"`) {
		t.Fatalf("plugin did not restart after crash, last list response = %s", body)
	}
	latest, err = db.InstalledPlugin(ctx, "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	if latest.BinarySHA256 != installed.BinarySHA256 {
		t.Fatalf("repaired binary SHA-256 = %q, want %q", latest.BinarySHA256, installed.BinarySHA256)
	}

	if _, err := db.DB.Exec(`
		CREATE TRIGGER fail_plugin_delete BEFORE DELETE ON installed_plugins
		BEGIN SELECT RAISE(ABORT, 'test plugin delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Uninstall(ctx, "test-plugin"); err == nil || !strings.Contains(err.Error(), "test plugin delete failure") {
		t.Fatalf("uninstall error = %v, want injected delete failure", err)
	}
	if token, err := db.ServiceTokenByID(ctx, installed.ServiceTokenID); err != nil || token.RevokedAt != nil {
		t.Fatalf("failed uninstall revoked the installed plugin's token: %+v, %v", token, err)
	}
	if _, err := db.DB.Exec(`DROP TRIGGER fail_plugin_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`
		CREATE TRIGGER fail_plugin_revoke BEFORE UPDATE OF revoked_at ON service_tokens
		BEGIN SELECT RAISE(ABORT, 'test plugin revoke failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Uninstall(ctx, "test-plugin"); err == nil || !strings.Contains(err.Error(), "test plugin revoke failure") {
		t.Fatalf("uninstall error = %v, want injected revoke failure", err)
	}
	if _, err := db.InstalledPlugin(ctx, "test-plugin"); err != nil {
		t.Fatalf("failed token revocation did not roll back plugin deletion: %v", err)
	}
	if _, err := db.InstalledPluginState(ctx, "test-plugin"); err != nil {
		t.Fatalf("failed token revocation did not roll back snapshot deletion: %v", err)
	}
	if _, err := db.DB.Exec(`DROP TRIGGER fail_plugin_revoke`); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Uninstall(ctx, "test-plugin"); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	token, err := db.ServiceTokenByID(ctx, installed.ServiceTokenID)
	if err != nil {
		t.Fatal(err)
	}
	if token.RevokedAt == nil {
		t.Fatal("uninstall did not revoke the service token")
	}
	if _, ok := registry.Get("test-plugin"); ok {
		t.Fatal("uninstall left the plugin registered")
	}
	if _, err := db.InstalledPlugin(ctx, "test-plugin"); err == nil {
		t.Fatal("uninstall left the installed-plugin row")
	}
	if _, err := db.InstalledPluginState(ctx, "test-plugin"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("plugin snapshot still present after uninstall: %v", err)
	}
	if _, err := os.Stat(stateDir); err != nil {
		t.Fatalf("uninstall removed persistent state: %v", err)
	}
}

func TestInstallRestartsExistingErroredPlugin(t *testing.T) {
	binary := buildTestPlugin(t)
	manifest := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.0.0","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin"}`)
	archive := releaseArchive(t, binary, manifest)
	hash := sha256.Sum256(archive)
	digest := hex.EncodeToString(hash[:])
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer assetServer.Close()
	catalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: "test-plugin", Name: "Test plugin", Description: "Supervisor retry test",
		Version: "1.0.0", Scopes: []string{"members"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
			URL: assetServer.URL, SHA256: digest,
		}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := bytes.Repeat([]byte("r"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	registry := mustEmptyRegistry(t)
	supervisor, err := New(Options{
		DataDir: root, ControlPlaneURL: "http://127.0.0.1:8080", Store: db,
		Registry: registry, Catalog: catalog, Secrets: manager, HTTPClient: assetServer.Client(),
		HealthTimeout: 5 * time.Second, RestartMin: 30 * time.Second, RestartMax: 60 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.stopAll()

	ctx := context.Background()
	installed, err := supervisor.Install(ctx, "test-plugin")
	if err != nil {
		t.Fatalf("Install initial plugin: %v", err)
	}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/list", installed.Port)
	if _, err := supervisor.Install(ctx, installed.ID); err != nil {
		t.Fatalf("Install healthy plugin: %v", err)
	}
	if body := getTestURL(t, listURL); !strings.Contains(body, `"title":"start 1"`) {
		t.Fatalf("plugin list after healthy Install = %s, want start 1", body)
	}
	crashURL := fmt.Sprintf("http://127.0.0.1:%d/crash", installed.Port)
	if body := getTestURL(t, crashURL); !strings.Contains(body, "restarting") {
		t.Fatalf("plugin crash response = %s, want restarting", body)
	}
	deadline := time.Now().Add(5 * time.Second)
	var latest *store.InstalledPlugin
	var unhealthy bool
	for time.Now().Before(deadline) {
		latest, err = db.InstalledPlugin(ctx, installed.ID)
		if err != nil {
			t.Fatal(err)
		}
		supervisor.mu.Lock()
		process := supervisor.running[installed.ID]
		unhealthy = process != nil && !process.healthy.Load()
		supervisor.mu.Unlock()
		if latest.Status == errorStatus && unhealthy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if latest == nil {
		t.Fatal("installed plugin row is missing after crash")
	}
	if latest.Status != errorStatus || !unhealthy {
		t.Fatalf("plugin after crash = status %q, unhealthy %t, want error and unhealthy during backoff",
			latest.Status, unhealthy)
	}

	retryStarted := time.Now()
	retried, err := supervisor.Install(ctx, installed.ID)
	retryDuration := time.Since(retryStarted)
	if err != nil {
		t.Fatalf("Install existing errored plugin after %s: %v", retryDuration, err)
	}
	if retryDuration >= 3*time.Second {
		t.Fatalf("Install existing errored plugin took %s, want under 3s", retryDuration)
	}
	if retried.Status != runningStatus {
		t.Fatalf("Install existing errored plugin status = %q, want %q", retried.Status, runningStatus)
	}
	if body := getTestURL(t, listURL); !strings.Contains(body, `"title":"start 2"`) {
		t.Fatalf("plugin list after Install retry = %s, want start 2", body)
	}
}

func TestExplicitPluginUpdateKeepsOldProcessUntilCandidateIsHealthy(t *testing.T) {
	binary := buildTestPlugin(t)
	manifestV1 := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.0","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin"}`)
	manifestV2 := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.1","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin"}`)
	archiveV1 := releaseArchive(t, binary, manifestV1)
	archiveV2 := releaseArchive(t, binary, manifestV2)
	invalidBinary := filepath.Join(t.TempDir(), binaryName("test-plugin"))
	if err := os.WriteFile(invalidBinary, []byte("not an executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	archiveV2Invalid := releaseArchive(t, invalidBinary, manifestV2)
	archives := map[string][]byte{
		"/v1":         archiveV1,
		"/v2":         archiveV2,
		"/v2-invalid": archiveV2Invalid,
	}
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		archive, ok := archives[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer assetServer.Close()
	catalogFor := func(version, path string, archive []byte) *plugins.Catalog {
		hash := sha256.Sum256(archive)
		scopes := []string{"members"}
		if version == "1.1" {
			scopes = append(scopes, "servers")
		}
		catalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
			ID: "test-plugin", Name: "Test plugin", Description: "Supervisor update test",
			Version: version, Scopes: scopes,
			Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
				URL: assetServer.URL + path, SHA256: hex.EncodeToString(hash[:]),
			}},
		}}))
		if err != nil {
			t.Fatal(err)
		}
		return catalog
	}

	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := bytes.Repeat([]byte("u"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	registry := mustEmptyRegistry(t)
	supervisor, err := New(Options{
		DataDir: root, ControlPlaneURL: "http://127.0.0.1:8080", Store: db,
		Registry: registry, Catalog: catalogFor("1.0", "/v1", archiveV1),
		Secrets: manager, HTTPClient: assetServer.Client(), HealthTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.stopAll()
	installed, err := supervisor.Install(context.Background(), "test-plugin")
	if err != nil {
		t.Fatalf("install initial version: %v", err)
	}
	oldHealth := fmt.Sprintf("http://127.0.0.1:%d/healthz", installed.Port)
	if body := getTestURL(t, oldHealth); body != "ok" {
		t.Fatalf("initial plugin health response = %q", body)
	}

	catalogV2 := catalogFor("1.1", "/v2", archiveV2)
	entryV2, ok := catalogV2.Get("test-plugin")
	if !ok {
		t.Fatal("version 1.1 catalog entry is missing")
	}
	upgradeCtx, cancelUpgrade := context.WithCancel(context.Background())
	var candidate *runningCommand
	err = supervisor.updateInstalledWith(upgradeCtx, installed, entryV2, func(started *runningCommand) {
		candidate = started
		cancelUpgrade()
	})
	cancelUpgrade()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled upgrade error = %v, want context canceled", err)
	}
	if candidate == nil {
		t.Fatal("candidate process was not started before cancellation")
	}
	if candidate.cmd.ProcessState == nil {
		t.Fatal("candidate process was not waited after cancellation")
	}
	if candidate.cmd.ProcessState.Success() {
		t.Fatalf("candidate process exited successfully after cancellation: %v", candidate.cmd.ProcessState)
	}
	var candidateAddress string
	for _, environment := range candidate.cmd.Env {
		if strings.HasPrefix(environment, "LISTEN=") {
			candidateAddress = strings.TrimPrefix(environment, "LISTEN=")
			break
		}
	}
	if candidateAddress == "" {
		t.Fatal("candidate process has no LISTEN address")
	}
	connection, err := net.DialTimeout("tcp", candidateAddress, 100*time.Millisecond)
	if err == nil {
		_ = connection.Close()
		t.Fatal("candidate process is still listening after cancellation")
	}
	cancelledRow, err := db.InstalledPlugin(context.Background(), "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	if cancelledRow.Version != "1.0" || cancelledRow.Status != runningStatus {
		t.Fatalf("cancelled upgrade changed installed state to %s/%s", cancelledRow.Version, cancelledRow.Status)
	}
	if plugin, ok := registry.Get("test-plugin"); !ok || plugin.Version != "1.0" {
		t.Fatalf("cancelled upgrade changed registry plugin: %#v, registered=%v", plugin, ok)
	}
	if body := getTestURL(t, oldHealth); body != "ok" {
		t.Fatalf("cancelled upgrade health response = %q", body)
	}

	supervisor.opts.Catalog = catalogFor("1.1", "/v2-invalid", archiveV2Invalid)
	if _, err := supervisor.Update(context.Background(), "test-plugin"); err == nil {
		t.Fatal("update with an invalid candidate succeeded")
	}
	current, err := db.InstalledPlugin(context.Background(), "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	if current.Version != "1.0" || current.Status != runningStatus || current.Error != "" {
		t.Fatalf("failed update changed installed state to %s/%s error %q", current.Version, current.Status, current.Error)
	}
	if !strings.Contains(current.UpgradeError, "start upgraded plugin") {
		t.Fatalf("failed update error = %q, want candidate-start failure", current.UpgradeError)
	}
	if plugin, ok := registry.Get("test-plugin"); !ok || plugin.Version != "1.0" {
		t.Fatalf("failed update changed registry plugin: %#v, registered=%v", plugin, ok)
	}
	if body := getTestURL(t, oldHealth); body != "ok" {
		t.Fatalf("failed update stopped old plugin: %q", body)
	}

	supervisor.opts.Catalog = catalogFor("1.1", "/v2", archiveV2)
	updated, err := supervisor.Update(context.Background(), "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	current = &updated
	if current.Version != "1.1" || current.Port == installed.Port {
		t.Fatalf("successful update row = version %q, port %d; want 1.1 on a new port", current.Version, current.Port)
	}
	if current.UpgradeError != "" {
		t.Fatalf("successful update retained upgrade error %q", current.UpgradeError)
	}
	if plugin, ok := registry.Get("test-plugin"); !ok || plugin.Version != "1.1" {
		t.Fatalf("successful update registry plugin: %#v, registered=%v", plugin, ok)
	}
	if token, err := db.ServiceTokenByID(context.Background(), updated.ServiceTokenID); err != nil || !token.Allows("servers") {
		t.Fatalf("updated service token scopes do not allow servers: token=%+v error=%v", token, err)
	}
	if _, err := os.Stat(filepath.Join(root, "plugins", "test-plugin", "1.0")); !os.IsNotExist(err) {
		t.Fatalf("old version directory remains after update: %v", err)
	}
	newHealth := fmt.Sprintf("http://127.0.0.1:%d/healthz", current.Port)
	if body := getTestURL(t, newHealth); body != "ok" {
		t.Fatalf("updated plugin health response = %q", body)
	}
}

func TestNonLeaderDoesNotSpawnInstalledPlugin(t *testing.T) {
	registry, err := plugins.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := plugins.ParseCatalog([]byte(`[{"id":"test-plugin","name":"Test","description":"Test","version":"1.0.0","scopes":["members"],"assets":{"linux/amd64":{"url":"https://example.com/plugin.tar.gz","sha256":"` + strings.Repeat("0", 64) + `"}}}]`))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open("sqlite://"+filepath.Join(t.TempDir(), "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	supervisor, err := New(Options{
		DataDir: t.TempDir(), Store: db, Registry: registry, Catalog: catalog, Leader: testLeader(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.startInstalled(store.InstalledPlugin{ID: "test-plugin", Port: 7310}, true); err != nil {
		t.Fatal(err)
	}
	if len(supervisor.running) != 0 {
		t.Fatalf("non-leader process count = %d, want zero", len(supervisor.running))
	}
}

func TestNewAndFollowerReconcileWithMissingInstalledPluginsTable(t *testing.T) {
	db, err := store.Open("sqlite://"+filepath.Join(t.TempDir(), "cp.db"), store.RealClock)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.DB.Exec(`DROP TABLE installed_plugins`); err != nil {
		t.Fatalf("drop installed_plugins: %v", err)
	}

	var logs bytes.Buffer
	supervisor, err := New(Options{
		DataDir: t.TempDir(), Store: db, Registry: mustEmptyRegistry(t),
		Leader: testLeader(false), Log: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatalf("New() with missing installed_plugins table: %v", err)
	}
	supervisor.reconcile(context.Background())
	if strings.Contains(logs.String(), "list installed plugins") {
		t.Fatalf("follower reconcile logged an installed plugin read error: %s", logs.String())
	}
}

func TestInstallRejectsStaticServiceTokenCollision(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	registry := mustStaticRegistry(t, "static-plugin", "plugin-managed-plugin")
	catalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: "managed-plugin", Name: "Managed", Description: "test", Version: "1.0.0",
		Scopes: []string{"members"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
			URL: "https://example.com/plugin.tar.gz", SHA256: strings.Repeat("0", 64),
		}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte("x"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	supervisor, err := New(Options{DataDir: root, Store: db, Registry: registry, Catalog: catalog, Secrets: manager})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Install(context.Background(), "managed-plugin"); err == nil ||
		!strings.Contains(err.Error(), "service token name conflicts with static plugin") {
		t.Fatalf("Install error = %v, want static service-token collision", err)
	}
}

func TestNewRejectsStaticManifestServiceTokenCollision(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := db.NowMs()
	rawToken, err := enroll.ServiceToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePluginInstall(context.Background(), &store.ServiceToken{
		ID: "st_managed", Name: "plugin-managed-plugin", TokenHash: enroll.Hash(rawToken),
		ScopesJSON: `["members"]`, CreatedAt: now,
	}, &store.InstalledPlugin{
		ID: "managed-plugin", Version: "1.0.0", SealedSecret: "sealed",
		Port: 7310, Status: installStatus, InstalledAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	registry := mustStaticRegistry(t, "static-plugin", "plugin-managed-plugin")
	catalog, err := plugins.ParseCatalog([]byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{DataDir: root, Store: db, Registry: registry, Catalog: catalog}); err == nil ||
		!strings.Contains(err.Error(), `static plugin "static-plugin" service_token conflicts`) {
		t.Fatalf("New error = %v, want static manifest collision", err)
	}
}

func TestPinnedInstalledVersionReconciliationAcrossLeadershipChanges(t *testing.T) {
	binary := buildTestPlugin(t)
	manifest := []byte(`{"id":"test-plugin","name":"Test plugin","version":"1.0.0","base_url":"http://127.0.0.1:1","secret_env":"UNUSED","service_token":"plugin-test-plugin","pages":[{"id":"home","title":"Home","list":{"endpoint":"/list"}}]}`)
	root := t.TempDir()
	db, err := store.Open("sqlite://"+filepath.Join(root, "cp.db"), store.RealClock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	key := bytes.Repeat([]byte("b"), 32)
	manager, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VARDE_SECRETS_KEY", base64.StdEncoding.EncodeToString(key))
	archiveV1 := releaseArchive(t, binary, manifest)
	archiveV1SHA256 := sha256.Sum256(archiveV1)
	var archiveDownloads atomic.Int32
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		archiveDownloads.Add(1)
		if r.URL.Path != "/v1" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archiveV1)
	}))
	defer assetServer.Close()
	catalogV1, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: "test-plugin", Name: "Test plugin", Description: "Test", Version: "1.0.0",
		Scopes: []string{"members"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
			URL: assetServer.URL + "/v1", SHA256: hex.EncodeToString(archiveV1SHA256[:]),
		}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Join(root, "plugins", "test-plugin", "1.0.0")
	if err := os.MkdirAll(versionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "manifest.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	binaryData, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, binaryName("test-plugin")), binaryData, 0o755); err != nil {
		t.Fatal(err)
	}
	binarySHA256, err := binaryDigest(filepath.Join(versionDir, binaryName("test-plugin")))
	if err != nil {
		t.Fatal(err)
	}
	serviceToken, err := enroll.ServiceToken()
	if err != nil {
		t.Fatal(err)
	}
	tempSupervisor, err := New(Options{
		DataDir: root, Store: db, Registry: mustEmptyRegistry(t), Catalog: catalogV1, Secrets: manager,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := db.NowMs()
	sealed, err := tempSupervisor.sealCredentials("test-plugin", credentials{
		PluginSecret: strings.Repeat("s", 32), ServiceToken: serviceToken, ServiceTokenName: "plugin-test-plugin",
	})
	if err != nil {
		t.Fatal(err)
	}
	row := &store.InstalledPlugin{
		ID: "test-plugin", Version: "1.0.0", AssetURL: assetServer.URL + "/v1",
		ArchiveSHA256: hex.EncodeToString(archiveV1SHA256[:]), BinarySHA256: binarySHA256,
		ManifestJSON: string(manifest),
		SealedSecret: sealed, Port: int64(mustPort(t)),
		Status: installStatus, InstalledAt: now, UpdatedAt: now,
	}
	if err := db.CreatePluginInstall(context.Background(), &store.ServiceToken{
		ID: "st_boot_test", Name: "plugin-test-plugin", TokenHash: enroll.Hash(serviceToken),
		ScopesJSON: `["members"]`, CreatedAt: now,
	}, row); err != nil {
		t.Fatal(err)
	}
	rowBefore, err := db.InstalledPlugin(context.Background(), row.ID)
	if err != nil {
		t.Fatal(err)
	}

	oldBinaryPath := filepath.Join(versionDir, binaryName("test-plugin"))
	if err := os.Remove(oldBinaryPath); err != nil {
		t.Fatal(err)
	}
	leadership := &mutableTestLeader{}
	nonLeaderRegistry := mustEmptyRegistry(t)
	nonLeader, err := New(Options{
		DataDir: root, Store: db, Registry: nonLeaderRegistry, Secrets: manager,
		Leader: leadership, ReconcileInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer nonLeader.stopAll()
	nonLeader.reconcile(context.Background())
	if _, err := os.Stat(filepath.Join(root, "plugins", "test-plugin", "state", "starts")); !os.IsNotExist(err) {
		t.Fatalf("non-leader started plugin, state marker stat error = %v", err)
	}
	if plugin, ok := nonLeaderRegistry.Get("test-plugin"); !ok || plugin.Version != "1.0.0" ||
		len(plugin.Pages) != 1 || plugin.Pages[0].Title != "Home" {
		t.Fatalf("non-leader registry plugin = %#v, registered=%v", plugin, ok)
	}
	if _, err := os.Stat(oldBinaryPath); !os.IsNotExist(err) {
		t.Fatalf("replica unexpectedly has the installed binary: %v", err)
	}
	if got := archiveDownloads.Load(); got != 0 {
		t.Fatalf("replica downloaded an asset %d times, want 0", got)
	}
	rowAfter, err := db.InstalledPlugin(context.Background(), row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if *rowAfter != *rowBefore {
		t.Fatalf("non-leader changed installed row: before=%#v after=%#v", *rowBefore, *rowAfter)
	}
	leadership.value.Store(true)
	nonLeader.reconcile(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	var latest *store.InstalledPlugin
	for time.Now().Before(deadline) {
		latest, err = db.InstalledPlugin(context.Background(), row.ID)
		if err == nil && latest.Version == "1.0.0" && latest.Status == runningStatus {
			healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", latest.Port)
			if _, err := tryGetTestURL(healthURL); err == nil {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if latest == nil || latest.Version != "1.0.0" || latest.Status != runningStatus || latest.Error != "" || latest.UpgradeError != "" {
		t.Fatalf("promoted leader installed row = %#v, want version 1.0.0 running without errors", latest)
	}
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", latest.Port)
	if _, err := tryGetTestURL(healthURL); err != nil {
		t.Fatalf("promoted leader did not start stored version: %v", err)
	}
	if plugin, ok := nonLeaderRegistry.Get("test-plugin"); !ok || plugin.Version != "1.0.0" {
		t.Fatalf("promoted leader registry plugin = %#v, registered=%v", plugin, ok)
	}
	if got := archiveDownloads.Load(); got != 1 {
		t.Fatalf("promoted leader downloaded the stored asset %d times, want 1", got)
	}
	missingCatalog, err := plugins.ParseCatalog(mustJSON(t, []plugins.CatalogEntry{{
		ID: "test-plugin", Name: "Test plugin", Description: "Missing asset test", Version: "2.0.0",
		Scopes: []string{"members"},
		Assets: map[string]plugins.Asset{runtime.GOOS + "/" + runtime.GOARCH: {
			URL: assetServer.URL + "/missing", SHA256: hex.EncodeToString(archiveV1SHA256[:]),
		}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	nonLeader.opts.Catalog = missingCatalog
	if _, err := nonLeader.Update(context.Background(), "test-plugin"); err == nil {
		t.Fatal("update with an unavailable pinned asset succeeded")
	}
	if _, err := tryGetTestURL(healthURL); err != nil {
		t.Fatalf("failed update stopped the old plugin before demotion: %v", err)
	}
	if got := archiveDownloads.Load(); got != 2 {
		t.Fatalf("asset requests after failed update = %d, want 2", got)
	}
	leadership.value.Store(false)
	nonLeader.reconcile(context.Background())
	if _, err := tryGetTestURL(healthURL); err == nil {
		t.Fatal("demoted leader left the plugin process running")
	}
	if got := archiveDownloads.Load(); got != 2 {
		t.Fatalf("asset requests after demotion = %d, want no request beyond failed update", got)
	}
	rowAfter, err = db.InstalledPlugin(context.Background(), row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rowAfter.Status != runningStatus || rowAfter.Error != "" {
		t.Fatalf("demotion changed installed status/error to %q/%q", rowAfter.Status, rowAfter.Error)
	}
	if rowAfter.UpgradeError == "" {
		t.Fatal("failed update error was lost during demotion")
	}
	if err := db.DeleteInstalledPlugin(context.Background(), "test-plugin"); err != nil {
		t.Fatal(err)
	}
	nonLeader.reconcile(context.Background())
	if _, ok := nonLeaderRegistry.Get("test-plugin"); ok {
		t.Fatal("non-leader retained a registration for an uninstalled plugin")
	}
}

func mustEmptyRegistry(t *testing.T) *plugins.Registry {
	t.Helper()
	registry, err := plugins.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func mustStaticRegistry(t *testing.T, id, serviceToken string) *plugins.Registry {
	t.Helper()
	registry := mustEmptyRegistry(t)
	plugin := &plugins.Plugin{
		Manifest: plugins.Manifest{
			ID: id, Name: id, Version: "1.0.0", BaseURL: "http://127.0.0.1:1",
			ServiceToken: serviceToken,
		},
		Secret:       []byte(strings.Repeat("s", 32)),
		ManifestPath: "static-plugin.json",
	}
	if err := registry.Add(plugin); err != nil {
		t.Fatal(err)
	}
	return registry
}

func mustPort(t *testing.T) int {
	t.Helper()
	port, err := availableLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

type testLeader bool

func (leader testLeader) IsLeader() bool { return bool(leader) }

type mutableTestLeader struct {
	value atomic.Bool
}

func (leader *mutableTestLeader) IsLeader() bool { return leader.value.Load() }

type archiveEntry struct {
	header *tar.Header
	data   []byte
}

func writeTestArchive(t *testing.T, entries []archiveEntry) []byte {
	t.Helper()
	var output bytes.Buffer
	gz := gzip.NewWriter(&output)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		if err := tw.WriteHeader(entry.header); err != nil {
			t.Fatal(err)
		}
		if len(entry.data) > 0 {
			if _, err := tw.Write(entry.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func buildTestPlugin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	program := `package main
import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)
func main() {
	state := os.Getenv("STATE_DIR")
	listen := os.Getenv("LISTEN")
	if len(os.Getenv("VARDE_PLUGIN_SECRET")) < 32 ||
		!strings.HasPrefix(os.Getenv("VARDE_SERVICE_TOKEN"), "vst_") ||
		os.Getenv("VARDE_URL") != "http://127.0.0.1:8080" ||
		!strings.HasPrefix(listen, "127.0.0.1:") {
		os.Exit(2)
	}
	countPath := filepath.Join(state, "starts")
	count := 1
	if data, err := os.ReadFile(countPath); err == nil {
		_, _ = fmt.Sscanf(string(data), "%d", &count)
		count++
	}
	if err := os.WriteFile(countPath, []byte(fmt.Sprint(count)), 0600); err != nil {
		os.Exit(3)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]string{{"title": fmt.Sprintf("start %d", count)}}})
	})
	mux.HandleFunc("/crash", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("restarting"))
		if f, ok := w.(http.Flusher); ok { f.Flush() }
		go func() { time.Sleep(50 * time.Millisecond); os.Exit(0) }()
	})
	if err := http.ListenAndServe(listen, mux); err != nil { os.Exit(4) }
}
`
	if err := os.WriteFile(source, []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "varde-plugin-test-plugin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	output := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", output, source)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test plugin: %v\n%s", err, result)
	}
	return output
}

func releaseArchive(t *testing.T, binary string, manifest []byte) []byte {
	t.Helper()
	binaryData, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	binaryName := filepath.Base(binary)
	return writeTestArchive(t, []archiveEntry{
		{header: &tar.Header{Name: binaryName, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binaryData))}, data: binaryData},
		{header: &tar.Header{Name: "manifest.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest))}, data: manifest},
		{header: &tar.Header{Name: "LICENSE", Typeflag: tar.TypeReg, Mode: 0o644, Size: 0}},
		{header: &tar.Header{Name: "README.md", Typeflag: tar.TypeReg, Mode: 0o644, Size: 0}},
	})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func getTestURL(t *testing.T, rawURL string) string {
	t.Helper()
	response, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer func() { _ = response.Body.Close() }()
	var body bytes.Buffer
	_, _ = body.ReadFrom(response.Body)
	return body.String()
}

func tryGetTestURL(rawURL string) (string, error) {
	response, err := http.Get(rawURL)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	var body bytes.Buffer
	_, err = body.ReadFrom(response.Body)
	return body.String(), err
}
