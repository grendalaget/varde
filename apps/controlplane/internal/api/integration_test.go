package api_test

// Integration tests: httptest server + simulated agents (ed25519, signed
// requests) + fake clock + manually-driven reconciler passes.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/grendalaget/varde/apps/controlplane/internal/api"
	"github.com/grendalaget/varde/apps/controlplane/internal/api/gen"
	"github.com/grendalaget/varde/apps/controlplane/internal/auth"
	"github.com/grendalaget/varde/apps/controlplane/internal/enroll"
	"github.com/grendalaget/varde/apps/controlplane/internal/reconciler"
	"github.com/grendalaget/varde/apps/controlplane/internal/store"
	"github.com/grendalaget/varde/go/identity"
)

// ---- fake clock ----

type fakeClock struct{ ms int64 }

func (c *fakeClock) Now() time.Time { return time.UnixMilli(c.ms) }
func (c *fakeClock) advance(ms int64) {
	c.ms += ms
}

// ---- environment ----

type env struct {
	t     *testing.T
	clk   *fakeClock
	st    *store.Store
	recon *reconciler.Reconciler
	http  *httptest.Server
	srv   *api.Server
	token string // operator session
	group string
}

var testTimings = reconciler.Timings{
	HeartbeatIntervalMs:      5000,
	LeaseTTLMs:               20000,
	ShortHeartbeatIntervalMs: 1000,
	ShortLeaseTTLMs:          5000,
	StartGraceMs:             600000,
	SuspectAfterMs:           15000,
	OfflineAfterMs:           30000,
	UnschedulableRetry:       60000,
	TickInterval:             time.Second,
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := newBareEnv(t)
	e.token = e.signup("op@example.com", "password123")
	e.group = e.createGroup("g1")
	return e
}

// newBareEnv is newEnv without the bootstrap signup/group — for tests
// that need an empty user table (e.g. first-federated-user is operator).
func newBareEnv(t *testing.T) *env {
	t.Helper()
	clk := &fakeClock{ms: 1735689600000}
	st, err := store.Open("sqlite://"+t.TempDir()+"/cp.db", clk)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	recon := reconciler.New(st, testTimings, log)
	_, relayPriv, _ := ed25519.GenerateKey(rand.Reader)
	srv := &api.Server{
		Store: st,
		Auth:  &auth.Local{Store: st, Policy: auth.SignupOpen},
		Cfg:   api.Config{Timings: testTimings, Version: "test"},
		Recon: recon, RelayKey: relayPriv, Log: log,
	}
	e := &env{t: t, clk: clk, st: st, recon: recon, srv: srv}
	e.http = httptest.NewServer(api.NewHandler(srv, nil))
	t.Cleanup(func() { e.http.Close(); _ = st.Close() })
	return e
}

// ---- HTTP helpers ----

type apiResp struct {
	Status int
	Body   map[string]any
	Raw    []byte
}

func (e *env) do(method, path string, body any, token string) apiResp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.http.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	out := apiResp{Status: resp.StatusCode, Raw: raw}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

func (e *env) mustOK(r apiResp) map[string]any {
	e.t.Helper()
	if r.Status >= 300 {
		e.t.Fatalf("status %d: %s", r.Status, r.Raw)
	}
	return r.Body
}

func (e *env) signup(email, pw string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/auth/signup",
		map[string]any{"email": email, "password": pw, "display_name": email}, "")
	b := e.mustOK(r)
	return b["token"].(string)
}

func (e *env) createGroup(name string) string {
	e.t.Helper()
	b := e.mustOK(e.do("POST", "/v1/groups", map[string]any{"name": name}, e.token))
	return b["id"].(string)
}

func (e *env) createServer(game, name string, extra map[string]any) string {
	e.t.Helper()
	body := map[string]any{"game_id": game, "name": name}
	for k, v := range extra {
		body[k] = v
	}
	b := e.mustOK(e.do("POST", "/v1/groups/"+e.group+"/servers", body, e.token))
	return b["id"].(string)
}

func crossplayConfig() map[string]any {
	return map[string]any{
		"server_name": "Varde Crossplay",
		"world_name":  "Crossplay",
		"password":    "hunter22",
		"crossplay":   true,
	}
}

func (e *env) enrollTokenForGroup(groupID string) string {
	e.t.Helper()
	b := e.mustOK(e.do("POST", "/v1/groups/"+groupID+"/enrollment-tokens",
		map[string]any{}, e.token))
	return b["token"].(string)
}

func (e *env) reconcile() {
	e.t.Helper()
	if err := e.recon.Pass(context.Background()); err != nil {
		e.t.Fatalf("reconcile pass: %v", err)
	}
}

func (e *env) activeExecCount(serverID string) int {
	e.t.Helper()
	var n int
	if err := e.st.DB.Get(&n, e.st.Rebind(
		`SELECT COUNT(*) FROM server_executions WHERE server_id=? AND ended_at IS NULL`), serverID); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) activeExec(serverID string) map[string]any {
	e.t.Helper()
	var ex struct {
		ID    string `db:"id"`
		Node  string `db:"node_id"`
		Epoch int64  `db:"epoch"`
		State string `db:"state"`
		Act   string `db:"action"`
	}
	if err := e.st.DB.Get(&ex, e.st.Rebind(
		`SELECT id,node_id,epoch,state,action FROM server_executions WHERE server_id=? AND ended_at IS NULL AND role='serving'`), serverID); err != nil {
		return nil
	}
	return map[string]any{"id": ex.ID, "node": ex.Node, "epoch": ex.Epoch, "state": ex.State, "action": ex.Act}
}

// ---- simulated agent ----

type agent struct {
	e      *env
	priv   ed25519.PrivateKey
	pub    ed25519.PublicKey
	nodeID string
	fast   bool // advertises fast_lease
}

func (e *env) newAgent(hostname string) *agent {
	return e.newAgentInGroup(hostname, e.group)
}

func (e *env) newAgentInGroup(hostname, groupID string) *agent {
	e.t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	a := &agent{e: e, priv: priv, pub: pub}
	// enroll via token (unsigned endpoint)
	r := e.do("POST", "/v1/agent/enroll/token", map[string]any{
		"token":      e.enrollTokenForGroup(groupID),
		"public_key": base64.StdEncoding.EncodeToString(pub),
		"hostname":   hostname, "os": "linux", "arch": "x86_64",
	}, "")
	b := e.mustOK(r)
	a.nodeID = b["node_id"].(string)
	// first heartbeat: node becomes online and schedulable
	a.heartbeat(nil)
	return a
}

// signedDo performs a signed agent API call. If tamper != nil it may modify
// the signature headers to simulate attack cases.
func (a *agent) signedDo(method, path string, body []byte, tsDelta int64, tamper func(h http.Header)) apiResp {
	ts := a.e.clk.ms + tsDelta
	req, _ := http.NewRequest(method, a.e.http.URL+path, bytes.NewReader(body))
	sig := identity.SignRequest(a.priv, method, req.URL.Path, ts, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Varde-Node", a.nodeID)
	req.Header.Set("X-Varde-Timestamp", fmt.Sprint(ts))
	req.Header.Set("X-Varde-Signature", sig)
	if tamper != nil {
		tamper(req.Header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	out := apiResp{Status: resp.StatusCode, Raw: raw}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

type directives struct {
	DirectivesDigest     string `json:"directives_digest"`
	HeartbeatIntervalMs  int    `json:"heartbeat_interval_ms"`
	LeaseTtlMs           int    `json:"lease_ttl_ms"`
	LeaseRenewIntervalMs *int64 `json:"lease_renew_interval_ms"`
	Node                 struct {
		Name      string  `json:"name"`
		GroupName *string `json:"group_name"`
	} `json:"node"`
	Executions []struct {
		ExecutionID            string         `json:"execution_id"`
		ServerID               string         `json:"server_id"`
		Config                 map[string]any `json:"config"`
		Epoch                  int64          `json:"epoch"`
		Action                 string         `json:"action"`
		StopReason             string         `json:"stop_reason"`
		Freeze                 bool           `json:"freeze"`
		LatestSafeSaveAtUnixMs *int64         `json:"latest_safe_save_at_unix_ms"`
		Restore                *struct {
			SnapshotID    string   `json:"snapshot_id"`
			SourceNodeIDs []string `json:"source_node_ids"`
		} `json:"restore"`
	} `json:"executions"`
	Routes []struct {
		ServerID            string `json:"server_id"`
		HostNodeId          string `json:"host_node_id"`
		HostNodeName        string `json:"host_node_name"`
		HostRunning         bool   `json:"host_running"`
		RestoreSaveAtUnixMs *int64 `json:"restore_save_at_unix_ms"`
		Epoch               int64  `json:"epoch"`
		DrainHostNodeId     string `json:"drain_host_node_id"`
		DrainEpoch          int64  `json:"drain_epoch"`
		DrainUntilUnixMs    int64  `json:"drain_until_unix_ms"`
	} `json:"routes"`
	ReplicationTasks []struct {
		SnapshotID string `json:"snapshot_id"`
		ServerID   string `json:"server_id"`
	} `json:"replication_tasks"`
	DeleteSnapshots []string `json:"delete_snapshots"`
	Standby         []struct {
		ServerID   string `json:"server_id"`
		Deployment struct {
			ID     string `json:"id"`
			GameID string `json:"game_id"`
		} `json:"deployment"`
		Config map[string]any `json:"config"`
	} `json:"standby"`
}

func caps() map[string]any {
	return map[string]any{
		"drivers": []string{"testgame", "minecraft", "valheim", "cs2"},
		"os":      "linux", "arch": "x86_64",
		"memory_available_mb": 8192, "disk_free_bytes": 1 << 40,
		"runtimes": []string{"native"},
	}
}

// heartbeat sends a heartbeat with optional execution reports; returns the
// parsed directives.
func (a *agent) heartbeat(execReports []map[string]any) (directives, apiResp) {
	c := caps()
	if a.fast {
		c["fast_lease"] = true
	}
	return a.heartbeatCaps(execReports, c)
}

// heartbeatCaps is heartbeat with a caller-supplied capabilities body.
func (a *agent) heartbeatCaps(execReports []map[string]any, c map[string]any) (directives, apiResp) {
	a.e.t.Helper()
	body := map[string]any{"capabilities": c, "executions": execReports}
	raw, _ := json.Marshal(body)
	r := a.signedDo("POST", "/v1/agent/heartbeat", raw, 0, nil)
	var d directives
	if r.Status == 200 {
		_ = json.Unmarshal(r.Raw, &d)
	}
	return d, r
}

func (a *agent) heartbeatWithDeletedSnapshots(snapshotIDs []string) (directives, apiResp) {
	a.e.t.Helper()
	body := map[string]any{
		"capabilities":      caps(),
		"executions":        []map[string]any{},
		"deleted_snapshots": snapshotIDs,
	}
	raw, _ := json.Marshal(body)
	r := a.signedDo("POST", "/v1/agent/heartbeat", raw, 0, nil)
	var d directives
	if r.Status == 200 {
		_ = json.Unmarshal(r.Raw, &d)
	}
	return d, r
}

func (a *agent) execStatus(execID, serverID string, epoch int64, state string) apiResp {
	body, _ := json.Marshal(map[string]any{
		"server_id": serverID, "epoch": epoch, "state": state,
	})
	return a.signedDo("POST", "/v1/agent/executions/"+execID+"/status", body, 0, nil)
}

func (a *agent) execStatusWithMessage(execID, serverID string, epoch int64, state, message string) apiResp {
	body, _ := json.Marshal(map[string]any{
		"server_id": serverID, "epoch": epoch, "state": state, "message": message,
	})
	return a.signedDo("POST", "/v1/agent/executions/"+execID+"/status", body, 0, nil)
}

func (a *agent) execStatusJoinCode(execID, serverID string, epoch int64, state, joinCode string) apiResp {
	body, _ := json.Marshal(map[string]any{
		"server_id": serverID, "epoch": epoch, "state": state, "join_code": joinCode,
	})
	return a.signedDo("POST", "/v1/agent/executions/"+execID+"/status", body, 0, nil)
}

func (a *agent) createSnapshot(execID, serverID, depID string, epoch int64, reason, snapID, digest string) apiResp {
	body, _ := json.Marshal(map[string]any{
		"snapshot_id": snapID, "server_id": serverID, "execution_id": execID,
		"deployment_id": depID, "epoch": epoch, "reason": reason,
		"manifest_digest": digest, "size_bytes": 1024, "stored_bytes": 512,
		"file_count": 4, "chunk_count": 2,
	})
	return a.signedDo("POST", "/v1/agent/snapshots", body, 0, nil)
}

func (a *agent) replicaReady(snapID string) apiResp {
	body, _ := json.Marshal(map[string]any{"state": "ready"})
	return a.signedDo("POST", "/v1/agent/snapshots/"+snapID+"/replicas", body, 0, nil)
}

func (e *env) serverEpoch(serverID string) int64 {
	var ep int64
	if err := e.st.DB.Get(&ep, e.st.Rebind(`SELECT epoch FROM servers WHERE id=?`), serverID); err != nil {
		e.t.Fatal(err)
	}
	return ep
}

func (e *env) observed(serverID string) string {
	var s string
	if err := e.st.DB.Get(&s, e.st.Rebind(`SELECT observed_state FROM servers WHERE id=?`), serverID); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// startToRunning starts a server, finds the agent the scheduler picked, and
// brings the execution to running. Returns host agent, exec id, epoch.
func (e *env) startToRunning(srvID string, agents ...*agent) (*agent, string, int64) {
	e.t.Helper()
	r := e.do("POST", "/v1/servers/"+srvID+"/start", map[string]any{}, e.token)
	e.mustOK(r)
	ex := e.activeExec(srvID)
	if ex == nil {
		e.t.Fatal("no active execution after start")
	}
	execID := ex["id"].(string)
	epoch := ex["epoch"].(int64)
	var host *agent
	for _, a := range agents {
		if a.nodeID == ex["node"] {
			host = a
		}
	}
	if host == nil {
		e.t.Fatalf("exec on unknown node %s", ex["node"])
	}
	d, _ := host.heartbeat(nil)
	var found bool
	for _, ed := range d.Executions {
		if ed.ExecutionID == execID {
			found = true
		}
	}
	if !found {
		e.t.Fatalf("expected run directive for %s, got %+v", execID, d.Executions)
	}
	if r := host.execStatus(execID, srvID, epoch, "running"); r.Status != 204 {
		e.t.Fatalf("status running: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	if got := e.observed(srvID); got != "running" {
		e.t.Fatalf("observed=%s", got)
	}
	return host, execID, epoch
}

func TestDrainingNodeSkipped(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", map[string]any{"preferred_node_id": a.nodeID})
	host, execID, epoch := e.startToRunning(srv, a, b)
	if host != a {
		t.Fatalf("preferred node a did not host (on %s)", host.nodeID)
	}

	// A begins draining: heartbeat advertises draining, exec reports stopped.
	dc := caps()
	dc["draining"] = true
	_, _ = a.heartbeatCaps(nil, dc)
	if r := a.execStatus(execID, srv, epoch, "stopped"); r.Status != 204 {
		t.Fatalf("stopped: %d %s", r.Status, r.Raw)
	}
	e.reconcile()

	// the next execution must land on B, not on still-online-but-draining A
	ex := e.activeExec(srv)
	if ex == nil {
		t.Fatal("no re-activated execution")
	}
	if ex["node"] == a.nodeID {
		t.Fatalf("re-placed on draining node A: %+v", ex)
	}
	if ex["node"] != b.nodeID {
		t.Fatalf("expected B, got %+v", ex)
	}
	d, _ := b.heartbeat(nil)
	found := false
	for _, ed := range d.Executions {
		if ed.ExecutionID == ex["id"] {
			found = true
		}
	}
	if !found {
		t.Fatalf("B has no run directive: %+v", d.Executions)
	}
}

// ===================== tests =====================

func TestCrossplayServersAreExcludedFromDirectiveRoutes(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	crossplay := e.createServer("valheim", "crossplay", map[string]any{
		"config": crossplayConfig(),
	})
	regular := e.createServer("testgame", "regular", map[string]any{
		"config": map[string]any{"crossplay": true},
	})

	d, r := a.heartbeat(nil)
	if r.Status != 200 {
		t.Fatalf("heartbeat: %d %s", r.Status, r.Raw)
	}
	routes := map[string]bool{}
	for _, route := range d.Routes {
		routes[route.ServerID] = true
	}
	if routes[crossplay] {
		t.Fatalf("crossplay server %s has a directive route: %+v", crossplay, d.Routes)
	}
	if !routes[regular] {
		t.Fatalf("regular server %s is missing its directive route: %+v", regular, d.Routes)
	}
	body := e.mustOK(e.do("GET", "/v1/servers/"+regular, nil, e.token))
	summary := body["summary"].(map[string]any)
	if address, ok := summary["address"].(string); !ok || address == "" {
		t.Fatalf("non-Crossplay game with crossplay:true has no address: %+v", summary)
	}
	if _, ok := summary["join_code"]; ok {
		t.Fatalf("non-Crossplay game with crossplay:true exposes a join code: %+v", summary)
	}
}

func TestCrossplayJoinCodeSummaryRequiresRunningExecution(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	for _, node := range []*agent{a, b} {
		capabilities := caps()
		capabilities["runtimes"] = []string{"native", "steamcmd"}
		if _, r := node.heartbeatCaps(nil, capabilities); r.Status != 200 {
			t.Fatalf("heartbeat with Valheim runtime: %d %s", r.Status, r.Raw)
		}
	}
	srv := e.createServer("valheim", "crossplay", map[string]any{
		"config": crossplayConfig(),
	})
	host, execID, epoch := e.startToRunning(srv, a, b)
	if r := host.execStatusJoinCode(execID, srv, epoch, "running", "123456"); r.Status != 204 {
		t.Fatalf("join-code report: %d %s", r.Status, r.Raw)
	}

	r := e.do("GET", "/v1/servers/"+srv, nil, e.token)
	body := e.mustOK(r)
	summary := body["summary"].(map[string]any)
	if got := summary["join_code"]; got != "123456" {
		t.Fatalf("summary join_code=%v, want 123456", got)
	}
	if _, ok := summary["address"]; ok {
		t.Fatalf("crossplay summary exposes an address: %+v", summary)
	}
	var eventCount int
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.join_code'`), srv); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("join-code event count=%d, want 1", eventCount)
	}

	if r := host.execStatusJoinCode(execID, srv, epoch, "starting", "123456"); r.Status != 204 {
		t.Fatalf("starting report: %d %s", r.Status, r.Raw)
	}
	body = e.mustOK(e.do("GET", "/v1/servers/"+srv, nil, e.token))
	summary = body["summary"].(map[string]any)
	if _, ok := summary["join_code"]; ok {
		t.Fatalf("non-running execution exposes a join code: %+v", summary)
	}
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.join_code'`), srv); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("unchanged join code emitted %d events, want 1", eventCount)
	}

	if r := host.execStatusJoinCode(execID, srv, epoch, "running", ""); r.Status != 204 {
		t.Fatalf("empty join-code report: %d %s", r.Status, r.Raw)
	}
	body = e.mustOK(e.do("GET", "/v1/servers/"+srv, nil, e.token))
	summary = body["summary"].(map[string]any)
	if _, ok := summary["join_code"]; ok {
		t.Fatalf("cleared join code remains in summary: %+v", summary)
	}
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.join_code'`), srv); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("clearing join code emitted an event, count=%d", eventCount)
	}

	fresh := e.createServer("valheim", "empty-crossplay", map[string]any{
		"config": crossplayConfig(),
	})
	freshHost, freshExecID, freshEpoch := e.startToRunning(fresh, a, b)
	if r := freshHost.execStatusJoinCode(freshExecID, fresh, freshEpoch, "running", ""); r.Status != 204 {
		t.Fatalf("empty join-code report for fresh execution: %d %s", r.Status, r.Raw)
	}
	var rowCount int
	if err := e.st.DB.Get(&rowCount, e.st.Rebind(
		`SELECT COUNT(*) FROM execution_info WHERE execution_id=?`), freshExecID); err != nil {
		t.Fatal(err)
	}
	if rowCount != 0 {
		t.Fatalf("empty join code created %d execution_info rows, want 0", rowCount)
	}
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.join_code'`), fresh); err != nil {
		t.Fatal(err)
	}
	if eventCount != 0 {
		t.Fatalf("empty join code emitted %d events for a fresh execution", eventCount)
	}
}

func TestCrossplayModeCannotChangeWhileRunning(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	for _, node := range []*agent{a, b} {
		capabilities := caps()
		capabilities["runtimes"] = []string{"native", "steamcmd"}
		if _, r := node.heartbeatCaps(nil, capabilities); r.Status != 200 {
			t.Fatalf("heartbeat with Valheim runtime: %d %s", r.Status, r.Raw)
		}
	}

	disabled := crossplayConfig()
	disabled["crossplay"] = false
	running := e.createServer("valheim", "running", map[string]any{
		"config": disabled,
	})
	e.startToRunning(running, a, b)
	r := e.do("PATCH", "/v1/servers/"+running, map[string]any{
		"config": crossplayConfig(),
	}, e.token)
	if r.Status != http.StatusConflict {
		t.Fatalf("crossplay toggle while running: %d %s, want 409", r.Status, r.Raw)
	}

	stopped := e.createServer("valheim", "stopped", map[string]any{
		"config": disabled,
	})
	r = e.do("PATCH", "/v1/servers/"+stopped, map[string]any{
		"config": crossplayConfig(),
	}, e.token)
	if r.Status != http.StatusOK {
		t.Fatalf("crossplay toggle while stopped: %d %s, want 200", r.Status, r.Raw)
	}
}

func TestEnrollTokenAndHeartbeat(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("laptop")
	d, r := a.heartbeat(nil)
	if r.Status != 200 {
		t.Fatalf("heartbeat %d %s", r.Status, r.Raw)
	}
	if d.Executions == nil {
		t.Fatal("expected executions array")
	}
	// node is listed
	b := e.mustOK(e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, e.token))
	nodes := b["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("nodes: %v", b)
	}
}

func TestHeartbeatUsesLeaseProfileTimingsAndRenewsLease(t *testing.T) {
	e := newEnv(t)
	short := e.newAgent("short")
	standard := e.newAgent("standard")
	serverID := e.createServer("testgame", "profile-timings", nil)
	host, executionID, epoch := e.startToRunning(serverID, short, standard)

	shortCaps := caps()
	shortCaps["lease_profile"] = "short"
	d, response := host.heartbeatCaps([]map[string]any{{
		"execution_id": executionID, "server_id": serverID, "epoch": epoch, "state": "running",
	}}, shortCaps)
	if response.Status != http.StatusOK {
		t.Fatalf("short heartbeat: %d %s", response.Status, response.Raw)
	}
	if d.HeartbeatIntervalMs != 1000 || d.LeaseTtlMs != 5000 {
		t.Fatalf("short timings = %d/%d, want 1000/5000", d.HeartbeatIntervalMs, d.LeaseTtlMs)
	}
	var leaseExpiresAt int64
	if err := e.st.DB.Get(&leaseExpiresAt, e.st.Rebind(
		`SELECT lease_expires_at FROM server_executions WHERE id=?`), executionID); err != nil {
		t.Fatal(err)
	}
	if want := e.clk.ms + 5000; leaseExpiresAt != want {
		t.Fatalf("short lease expiry = %d, want %d", leaseExpiresAt, want)
	}

	standardCaps := caps()
	standardDirectives, response := host.heartbeatCaps([]map[string]any{{
		"execution_id": executionID, "server_id": serverID, "epoch": epoch, "state": "running",
	}}, standardCaps)
	if response.Status != http.StatusOK {
		t.Fatalf("standard heartbeat: %d %s", response.Status, response.Raw)
	}
	if standardDirectives.HeartbeatIntervalMs != 5000 || standardDirectives.LeaseTtlMs != 20000 {
		t.Fatalf("standard timings = %d/%d, want 5000/20000",
			standardDirectives.HeartbeatIntervalMs, standardDirectives.LeaseTtlMs)
	}
	if err := e.st.DB.Get(&leaseExpiresAt, e.st.Rebind(
		`SELECT lease_expires_at FROM server_executions WHERE id=?`), executionID); err != nil {
		t.Fatal(err)
	}
	if want := e.clk.ms + 20000; leaseExpiresAt != want {
		t.Fatalf("standard lease expiry = %d, want %d", leaseExpiresAt, want)
	}

	standardAgent := short
	if host == short {
		standardAgent = standard
	}
	standardDirectives, response = standardAgent.heartbeat(nil)
	if response.Status != http.StatusOK {
		t.Fatalf("legacy heartbeat: %d %s", response.Status, response.Raw)
	}
	if standardDirectives.HeartbeatIntervalMs != 5000 || standardDirectives.LeaseTtlMs != 20000 {
		t.Fatalf("legacy timings = %d/%d, want 5000/20000",
			standardDirectives.HeartbeatIntervalMs, standardDirectives.LeaseTtlMs)
	}
	var storedProfile string
	if err := e.st.DB.Get(&storedProfile, e.st.Rebind(
		`SELECT lease_profile FROM nodes WHERE id=?`), standardAgent.nodeID); err != nil {
		t.Fatal(err)
	}
	if storedProfile != "standard" {
		t.Fatalf("old-agent profile = %q, want standard", storedProfile)
	}

	unknownCaps := caps()
	unknownCaps["lease_profile"] = "future"
	if _, response := standardAgent.heartbeatCaps(nil, unknownCaps); response.Status != http.StatusOK {
		t.Fatalf("unknown profile heartbeat: %d %s", response.Status, response.Raw)
	}
	if err := e.st.DB.Get(&storedProfile, e.st.Rebind(
		`SELECT lease_profile FROM nodes WHERE id=?`), standardAgent.nodeID); err != nil {
		t.Fatal(err)
	}
	if storedProfile != "standard" {
		t.Fatalf("unknown profile stored as %q, want standard", storedProfile)
	}
}

func TestShortProfileNewExecutionUsesTargetLease(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("short")
	shortCaps := caps()
	shortCaps["lease_profile"] = "short"
	if _, response := a.heartbeatCaps(nil, shortCaps); response.Status != http.StatusOK {
		t.Fatalf("short heartbeat: %d %s", response.Status, response.Raw)
	}
	serverID := e.createServer("testgame", "short-start-lease", nil)
	startedAt := e.clk.ms
	e.mustOK(e.do("POST", "/v1/servers/"+serverID+"/start", map[string]any{}, e.token))
	active := e.activeExec(serverID)
	if active == nil {
		t.Fatal("no execution after start")
	}
	var leaseExpiresAt int64
	if err := e.st.DB.Get(&leaseExpiresAt, e.st.Rebind(
		`SELECT lease_expires_at FROM server_executions WHERE id=?`), active["id"]); err != nil {
		t.Fatal(err)
	}
	want := startedAt + testTimings.ShortLeaseTTLMs + testTimings.StartGraceMs
	if leaseExpiresAt != want {
		t.Fatalf("short execution lease expiry = %d, want %d", leaseExpiresAt, want)
	}
}

func TestShortProfileLivenessThresholds(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("short")
	if err := e.st.SetNodeLeaseProfile(context.Background(), a.nodeID, "short"); err != nil {
		t.Fatal(err)
	}
	node, err := e.st.GetNode(context.Background(), a.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.recon.Liveness(node); got != "online" {
		t.Fatalf("liveness at 0 ms = %q, want online", got)
	}
	e.clk.advance(3000)
	if got := e.recon.Liveness(node); got != "online" {
		t.Fatalf("liveness at 3000 ms = %q, want online", got)
	}
	e.clk.advance(1)
	if got := e.recon.Liveness(node); got != "suspect" {
		t.Fatalf("liveness at 3001 ms = %q, want suspect", got)
	}
	e.clk.advance(2999)
	if got := e.recon.Liveness(node); got != "suspect" {
		t.Fatalf("liveness at 6000 ms = %q, want suspect", got)
	}
	e.clk.advance(1)
	if got := e.recon.Liveness(node); got != "offline" {
		t.Fatalf("liveness at 6001 ms = %q, want offline", got)
	}
}

func TestShortProfileLeaseExpiryReassignsExecution(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("short")
	b := e.newAgent("standard")
	serverID := e.createServer("testgame", "short-failover", nil)
	host, executionID, epoch := e.startToRunning(serverID, a, b)
	shortCaps := caps()
	shortCaps["lease_profile"] = "short"
	_, response := host.heartbeatCaps([]map[string]any{{
		"execution_id": executionID, "server_id": serverID, "epoch": epoch, "state": "running",
	}}, shortCaps)
	if response.Status != http.StatusOK {
		t.Fatalf("short heartbeat: %d %s", response.Status, response.Raw)
	}
	other := a
	if host == a {
		other = b
	}
	other.heartbeat(nil)

	e.clk.advance(4999)
	e.reconcile()
	if active := e.activeExec(serverID); active == nil || active["id"] != executionID {
		t.Fatalf("execution changed before short lease expiry: %+v", active)
	}

	e.clk.advance(1)
	e.reconcile()
	active := e.activeExec(serverID)
	if active == nil || active["node"] != other.nodeID || active["id"] == executionID {
		t.Fatalf("execution not reassigned after short lease expiry: %+v", active)
	}
}

func TestEnrollDeviceFlow(t *testing.T) {
	e := newEnv(t)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	r := e.do("POST", "/v1/agent/enroll/device", map[string]any{
		"public_key": base64.StdEncoding.EncodeToString(pub),
		"hostname":   "desktop", "os": "linux", "arch": "x86_64",
	}, "")
	b := e.mustOK(r)
	userCode, devCode := b["user_code"].(string), b["device_code"].(string)
	if userCode == "" || devCode == "" {
		t.Fatal("missing codes")
	}
	// no --public-url: the link points at the address the agent used
	if want := e.http.URL + "/link?code=" + userCode; b["verification_url"] != want {
		t.Fatalf("verification_url = %v, want %s", b["verification_url"], want)
	}
	// poll before approval → 202
	p := e.do("POST", "/v1/agent/enroll/device/poll", map[string]any{"device_code": devCode}, "")
	if p.Status != 202 {
		t.Fatalf("poll pre-approval: %d", p.Status)
	}
	// user approves
	e.mustOK(e.do("POST", "/v1/device-links/approve",
		map[string]any{"user_code": userCode, "group_id": e.group, "name": "desktop"}, e.token))
	// poll → 200 with node_id
	p = e.do("POST", "/v1/agent/enroll/device/poll", map[string]any{"device_code": devCode}, "")
	eb := e.mustOK(p)
	if eb["node_id"] == "" {
		t.Fatal("no node_id")
	}
}

func TestDeviceVerificationURLUsesPublicURL(t *testing.T) {
	e := newEnv(t)
	e.srv.Cfg.PublicURL = "https://varde.example.com/"
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	b := e.mustOK(e.do("POST", "/v1/agent/enroll/device", map[string]any{
		"public_key": base64.StdEncoding.EncodeToString(pub),
	}, ""))
	want := "https://varde.example.com/link?code=" + b["user_code"].(string)
	if b["verification_url"] != want {
		t.Fatalf("verification_url = %v, want %s", b["verification_url"], want)
	}
}

func TestDirectivesCarryGroupNameAndLatestSafeSave(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	var groupName string
	if err := e.st.DB.Get(&groupName, `SELECT name FROM groups WHERE id=?`, e.group); err != nil {
		t.Fatal(err)
	}
	srv := e.createServer("testgame", "s1", nil)
	_, execA, epA := e.startToRunning(srv, a)
	d, _ := a.heartbeat([]map[string]any{{
		"execution_id": execA, "server_id": srv, "epoch": epA, "state": "running",
	}})
	if d.Node.GroupName == nil || *d.Node.GroupName != groupName {
		t.Fatalf("group_name = %v, want %q", d.Node.GroupName, groupName)
	}
	if len(d.Executions) != 1 || d.Executions[0].LatestSafeSaveAtUnixMs != nil {
		t.Fatalf("before any save: %+v", d.Executions)
	}
	if r := a.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_c", "ee"); r.Status != 201 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	var createdAt int64
	if err := e.st.DB.Get(&createdAt, `SELECT created_at FROM snapshots WHERE id='snap_c'`); err != nil {
		t.Fatal(err)
	}
	d, _ = a.heartbeat([]map[string]any{{
		"execution_id": execA, "server_id": srv, "epoch": epA, "state": "running",
	}})
	if len(d.Executions) != 1 || d.Executions[0].LatestSafeSaveAtUnixMs == nil ||
		*d.Executions[0].LatestSafeSaveAtUnixMs != createdAt {
		t.Fatalf("latest_safe_save_at_unix_ms after commit: %+v, want %d", d.Executions, createdAt)
	}
}

func TestBadSignatureRejected(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("n1")
	raw := []byte(`{"executions":[]}`)
	// wrong signature
	if r := a.signedDo("POST", "/v1/agent/heartbeat", raw, 0, func(h http.Header) {
		h.Set("X-Varde-Signature", base64.StdEncoding.EncodeToString(make([]byte, 64)))
	}); r.Status != 401 {
		t.Fatalf("bad sig: %d", r.Status)
	}
	// stale timestamp
	if r := a.signedDo("POST", "/v1/agent/heartbeat", raw, -120000, nil); r.Status != 401 {
		t.Fatalf("skew: %d", r.Status)
	}
	// disabled node → 403
	if _, err := e.st.DB.Exec(e.st.Rebind(`UPDATE nodes SET admin_state='disabled' WHERE id=?`), a.nodeID); err != nil {
		t.Fatal(err)
	}
	if r := a.signedDo("POST", "/v1/agent/heartbeat", raw, 0, nil); r.Status != 403 {
		t.Fatalf("disabled: %d", r.Status)
	}
}

func TestStartRunStopLifecycle(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("n1")
	srv := e.createServer("testgame", "s1", nil)
	_, execID, epoch := e.startToRunning(srv, a)

	// stop
	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/stop", nil, e.token))
	e.reconcile()
	d, _ := a.heartbeat(nil)
	if len(d.Executions) != 1 || d.Executions[0].Action != "stop" {
		t.Fatalf("expected stop directive: %+v", d.Executions)
	}
	if r := a.execStatus(execID, srv, epoch, "stopped"); r.Status != 204 {
		t.Fatalf("stopped: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	if e.activeExecCount(srv) != 0 {
		t.Fatal("execution not ended")
	}
	if e.observed(srv) != "stopped" {
		t.Fatalf("observed=%s", e.observed(srv))
	}
}

func TestStartCS2WithLowAvailableMemory(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("DESKTOP")
	c := caps()
	c["memory_total_mb"] = 32768
	c["memory_available_mb"] = 1536
	c["steam_apps"] = []int{730}
	_, heartbeat := a.heartbeatCaps(nil, c)
	e.mustOK(heartbeat)

	srv := e.createServer("cs2", "CS2 server", map[string]any{
		"config": map[string]any{"server_name": "CS2 server"},
	})
	path := "/v1/servers/" + srv
	start := e.do("POST", path+"/start", nil, e.token)
	loaded := e.do("GET", path, nil, e.token)
	for _, r := range []apiResp{start, loaded} {
		e.mustOK(r)
		var result gen.Server
		if err := json.Unmarshal(r.Raw, &result); err != nil {
			t.Fatal(err)
		}
		warning := result.Summary.LowMemoryWarning
		if warning == nil || warning.NodeName != "DESKTOP" || warning.AvailableMb != 1536 || warning.RecommendedMb != 4096 {
			t.Fatalf("placement warning = %+v, response: %s", warning, r.Raw)
		}
	}

	d, _ := a.heartbeatCaps(nil, c)
	if len(d.Executions) != 1 || d.Executions[0].ServerID != srv || d.Executions[0].Action != "run" {
		t.Fatalf("expected a run directive for %s: %+v", srv, d.Executions)
	}
}

func TestSplitBrain(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	host, execA, epochA := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}
	if got := e.serverEpoch(srv); got != 1 {
		t.Fatalf("epoch=%d", got)
	}

	// host stops heartbeating; advance past lease expiry; other still heartbeats.
	e.clk.advance(testTimings.LeaseTTLMs + testTimings.OfflineAfterMs + 5000)
	other.heartbeat(nil)
	e.reconcile()
	other.heartbeat(nil)

	ex := e.activeExec(srv)
	if ex == nil {
		t.Fatal("no new active execution")
	}
	if ex["id"] == execA || ex["node"] == host.nodeID {
		t.Fatalf("expected new exec not on old host, got %+v", ex)
	}
	epochB := ex["epoch"].(int64)
	if epochB != epochA+1 {
		t.Fatalf("epochs %d → %d", epochA, epochB)
	}
	// exactly one active execution
	if e.activeExecCount(srv) != 1 {
		t.Fatal("two active executions!")
	}

	// new host reports running on the new epoch.
	execB := ex["id"].(string)
	if r := other.execStatus(execB, srv, epochB, "running"); r.Status != 204 {
		t.Fatalf("new host running: %d %s", r.Status, r.Raw)
	}

	// old host comes back: stale writes must 409.
	if r := host.execStatus(execA, srv, epochA, "running"); r.Status != 409 {
		t.Fatalf("stale status: %d %s", r.Status, r.Raw)
	}
	if r := host.createSnapshot(execA, srv, "dep_x", epochA, "scheduled", "snap_stale", "deadbeef"); r.Status != 409 {
		t.Fatalf("stale snapshot: %d %s", r.Status, r.Raw)
	}
	// old host's directives must not include its old execution.
	d, r := host.heartbeat([]map[string]any{
		{"execution_id": execA, "server_id": srv, "epoch": epochA, "state": "running"},
	})
	if r.Status != 200 {
		t.Fatalf("A heartbeat: %d", r.Status)
	}
	for _, ex := range d.Executions {
		if ex.ExecutionID == execA {
			t.Fatal("stale execution still in A directives")
		}
	}
	if e.activeExecCount(srv) != 1 {
		t.Fatal("two active executions after A return")
	}
}

func TestRecoveryCommittedOnly(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	host, execA, epA := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}

	// committed snapshot + uncommitted (local) newer snapshot on host.
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_old", "aa"); r.Status != 201 {
		t.Fatalf("snap1 %d %s", r.Status, r.Raw)
	}
	// commit it: mark committed directly (replica on other made ready below)
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`UPDATE snapshots SET state='committed', committed_at=? WHERE id='snap_old'`), e.clk.ms); err != nil {
		t.Fatal(err)
	}
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_new", "bb"); r.Status != 201 {
		t.Fatalf("snap2 %d %s", r.Status, r.Raw)
	}
	// other has a ready replica of snap_old so it's restoreable there.
	if r := other.replicaReady("snap_old"); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}

	// host dies → lease expiry → recovery must pick snap_old (committed), not snap_new.
	e.clk.advance(testTimings.LeaseTTLMs + testTimings.OfflineAfterMs + 1000)
	other.heartbeat(nil)
	e.reconcile()
	ex := e.activeExec(srv)
	if ex == nil || ex["node"] != other.nodeID {
		t.Fatalf("no recovery exec on other node: %+v", ex)
	}
	d, _ := other.heartbeat(nil)
	var found *struct {
		SnapshotID    string   `json:"snapshot_id"`
		SourceNodeIDs []string `json:"source_node_ids"`
	}
	for _, ex := range d.Executions {
		if ex.ServerID == srv {
			found = ex.Restore
		}
	}
	if found == nil || found.SnapshotID != "snap_old" {
		t.Fatalf("recovery restore: %+v", found)
	}

	// the route tells players' PCs where the server went and from which
	// save (tray rejoin prompt)
	var otherName string
	var snapAt int64
	if err := e.st.DB.QueryRow(e.st.Rebind(`SELECT name FROM nodes WHERE id=?`), other.nodeID).Scan(&otherName); err != nil {
		t.Fatal(err)
	}
	if err := e.st.DB.QueryRow(`SELECT created_at FROM snapshots WHERE id='snap_old'`).Scan(&snapAt); err != nil {
		t.Fatal(err)
	}
	for _, rt := range d.Routes {
		if rt.ServerID != srv {
			continue
		}
		if rt.HostNodeId != other.nodeID || rt.HostNodeName != otherName || rt.HostRunning ||
			rt.RestoreSaveAtUnixMs == nil || *rt.RestoreSaveAtUnixMs != snapAt {
			t.Fatalf("recovery route: %+v (want host %s %q, not running, save at %d)", rt, other.nodeID, otherName, snapAt)
		}
	}
}

func TestLatestSaveUnavailableAndAllowOlder(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	host, execA, epA := e.startToRunning(srv, a, b)
	other := b
	if host == b {
		other = a
	}
	// snapshot on host only, then normal stop → start
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "final", "snap_solo", "cc"); r.Status != 201 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	// delete the auto-assigned replica rows so snap_solo's only copy is on host
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`DELETE FROM snapshot_replicas WHERE snapshot_id='snap_solo' AND node_id!=?`), host.nodeID); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/stop", nil, e.token))
	e.reconcile()
	if r := host.execStatus(execA, srv, epA, "stopped"); r.Status != 204 {
		t.Fatalf("stopped %d %s", r.Status, r.Raw)
	}
	e.reconcile()

	// host offline: newest save's only replica is unreachable →
	// start must 409 latest_save_unavailable
	e.clk.advance(testTimings.OfflineAfterMs + 5000)
	other.heartbeat(nil)
	e.reconcile()
	r := e.do("POST", "/v1/servers/"+srv+"/start", map[string]any{}, e.token)
	if r.Status != 409 || r.Body["code"] != "latest_save_unavailable" {
		t.Fatalf("want 409 latest_save_unavailable, got %d %s", r.Status, r.Raw)
	}
	// allow_older_snapshot has no older save to fall back to: it must not
	// start an empty world (that would supersede snap_solo and retention
	// would delete it) — a fresh start is only for servers with no saves.
	r = e.do("POST", "/v1/servers/"+srv+"/start",
		map[string]any{"allow_older_snapshot": true}, e.token)
	if r.Status != 409 || r.Body["code"] != "no_reachable_save" {
		t.Fatalf("want 409 no_reachable_save, got %d %s", r.Status, r.Raw)
	}
	if e.activeExec(srv) != nil {
		t.Fatal("no_reachable_save must not create an execution")
	}
	e.reconcile()
	if e.activeExec(srv) != nil {
		t.Fatal("the reconciler started the server after a refused start")
	}
}

func TestRetentionDeleteAck(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	settings := store.DefaultGroupSettings()
	settings.SnapshotRetention = 1
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`UPDATE groups SET settings_json=? WHERE id=?`), string(settingsJSON), e.group); err != nil {
		t.Fatal(err)
	}

	srv := e.createServer("testgame", "retention", map[string]any{
		"preferred_node_id":   a.nodeID,
		"replication_factor":  1,
		"min_commit_replicas": 1,
	})
	host, execID, epoch := e.startToRunning(srv, a)
	snapshotIDs := []string{"snap_old_a", "snap_old_b", "snap_latest"}
	for i, snapshotID := range snapshotIDs {
		if r := host.createSnapshot(execID, srv, "dep_x", epoch, "scheduled", snapshotID, fmt.Sprintf("d%d", i)); r.Status != 201 {
			t.Fatalf("create %s: %d %s", snapshotID, r.Status, r.Raw)
		}
	}
	server, err := e.st.GetServer(context.Background(), srv)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.ApplyRetention(context.Background(), server); err != nil {
		t.Fatal(err)
	}

	d, r := host.heartbeat(nil)
	if r.Status != 200 {
		t.Fatalf("heartbeat: %d %s", r.Status, r.Raw)
	}
	deleting := map[string]bool{}
	for _, id := range d.DeleteSnapshots {
		deleting[id] = true
	}
	for _, id := range snapshotIDs[:2] {
		if !deleting[id] {
			t.Fatalf("retention directive missing %s: %+v", id, d.DeleteSnapshots)
		}
	}

	next, r := host.heartbeatWithDeletedSnapshots(d.DeleteSnapshots)
	if r.Status != 200 {
		t.Fatalf("delete acknowledgement heartbeat: %d %s", r.Status, r.Raw)
	}
	if len(next.DeleteSnapshots) != 0 {
		t.Fatalf("delete list after acknowledgement: %+v", next.DeleteSnapshots)
	}
	for _, id := range snapshotIDs[:2] {
		var count int
		if err := e.st.DB.Get(&count, e.st.Rebind(
			`SELECT COUNT(*) FROM snapshots WHERE id=?`), id); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("snapshot %s remains after final replica deletion", id)
		}
		if err := e.st.DB.Get(&count, e.st.Rebind(
			`SELECT COUNT(*) FROM snapshot_replicas WHERE snapshot_id=?`), id); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("replicas remain for %s after acknowledgement", id)
		}
	}

	afterReadyAck, r := host.heartbeatWithDeletedSnapshots([]string{"snap_latest"})
	if r.Status != 200 {
		t.Fatalf("ready-replica acknowledgement heartbeat: %d %s", r.Status, r.Raw)
	}
	if len(afterReadyAck.DeleteSnapshots) != 0 {
		t.Fatalf("ready-replica ack produced delete directives: %+v", afterReadyAck.DeleteSnapshots)
	}
	var state string
	if err := e.st.DB.Get(&state, e.st.Rebind(
		`SELECT state FROM snapshot_replicas WHERE snapshot_id='snap_latest' AND node_id=?`), host.nodeID); err != nil {
		t.Fatal(err)
	}
	if state != "ready" {
		t.Fatalf("ready replica state after ignored acknowledgement=%q", state)
	}
	if err := e.st.DB.Get(&state, e.st.Rebind(
		`SELECT state FROM snapshots WHERE id='snap_latest'`)); err != nil {
		t.Fatal(err)
	}
	if state != "committed" {
		t.Fatalf("snapshot state after ignored acknowledgement=%q", state)
	}
}

// A newer save that lives only on an offline machine must block a normal
// start even when an older save is reachable — otherwise /start silently
// restores the older save. allow_older_snapshot and automatic recovery both
// fall back to the older committed save.
func TestOlderReachableSaveDoesNotBypassLatestBlocker(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	host, execA, epA := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}

	// snap_old: committed, reachable on other. snap_new: committed too, but
	// its only replica lives on host.
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_old", "aa"); r.Status != 201 {
		t.Fatalf("snap_old %d %s", r.Status, r.Raw)
	}
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_new", "bb"); r.Status != 201 {
		t.Fatalf("snap_new %d %s", r.Status, r.Raw)
	}
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`UPDATE snapshots SET state='committed', committed_at=? WHERE id IN ('snap_old','snap_new')`), e.clk.ms); err != nil {
		t.Fatal(err)
	}
	// restrict each snapshot's replicas to the intended node
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`DELETE FROM snapshot_replicas WHERE snapshot_id='snap_old' AND node_id!=?`), other.nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`DELETE FROM snapshot_replicas WHERE snapshot_id='snap_new' AND node_id!=?`), host.nodeID); err != nil {
		t.Fatal(err)
	}
	if r := other.replicaReady("snap_old"); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}

	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/stop", nil, e.token))
	e.reconcile()
	if r := host.execStatus(execA, srv, epA, "stopped"); r.Status != 204 {
		t.Fatalf("stopped %d %s", r.Status, r.Raw)
	}
	e.reconcile()

	// host offline: snap_new unreachable, snap_old reachable on other.
	e.clk.advance(testTimings.OfflineAfterMs + 5000)
	other.heartbeat(nil)
	e.reconcile()

	r := e.do("POST", "/v1/servers/"+srv+"/start", map[string]any{}, e.token)
	if r.Status != 409 || r.Body["code"] != "latest_save_unavailable" {
		t.Fatalf("want 409 latest_save_unavailable, got %d %s", r.Status, r.Raw)
	}
	if e.activeExec(srv) != nil {
		t.Fatal("a blocked start must not create an execution")
	}

	// allow_older_snapshot: restores snap_old, not snap_new.
	r = e.do("POST", "/v1/servers/"+srv+"/start",
		map[string]any{"allow_older_snapshot": true}, e.token)
	e.mustOK(r)
	e.reconcile()
	ex := e.activeExec(srv)
	if ex == nil {
		t.Fatal("allow_older start produced no execution")
	}
	d, _ := other.heartbeat(nil)
	var found *struct {
		SnapshotID    string   `json:"snapshot_id"`
		SourceNodeIDs []string `json:"source_node_ids"`
	}
	for _, ex := range d.Executions {
		if ex.ServerID == srv {
			found = ex.Restore
		}
	}
	if found == nil || found.SnapshotID != "snap_old" {
		t.Fatalf("allow_older restore: %+v", found)
	}

	// the exec's host is lost → automatic re-placement is recovery and must
	// also use snap_old (newest committed save reachable), never 409
	execB := ex["id"].(string)
	epochB := ex["epoch"].(int64)
	if r := other.execStatus(execB, srv, epochB, "running"); r.Status != 204 {
		t.Fatalf("exec running %d %s", r.Status, r.Raw)
	}
	e.clk.advance(testTimings.LeaseTTLMs + 1000)
	e.reconcile() // lease expired → 'lost'; other isn't online yet
	e.clk.advance(1000)
	other.heartbeat(nil) // checks in after the loss: placeable again
	e.reconcile()
	ex = e.activeExec(srv)
	if ex == nil {
		t.Fatal("recovery produced no execution")
	}
	d, _ = other.heartbeat(nil)
	found = nil
	for _, ex := range d.Executions {
		if ex.ServerID == srv {
			found = ex.Restore
		}
	}
	if found == nil || found.SnapshotID != "snap_old" {
		t.Fatalf("recovery restore: %+v", found)
	}
}

func TestRecoveryWaitsForOfflineOnlySave(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	host, execID, epoch := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}

	const snapshotID = "snap_recovery"
	if r := host.createSnapshot(execID, srv, "dep_x", epoch, "scheduled", snapshotID, "cc"); r.Status != 201 {
		t.Fatalf("snapshot %d %s", r.Status, r.Raw)
	}
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`UPDATE snapshots SET state='committed', committed_at=? WHERE id=?`), e.clk.ms, snapshotID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`DELETE FROM snapshot_replicas WHERE snapshot_id=? AND node_id!=?`), snapshotID, host.nodeID); err != nil {
		t.Fatal(err)
	}

	e.clk.advance(testTimings.LeaseTTLMs + testTimings.OfflineAfterMs + 1000)
	other.heartbeat(nil)
	e.reconcile()
	if e.activeExec(srv) != nil {
		t.Fatal("recovery created an execution while the only committed save was offline")
	}
	var observed string
	if err := e.st.DB.Get(&observed, e.st.Rebind(
		`SELECT observed_state FROM servers WHERE id=?`), srv); err != nil {
		t.Fatal(err)
	}
	if observed != "recovering" {
		t.Fatalf("observed state = %q, want recovering", observed)
	}
	var eventData string
	if err := e.st.DB.Get(&eventData, e.st.Rebind(
		`SELECT data_json FROM events WHERE server_id=? AND type='server.save_unavailable' ORDER BY id DESC LIMIT 1`), srv); err != nil {
		t.Fatalf("save unavailable event: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(eventData), &data); err != nil {
		t.Fatalf("decode save unavailable event: %v", err)
	}
	if data["snapshot_id"] != snapshotID {
		t.Fatalf("save unavailable event snapshot_id = %v, want %s", data["snapshot_id"], snapshotID)
	}
	nodes, ok := data["nodes"].([]any)
	if !ok || len(nodes) != 1 || nodes[0] != host.nodeID {
		t.Fatalf("save unavailable event nodes = %v, want [%s]", data["nodes"], host.nodeID)
	}

	host.heartbeat(nil)
	e.reconcile()
	ex := e.activeExec(srv)
	if ex == nil {
		t.Fatal("recovery did not create an execution after the save host returned")
	}
	target := host
	switch ex["node"] {
	case host.nodeID:
	case other.nodeID:
		target = other
	default:
		t.Fatalf("recovery placed on unknown node %v", ex["node"])
	}
	d, _ := target.heartbeat(nil)
	var found *struct {
		SnapshotID    string   `json:"snapshot_id"`
		SourceNodeIDs []string `json:"source_node_ids"`
	}
	for _, execution := range d.Executions {
		if execution.ServerID == srv {
			found = execution.Restore
		}
	}
	if found == nil || found.SnapshotID != snapshotID {
		t.Fatalf("recovery restore: %+v, want %s", found, snapshotID)
	}
}

func TestCommitPolicyMinAndAnchor(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	c := e.newAgent("nodeC")
	// group requires anchor replica
	e.mustOK(e.do("PATCH", "/v1/groups/"+e.group, map[string]any{
		"settings": map[string]any{"require_anchor_for_commit": true},
	}, e.token))

	srv := e.createServer("testgame", "s1", map[string]any{
		"replication_factor": 3, "min_commit_replicas": 2,
	})
	hostAgent, execID, epA := e.startToRunning(srv, a, b, c)
	// anchor = first non-host agent; nonAnchor host=producer's replica is
	// already ready so an anchor that hosts wouldn't prove anything
	var anchorA, nonHost *agent
	for _, ag := range []*agent{a, b, c} {
		if ag == hostAgent {
			continue
		}
		if anchorA == nil {
			anchorA = ag
		} else {
			nonHost = ag
		}
	}
	e.mustOK(e.do("PATCH", "/v1/nodes/"+anchorA.nodeID, map[string]any{"anchor": true}, e.token))
	if r := hostAgent.createSnapshot(execID, srv, "dep_x", epA, "scheduled", "snap_p", "dd"); r.Status != 201 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	if r := nonHost.replicaReady("snap_p"); r.Status != 204 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	var st string
	if err := e.st.DB.Get(&st, `SELECT state FROM snapshots WHERE id='snap_p'`); err != nil {
		t.Fatal(err)
	}
	if st == "committed" {
		t.Fatal("committed without anchor replica")
	}
	if r := anchorA.replicaReady("snap_p"); r.Status != 204 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	if err := e.st.DB.Get(&st, `SELECT state FROM snapshots WHERE id='snap_p'`); err != nil {
		t.Fatal(err)
	}
	if st != "committed" {
		t.Fatalf("state=%s want committed", st)
	}
}

func TestSingleNodeCommitClamp(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	srv := e.createServer("testgame", "s1", map[string]any{
		"replication_factor": 5, "min_commit_replicas": 3,
	})
	_, execA, epA := e.startToRunning(srv, a)
	if r := a.createSnapshot(execA, srv, "dep_x", epA, "scheduled", "snap_c", "ee"); r.Status != 201 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	var st string
	if err := e.st.DB.Get(&st, `SELECT state FROM snapshots WHERE id='snap_c'`); err != nil {
		t.Fatal(err)
	}
	if st != "committed" {
		t.Fatalf("single-node clamp: state=%s", st)
	}
}

func TestAnchorsGetReplicationTasks(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	e.mustOK(e.do("PATCH", "/v1/nodes/"+b.nodeID, map[string]any{"anchor": true}, e.token))
	srv := e.createServer("testgame", "s1", map[string]any{"replication_factor": 2})
	hostAgent, execA, epA := e.startToRunning(srv, a, b)
	_ = execA
	if r := hostAgent.createSnapshot(e.activeExec(srv)["id"].(string), srv, "dep_x", epA, "scheduled", "snap_r", "ff"); r.Status != 201 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	// whichever non-producer agent is the anchor should see the task; if the
	// anchor IS the producer, the task goes to the other node — check both.
	da, _ := a.heartbeat(nil)
	db, _ := b.heartbeat(nil)
	tasks := append(append([]struct {
		SnapshotID string `json:"snapshot_id"`
		ServerID   string `json:"server_id"`
	}{}, da.ReplicationTasks...), db.ReplicationTasks...)
	var saw bool
	for _, rt := range tasks {
		if rt.SnapshotID == "snap_r" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("no replication task issued: a=%+v b=%+v", da.ReplicationTasks, db.ReplicationTasks)
	}
}

func TestMigrationEndToEnd(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "s1", nil)
	hostAgent, execA, epA := e.startToRunning(srv, a, b)
	var otherAgent *agent
	if hostAgent == a {
		otherAgent = b
	} else {
		otherAgent = a
	}
	target := otherAgent.nodeID

	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/move",
		map[string]any{"target_node_id": target}, e.token))
	e.reconcile()
	// host sees stop directive with migration reason
	d, _ := hostAgent.heartbeat(nil)
	var sawStop bool
	for _, ex := range d.Executions {
		if ex.Action == "stop" {
			sawStop = true
			if ex.StopReason != "migration" {
				t.Fatalf("stop_reason=%q", ex.StopReason)
			}
		}
	}
	if !sawStop {
		t.Fatalf("no stop directive: %+v", d.Executions)
	}
	// host produces final snapshot then reports stopped
	if r := hostAgent.createSnapshot(execA, srv, "dep_x", epA, "final", "snap_mig", "99"); r.Status != 201 {
		t.Fatalf("final snap: %d %s", r.Status, r.Raw)
	}
	if r := hostAgent.execStatus(execA, srv, epA, "stopped"); r.Status != 204 {
		t.Fatalf("stopped: %d %s", r.Status, r.Raw)
	}
	e.reconcile() // stopping → await_replication; replica assigned to target
	// target pulls snapshot: sees replication task, reports ready
	d, _ = otherAgent.heartbeat(nil)
	var task bool
	for _, rt := range d.ReplicationTasks {
		if rt.SnapshotID == "snap_mig" {
			task = true
		}
	}
	if !task {
		t.Fatalf("no replication task on target: %+v", d.ReplicationTasks)
	}
	if r := otherAgent.replicaReady("snap_mig"); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}
	e.reconcile() // await_replication → activating → done
	ex := e.activeExec(srv)
	if ex == nil || ex["node"] != target {
		t.Fatalf("no exec on target: %+v", ex)
	}
	// target's directive restores snap_mig
	d, _ = otherAgent.heartbeat(nil)
	for _, ed := range d.Executions {
		if ed.Restore == nil || ed.Restore.SnapshotID != "snap_mig" {
			t.Fatalf("restore: %+v", ed)
		}
	}
}

// TestWarmMigrationEndToEnd drives the start-first handoff for a handoff-
// capable driver (minecraft): source stays serving + frozen while the target
// pre-stages, then routes flip with a drain window and the source gets a
// 'handoff' stop.
func TestWarmMigrationEndToEnd(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	javaCaps := caps()
	javaCaps["runtimes"] = []string{"native", "java"}
	a.heartbeatCaps(nil, javaCaps)
	b.heartbeatCaps(nil, javaCaps)
	srv := e.createServer("minecraft", "s1", nil)
	hostAgent, execA, epA := e.startToRunning(srv, a, b)
	var otherAgent *agent
	if hostAgent == a {
		otherAgent = b
	} else {
		otherAgent = a
	}
	target := otherAgent.nodeID

	// moving to the current host is rejected (a warm 'incoming' exec would
	// restore over the live server dir)
	r := e.do("POST", "/v1/servers/"+srv+"/move",
		map[string]any{"target_node_id": hostAgent.nodeID}, e.token)
	if r.Status == 200 {
		t.Fatal("same-node move accepted")
	}

	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/move",
		map[string]any{"target_node_id": target}, e.token))

	// source is NOT stopped: it gets freeze=true + a migration snapshot request
	d, _ := hostAgent.heartbeat(nil)
	var sawFreeze bool
	for _, ex := range d.Executions {
		if ex.ExecutionID == execA {
			sawFreeze = ex.Freeze
			if ex.Action == "stop" {
				t.Fatalf("warm move stopped the source exec")
			}
		}
	}
	if !sawFreeze {
		t.Fatalf("source exec not frozen: %+v", d.Executions)
	}

	// source produces its migration snapshot under freeze
	if r := hostAgent.createSnapshot(execA, srv, "dep_x", epA, "migration", "snap_w", "77"); r.Status != 201 {
		t.Fatalf("migration snap: %d %s", r.Status, r.Raw)
	}
	e.reconcile() // stopping → await_replication, replica assigned to target
	d, _ = otherAgent.heartbeat(nil)
	var task bool
	for _, rt := range d.ReplicationTasks {
		if rt.SnapshotID == "snap_w" {
			task = true
		}
	}
	if !task {
		t.Fatalf("no replication task on target: %+v", d.ReplicationTasks)
	}
	if r := otherAgent.replicaReady("snap_w"); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}
	e.reconcile() // await_replication → activating; incoming exec on target

	// target's incoming exec restores snap_w but is not the serving exec yet
	if ex := e.activeExec(srv); ex == nil || ex["id"] != execA {
		t.Fatalf("active exec should still be the source: %+v", ex)
	}
	var execB string
	var epB int64
	d, _ = otherAgent.heartbeat(nil)
	for _, ed := range d.Executions {
		execB = ed.ExecutionID
		epB = ed.Epoch
		if ed.Restore == nil || ed.Restore.SnapshotID != "snap_w" {
			t.Fatalf("restore: %+v", ed)
		}
	}
	if execB == "" {
		t.Fatal("no incoming execution directive on target")
	}

	// target reports running → flip
	if r := otherAgent.execStatus(execB, srv, epB, "running"); r.Status != 204 {
		t.Fatalf("running: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	ex := e.activeExec(srv)
	if ex == nil || ex["id"] != execB {
		t.Fatalf("active exec should be the target's: %+v", ex)
	}

	// source gets a 'handoff' stop; routes carry the drain window
	d, _ = hostAgent.heartbeat(nil)
	var sawHandoff bool
	for _, ex := range d.Executions {
		if ex.ExecutionID == execA && ex.Action == "stop" && ex.StopReason == "handoff" {
			sawHandoff = true
		}
	}
	if !sawHandoff {
		t.Fatalf("no handoff stop on source: %+v", d.Executions)
	}
	var sawDrain bool
	for _, rt := range d.Routes {
		if rt.ServerID == srv && rt.DrainHostNodeId == hostAgent.nodeID &&
			rt.DrainEpoch == epA && rt.DrainUntilUnixMs > 0 &&
			rt.HostNodeId == target && rt.Epoch == epB {
			sawDrain = true
		}
	}
	if !sawDrain {
		t.Fatalf("routes missing drain window: %+v", d.Routes)
	}

	// source stops; migration is done
	if r := hostAgent.execStatus(execA, srv, epA, "stopped"); r.Status != 204 {
		t.Fatalf("stopped: %d %s", r.Status, r.Raw)
	}
	if got := e.observed(srv); got != "running" {
		t.Fatalf("observed=%q", got)
	}
}

func TestRestartKeepsState(t *testing.T) {
	dir := t.TempDir()
	clk := &fakeClock{ms: 1735689600000}
	st, err := store.Open("sqlite://"+dir+"/cp.db", clk)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	recon := reconciler.New(st, testTimings, log)
	_, pk, _ := ed25519.GenerateKey(rand.Reader)
	srv := &api.Server{Store: st, Auth: &auth.Local{Store: st, Policy: auth.SignupOpen},
		Cfg: api.Config{Timings: testTimings, Version: "test"}, Recon: recon, RelayKey: pk, Log: log}
	ts := httptest.NewServer(api.NewHandler(srv, nil))
	e := &env{t: t, clk: clk, st: st, recon: recon, srv: srv, http: ts}
	e.token = e.signup("a@b.c", "password123")
	e.group = e.createGroup("g")
	a := e.newAgent("n1")
	srvID := e.createServer("testgame", "s1", nil)
	e.startToRunning(srvID, a)
	execBefore := e.activeExec(srvID)["id"]

	// "restart": reopen same file
	ts.Close()
	_ = st.Close()
	st2, err := store.Open("sqlite://"+dir+"/cp.db", clk)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	recon2 := reconciler.New(st2, testTimings, log)
	srv2 := &api.Server{Store: st2, Auth: &auth.Local{Store: st2, Policy: auth.SignupOpen},
		Cfg: api.Config{Timings: testTimings, Version: "test"}, Recon: recon2, RelayKey: pk, Log: log}
	ts2 := httptest.NewServer(api.NewHandler(srv2, nil))
	defer ts2.Close()
	e.st, e.recon, e.srv, e.http = st2, recon2, srv2, ts2

	if ex := e.activeExec(srvID); ex == nil || ex["id"] != execBefore {
		t.Fatalf("execution lost across restart: %+v", ex)
	}
	// agent heartbeats still renew lease on the same epoch
	d, r := a.heartbeat(nil)
	if r.Status != 200 || len(d.Executions) != 1 {
		t.Fatalf("post-restart heartbeat: %d %+v", r.Status, d)
	}
}

func TestParallelStartsNoTwoActive(t *testing.T) {
	e := newEnv(t)
	e.newAgent("n1")
	e.newAgent("n2")
	srv := e.createServer("testgame", "s1", nil)
	done := make(chan int, 8)
	for i := 0; i < 8; i++ {
		go func() {
			r := e.do("POST", "/v1/servers/"+srv+"/start", map[string]any{}, e.token)
			done <- r.Status
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	e.reconcile()
	if n := e.activeExecCount(srv); n > 1 {
		t.Fatalf("%d active executions", n)
	}
}

func TestNoLeaseResurrection(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("n1")
	srv := e.createServer("testgame", "s1", nil)
	host, execID, epoch := e.startToRunning(srv, a)

	var leaseBefore int64
	if err := e.st.DB.Get(&leaseBefore, e.st.Rebind(
		`SELECT lease_expires_at FROM server_executions WHERE id=?`), execID); err != nil {
		t.Fatal(err)
	}

	// Lease expires; a late heartbeat arrives before the reconciler ticks.
	e.clk.advance(testTimings.LeaseTTLMs + 1)
	_, r := host.heartbeat([]map[string]any{
		{"execution_id": execID, "server_id": srv, "epoch": epoch, "state": "running"},
	})
	if r.Status != 200 {
		t.Fatalf("heartbeat: %d %s", r.Status, r.Raw)
	}
	var leaseAfter int64
	if err := e.st.DB.Get(&leaseAfter, e.st.Rebind(
		`SELECT lease_expires_at FROM server_executions WHERE id=? AND ended_at IS NULL`), execID); err != nil {
		t.Fatal(err)
	}
	if leaseAfter != leaseBefore {
		t.Fatalf("expired lease renewed: %d → %d", leaseBefore, leaseAfter)
	}
	// Directive still lists the exec until the reconciler reaps it — but the
	// lease stays expired, so the next pass ends it 'lost'.
	e.reconcile()
	ex := e.st.DB
	var endReason string
	if err := ex.Get(&endReason, e.st.Rebind(
		`SELECT end_reason FROM server_executions WHERE id=?`), execID); err != nil {
		t.Fatalf("execution not ended lost: %v", err)
	}
	if endReason != "lost" {
		t.Fatalf("end_reason=%s", endReason)
	}
}

func TestCrashLoopGuard(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("n1")
	b := e.newAgent("n2")
	srv := e.createServer("testgame", "s1", nil)
	host, execID, epoch := e.startToRunning(srv, a, b)

	// agent reports the run failed while desired is still 'running'
	if r := host.execStatus(execID, srv, epoch, "failed"); r.Status != 204 {
		t.Fatalf("failed report: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	if e.observed(srv) != "failed" {
		t.Fatalf("observed=%s", e.observed(srv))
	}
	var endReason string
	if err := e.st.DB.Get(&endReason, e.st.Rebind(
		`SELECT end_reason FROM server_executions WHERE id=?`), execID); err != nil {
		t.Fatal(err)
	}
	if endReason != "failed" {
		t.Fatalf("running failure end_reason=%q", endReason)
	}
	// several passes: never a new execution, and server.failed only once
	for i := 0; i < 3; i++ {
		e.reconcile()
	}
	if n := e.activeExecCount(srv); n != 0 {
		t.Fatalf("auto-reactivated after failure (%d active)", n)
	}
	var failedEvents int
	if err := e.st.DB.Get(&failedEvents, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.failed'`), srv); err != nil {
		t.Fatal(err)
	}
	if failedEvents != 1 {
		t.Fatalf("server.failed emitted %d times", failedEvents)
	}

	// explicit start clears the guard and activates normally
	r := e.do("POST", "/v1/servers/"+srv+"/start", map[string]any{}, e.token)
	e.mustOK(r)
	ex := e.activeExec(srv)
	if ex == nil || ex["id"] == execID {
		t.Fatalf("no new execution after explicit start: %+v", ex)
	}
	if ex["epoch"].(int64) != epoch+1 {
		t.Fatalf("epoch %d → %d", epoch, ex["epoch"])
	}
}

func TestRestoreFailureRetries(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srv := e.createServer("testgame", "restore-retry", map[string]any{
		"preferred_node_id":   a.nodeID,
		"replication_factor":  2,
		"min_commit_replicas": 1,
	})
	host, execID, epoch := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}
	const snapshotID = "snap_restore_retry"
	if r := host.createSnapshot(execID, srv, "dep_x", epoch, "final", snapshotID, "restore"); r.Status != 201 {
		t.Fatalf("create snapshot: %d %s", r.Status, r.Raw)
	}
	if r := other.replicaReady(snapshotID); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}

	e.clk.advance(testTimings.LeaseTTLMs + testTimings.OfflineAfterMs + 1000)
	other.heartbeat(nil)
	e.reconcile()
	first := e.activeExec(srv)
	if first == nil || first["node"] != other.nodeID {
		t.Fatalf("no recovery execution on online node: %+v", first)
	}

	reportRestoreFailure := func() string {
		e.t.Helper()
		active := e.activeExec(srv)
		if active == nil || active["node"] != other.nodeID {
			e.t.Fatalf("no recovery execution to fail: %+v", active)
		}
		recoveryID := active["id"].(string)
		recoveryEpoch := active["epoch"].(int64)
		d, r := other.heartbeat(nil)
		if r.Status != 200 {
			e.t.Fatalf("recovery heartbeat: %d %s", r.Status, r.Raw)
		}
		foundRestore := false
		for _, directive := range d.Executions {
			if directive.ExecutionID == recoveryID && directive.Restore != nil &&
				directive.Restore.SnapshotID == snapshotID {
				foundRestore = true
			}
		}
		if !foundRestore {
			e.t.Fatalf("recovery execution %s did not restore %s: %+v", recoveryID, snapshotID, d.Executions)
		}
		if r := other.execStatus(recoveryID, srv, recoveryEpoch, "restoring"); r.Status != 204 {
			e.t.Fatalf("restoring report: %d %s", r.Status, r.Raw)
		}
		if r := other.execStatusWithMessage(recoveryID, srv, recoveryEpoch, "failed", "manifest fetch failed"); r.Status != 204 {
			e.t.Fatalf("restore failed report: %d %s", r.Status, r.Raw)
		}
		return recoveryID
	}

	firstFailedID := reportRestoreFailure()
	e.reconcile()
	if got := e.observed(srv); got != "recovering" {
		t.Fatalf("observed after first restore failure=%q", got)
	}
	if e.activeExec(srv) != nil {
		t.Fatal("recovery retried before the backoff elapsed")
	}
	var endReason string
	if err := e.st.DB.Get(&endReason, e.st.Rebind(
		`SELECT end_reason FROM server_executions WHERE id=?`), firstFailedID); err != nil {
		t.Fatal(err)
	}
	if endReason != "restore_failed" {
		t.Fatalf("restore failure end_reason=%q", endReason)
	}
	var eventCount int
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.restore_failed'`), srv); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("server.restore_failed event count=%d", eventCount)
	}
	var eventData string
	if err := e.st.DB.Get(&eventData, e.st.Rebind(
		`SELECT data_json FROM events WHERE server_id=? AND type='server.restore_failed' ORDER BY id DESC LIMIT 1`), srv); err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(eventData), &data); err != nil {
		t.Fatal(err)
	}
	if data["execution_id"] != firstFailedID || data["message"] != "manifest fetch failed" {
		t.Fatalf("restore failure event data=%+v", data)
	}
	if data["epoch"] != float64(first["epoch"].(int64)) {
		t.Fatalf("restore failure event epoch=%v", data["epoch"])
	}

	e.clk.advance(9999)
	other.heartbeat(nil)
	e.reconcile()
	if e.activeExec(srv) != nil {
		t.Fatal("recovery retried before 10 seconds")
	}
	e.clk.advance(1)
	other.heartbeat(nil)
	e.reconcile()
	if e.activeExec(srv) == nil {
		t.Fatal("recovery did not retry after 10 seconds")
	}

	reportRestoreFailure()
	e.reconcile()
	if e.observed(srv) != "recovering" || e.activeExec(srv) != nil {
		t.Fatalf("state after second restore failure: observed=%s active=%+v", e.observed(srv), e.activeExec(srv))
	}
	e.clk.advance(10_000)
	other.heartbeat(nil)
	e.reconcile()
	if e.activeExec(srv) == nil {
		t.Fatal("third recovery execution was not created")
	}

	reportRestoreFailure()
	e.reconcile()
	if e.observed(srv) != "failed" {
		t.Fatalf("observed after three restore failures=%q", e.observed(srv))
	}
	if e.activeExec(srv) != nil {
		t.Fatal("recovery continued after three restore failures")
	}
	e.clk.advance(60_000)
	other.heartbeat(nil)
	e.reconcile()
	if e.activeExec(srv) != nil || e.observed(srv) != "failed" {
		t.Fatalf("server retried after restore failure limit: observed=%s active=%+v", e.observed(srv), e.activeExec(srv))
	}
	if err := e.st.DB.Get(&eventCount, e.st.Rebind(
		`SELECT COUNT(*) FROM events WHERE server_id=? AND type='server.restore_failed'`), srv); err != nil {
		t.Fatal(err)
	}
	if eventCount != 3 {
		t.Fatalf("server.restore_failed event count=%d, want 3", eventCount)
	}
}

func TestFailedExecDoesNotBlockLostRecovery(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("n1")
	b := e.newAgent("n2")
	srv := e.createServer("testgame", "s1", nil)
	host, execID, _ := e.startToRunning(srv, a, b)
	other := a
	if host == a {
		other = b
	}

	// lease expiry (lost) still triggers automatic recovery
	e.clk.advance(testTimings.LeaseTTLMs + testTimings.OfflineAfterMs + 1000)
	other.heartbeat(nil)
	e.reconcile()
	ex := e.activeExec(srv)
	if ex == nil || ex["id"] == execID || ex["node"] == host.nodeID {
		t.Fatalf("no automatic recovery after lost lease: %+v", ex)
	}
}

// ---- cookie sessions + CSRF ----

// rawDo performs a request with explicit headers/cookies and returns the
// raw response so cookie headers can be inspected.
func (e *env) rawDo(method, path string, body []byte, headers map[string]string, cookies ...*http.Cookie) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.http.URL+path, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

func sessionCookie(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == "varde_session" {
			return c
		}
	}
	t.Fatalf("no varde_session cookie set")
	return nil
}

func TestCookieSession(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/v1/auth/signup", map[string]any{
		"email": "cookie@example.com", "password": "pw123456!", "display_name": "c",
	}, "")
	login, _ := json.Marshal(map[string]any{"email": "cookie@example.com", "password": "pw123456!"})
	resp := e.rawDo("POST", "/v1/auth/login", login, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	c := sessionCookie(t, resp)
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge <= 0 {
		t.Fatalf("bad cookie attrs: %+v", c)
	}
	// cookie works for auth
	if r := e.rawDo("GET", "/v1/me", nil, nil, c); r.StatusCode != 200 {
		t.Fatalf("cookie /me: %d", r.StatusCode)
	}
	// logout clears the cookie and revokes the session
	resp = e.rawDo("POST", "/v1/auth/logout", nil,
		map[string]string{"Origin": e.http.URL}, c)
	if resp.StatusCode != 204 {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if c2 := sessionCookie(t, resp); c2.MaxAge >= 0 {
		t.Fatalf("logout cookie not cleared: %+v", c2)
	}
	if r := e.rawDo("GET", "/v1/me", nil, nil, c); r.StatusCode != 401 {
		t.Fatalf("revoked session still works: %d", r.StatusCode)
	}
}

func TestCSRFGuardSiblingOrigins(t *testing.T) {
	e := newEnv(t)
	e.srv.Cfg.PublicURL = "https://cp.varde.games"
	cookie := &http.Cookie{Name: "varde_session", Value: e.token}
	body := []byte(`{"name":"origin-guard-probe"}`)
	for _, origin := range []string{"https://srv-example.play.varde.games", "https://varde.games", "https://cp.varde.games.evil.test", "null"} {
		resp := e.rawDo("POST", "/v1/groups", body, map[string]string{
			"Origin": origin, "Referer": "https://cp.varde.games/groups",
			"Content-Type": "text/plain", "Sec-Fetch-Site": "same-site",
			"Authorization": "Bearer " + e.token,
		}, cookie)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("cookie mutation Origin=%q: got %d, want 403", origin, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
	resp := e.rawDo("POST", "/v1/groups", body, map[string]string{"Origin": "https://cp.varde.games"}, cookie)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("cookie mutation with CP Origin: got %d, want 201", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestCSRFGuard(t *testing.T) {
	e := newEnv(t)
	r := e.do("POST", "/v1/auth/signup", map[string]any{
		"email": "csrf@example.com", "password": "pw123456!", "display_name": "c",
	}, "")
	token := r.Body["token"].(string)
	c := &http.Cookie{Name: "varde_session", Value: token}
	body, _ := json.Marshal(map[string]any{"name": "g2"})

	// cookie + matching Origin (request's own host) passes
	if resp := e.rawDo("POST", "/v1/groups", body,
		map[string]string{"Origin": e.http.URL}, c); resp.StatusCode != 201 {
		t.Fatalf("cookie+matching origin: %d", resp.StatusCode)
	}
	// cookie + foreign Origin rejected
	if resp := e.rawDo("POST", "/v1/groups", body,
		map[string]string{"Origin": "https://evil.example"}, c); resp.StatusCode != 403 {
		t.Fatalf("cookie+foreign origin: %d", resp.StatusCode)
	}
	// cookie + no Origin/Referer rejected
	if resp := e.rawDo("POST", "/v1/groups", body, nil, c); resp.StatusCode != 403 {
		t.Fatalf("cookie+no origin: %d", resp.StatusCode)
	}
	// Referer fallback passes
	if resp := e.rawDo("POST", "/v1/groups", body,
		map[string]string{"Referer": e.http.URL + "/groups"}, c); resp.StatusCode != 201 {
		t.Fatalf("cookie+matching referer: %d", resp.StatusCode)
	}
	// bearer + no Origin passes (CSRF only applies to cookie sessions)
	if resp := e.rawDo("POST", "/v1/groups", body,
		map[string]string{"Authorization": "Bearer " + token}); resp.StatusCode != 201 {
		t.Fatalf("bearer+no origin: %d", resp.StatusCode)
	}
	// cookie + matching public-url Origin passes even when host differs
	e.srv.Cfg.PublicURL = "https://varde.example.com"
	if resp := e.rawDo("POST", "/v1/groups", body,
		map[string]string{"Origin": "https://varde.example.com"}, c); resp.StatusCode != 201 {
		t.Fatalf("cookie+public-url origin: %d", resp.StatusCode)
	}
}

// heartbeatWithMesh reports mesh peers as part of the heartbeat body.
func (a *agent) heartbeatWithMesh(peers []map[string]any) apiResp {
	a.e.t.Helper()
	body := map[string]any{
		"capabilities": caps(), "executions": []any{},
		"mesh": map[string]any{"peers": peers},
	}
	raw, _ := json.Marshal(body)
	return a.signedDo("POST", "/v1/agent/heartbeat", raw, 0, nil)
}

func TestNodeConnections(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("node-a")
	b := e.newAgent("node-b")
	// name the nodes so connections can resolve names
	e.mustOK(e.do("PATCH", "/v1/nodes/"+a.nodeID, map[string]any{"name": "alpha"}, e.token))
	e.mustOK(e.do("PATCH", "/v1/nodes/"+b.nodeID, map[string]any{"name": "beta"}, e.token))

	a.heartbeatWithMesh([]map[string]any{
		{"node_id": b.nodeID, "path": "direct", "rtt_us": 1234},
		{"node_id": "node_not_in_group", "path": "relayed", "rtt_us": 9},
	})
	e.clk.advance(1000)
	a.heartbeatWithMesh([]map[string]any{
		{"node_id": b.nodeID, "path": "direct", "rtt_us": 1234},
		{"node_id": "node_not_in_group", "path": "relayed", "rtt_us": 9},
	})

	check := func(m map[string]any, where string) {
		conns, _ := m["connections"].([]any)
		if len(conns) != 1 {
			t.Fatalf("%s: expected 1 connection, got %v", where, m["connections"])
		}
		c := conns[0].(map[string]any)
		if c["node_id"] != b.nodeID || c["name"] != "beta" || c["path"] != "direct" || c["rtt_us"] != 1234.0 {
			t.Fatalf("%s: bad connection %+v", where, c)
		}
	}
	check(e.mustOK(e.do("GET", "/v1/nodes/"+a.nodeID, nil, e.token)), "GET node")
	list := e.mustOK(e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, e.token))
	found := false
	for _, n := range list["nodes"].([]any) {
		nm := n.(map[string]any)
		switch nm["id"] {
		case a.nodeID:
			found = true
			check(nm, "list nodes")
		case b.nodeID:
			if conns, _ := nm["connections"].([]any); len(conns) != 0 {
				t.Fatalf("node b should have empty connections, got %v", conns)
			}
		}
	}
	if !found {
		t.Fatal("node a not in list")
	}
}

// An admin must not mint owner invites — that would let them promote
// themselves. Owners (and operators) still can.
func TestOwnerInviteRequiresOwner(t *testing.T) {
	e := newEnv(t)
	adminTok := e.signup("admin@example.com", "password123")
	admin, err := e.st.UserByEmail(context.Background(), "admin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddMember(context.Background(), e.group, admin.ID, "admin", e.clk.ms); err != nil {
		t.Fatal(err)
	}
	r := e.do("POST", "/v1/groups/"+e.group+"/invites",
		map[string]any{"role": "owner"}, adminTok)
	if r.Status != 403 {
		t.Fatalf("admin creating owner invite: want 403, got %d %s", r.Status, r.Raw)
	}
	// member invites are still fine for admins
	e.mustOK(e.do("POST", "/v1/groups/"+e.group+"/invites",
		map[string]any{"role": "member"}, adminTok))
	// and the group owner can still create owner invites
	e.mustOK(e.do("POST", "/v1/groups/"+e.group+"/invites",
		map[string]any{"role": "owner"}, e.token))
}

// Node settings can only be changed by the node's owner (the user whose
// enrollment created it), an admin/owner of the group, or an operator.
func TestUpdateNodeRequiresOwnership(t *testing.T) {
	e := newEnv(t)
	memberTok := e.signup("member@example.com", "password123")
	member, err := e.st.UserByEmail(context.Background(), "member@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddMember(context.Background(), e.group, member.ID, "member", e.clk.ms); err != nil {
		t.Fatal(err)
	}
	adminTok := e.signup("admin@example.com", "password123")
	admin, err := e.st.UserByEmail(context.Background(), "admin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddMember(context.Background(), e.group, admin.ID, "admin", e.clk.ms); err != nil {
		t.Fatal(err)
	}

	// a node enrolled via the operator's token is owned by the operator
	a := e.newAgent("owned")
	var owner sql.NullString
	if err := e.st.DB.GetContext(context.Background(), &owner, e.st.Rebind(
		`SELECT owner_user_id FROM nodes WHERE id=?`), a.nodeID); err != nil {
		t.Fatal(err)
	}
	if !owner.Valid {
		t.Fatal("enrolled node has NULL owner_user_id")
	}

	// a plain member cannot change someone else's node
	r := e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"name": "renamed"}, memberTok)
	if r.Status != 403 {
		t.Fatalf("member updating other's node: want 403, got %d %s", r.Status, r.Raw)
	}
	// an admin can
	e.mustOK(e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"name": "renamed"}, adminTok))
	// and so can the owner (the operator user here)
	e.mustOK(e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"name": "renamed-again"}, e.token))

	// a member-owned node: hand the member ownership directly
	if _, err := e.st.DB.ExecContext(context.Background(), e.st.Rebind(
		`UPDATE nodes SET owner_user_id=? WHERE id=?`), member.ID, a.nodeID); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"hosting_enabled": false}, memberTok))

	// a node with NULL owner is admin-only
	if _, err := e.st.DB.ExecContext(context.Background(), e.st.Rebind(
		`UPDATE nodes SET owner_user_id=NULL WHERE id=?`), a.nodeID); err != nil {
		t.Fatal(err)
	}
	r = e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"name": "nope"}, memberTok)
	if r.Status != 403 {
		t.Fatalf("member updating ownerless node: want 403, got %d %s", r.Status, r.Raw)
	}
	e.mustOK(e.do("PATCH", "/v1/nodes/"+a.nodeID,
		map[string]any{"name": "yep"}, adminTok))
}

// /logs?execution_id= must not leak executions from other servers.
func TestServerLogsRejectsForeignExecution(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	srvA := e.createServer("testgame", "a", nil)
	srvB := e.createServer("testgame", "b", nil)
	_, execA, _ := e.startToRunning(srvA, a, b)
	_, _, _ = e.startToRunning(srvB, a, b)

	r := e.do("GET", "/v1/servers/"+srvB+"/logs?execution_id="+execA, nil, e.token)
	if r.Status != 404 {
		t.Fatalf("foreign execution: want 404, got %d %s", r.Status, r.Raw)
	}
	r = e.do("GET", "/v1/servers/"+srvA+"/logs?execution_id="+execA, nil, e.token)
	if r.Status != 200 {
		t.Fatalf("own execution: want 200, got %d %s", r.Status, r.Raw)
	}
	r = e.do("GET", "/v1/servers/"+srvA+"/logs?execution_id=exec_nonexistent", nil, e.token)
	if r.Status != 404 {
		t.Fatalf("nonexistent execution: want 404, got %d %s", r.Status, r.Raw)
	}
}

// A replica-ready report is only accepted from a node the CP assigned the
// snapshot to (or the node that produced it). Anything else gets a 409 and
// changes nothing.
func TestReplicaReadyRequiresAssignment(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	c := e.newAgent("nodeC")
	srv := e.createServer("testgame", "s1", nil)
	host, execA, epA := e.startToRunning(srv, a, b, c)
	var others []*agent
	for _, n := range []*agent{a, b, c} {
		if n != host {
			others = append(others, n)
		}
	}
	outsider, assigned := others[0], others[1]
	if r := host.createSnapshot(execA, srv, "dep_x", epA, "final", "snap_x", "aa"); r.Status != 201 {
		t.Fatalf("snap %d %s", r.Status, r.Raw)
	}
	// remove the outsider's replica row entirely — it was never assigned
	if _, err := e.st.DB.Exec(e.st.Rebind(
		`DELETE FROM snapshot_replicas WHERE snapshot_id='snap_x' AND node_id=?`), outsider.nodeID); err != nil {
		t.Fatal(err)
	}
	if r := outsider.replicaReady("snap_x"); r.Status != 409 {
		t.Fatalf("unassigned replica ready: want 409, got %d %s", r.Status, r.Raw)
	}
	var state string
	if err := e.st.DB.Get(&state, e.st.Rebind(
		`SELECT state FROM snapshots WHERE id='snap_x'`)); err != nil {
		t.Fatal(err)
	}
	if state == "committed" {
		t.Fatal("unassigned ready report committed the snapshot")
	}
	// an assigned node can still report ready
	if r := assigned.replicaReady("snap_x"); r.Status != 204 {
		t.Fatalf("assigned replica ready: want 204, got %d %s", r.Status, r.Raw)
	}
}

// If the incoming execution dies before it reaches 'running', the warm
// migration fails and the source is unfrozen and keeps serving.
func TestWarmMigrationAbortsWhenTargetFails(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	javaCaps := caps()
	javaCaps["runtimes"] = []string{"native", "java"}
	a.heartbeatCaps(nil, javaCaps)
	b.heartbeatCaps(nil, javaCaps)
	srv := e.createServer("minecraft", "s1", nil)
	hostAgent, execA, epA := e.startToRunning(srv, a, b)
	var otherAgent *agent
	if hostAgent == a {
		otherAgent = b
	} else {
		otherAgent = a
	}

	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/move",
		map[string]any{"target_node_id": otherAgent.nodeID}, e.token))
	if r := hostAgent.createSnapshot(execA, srv, "dep_x", epA, "migration", "snap_w", "77"); r.Status != 201 {
		t.Fatalf("migration snap: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	if r := otherAgent.replicaReady("snap_w"); r.Status != 204 {
		t.Fatalf("replica ready: %d %s", r.Status, r.Raw)
	}
	e.reconcile() // activating; incoming exec on target
	d, _ := otherAgent.heartbeat(nil)
	var execB string
	var epB int64
	for _, ed := range d.Executions {
		execB, epB = ed.ExecutionID, ed.Epoch
	}

	// the incoming exec dies before serving → migration fails
	if r := otherAgent.execStatus(execB, srv, epB, "failed"); r.Status != 204 {
		t.Fatalf("failed report: %d %s", r.Status, r.Raw)
	}
	e.reconcile()
	var mstate string
	if err := e.st.DB.Get(&mstate, e.st.Rebind(
		`SELECT state FROM migrations WHERE server_id=?`), srv); err != nil {
		t.Fatalf("migration row: %v", err)
	}
	if mstate != "failed" {
		t.Fatalf("migration state=%q", mstate)
	}
	if ex := e.activeExec(srv); ex == nil || ex["id"] != execA {
		t.Fatalf("source should keep serving: %+v", ex)
	}

	// source is unfrozen again on its next heartbeat
	d, _ = hostAgent.heartbeat(nil)
	for _, ex := range d.Executions {
		if ex.ExecutionID == execA {
			if ex.Freeze {
				t.Fatalf("source still frozen after abort")
			}
			if ex.Action == "stop" {
				t.Fatalf("aborted warm move stopped the source")
			}
		}
	}
}

// A warm migration that stalls mid-staging is failed after its deadline;
// the source unfreezes and keeps serving.
func TestWarmMigrationTimesOut(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent("nodeA")
	b := e.newAgent("nodeB")
	javaCaps := caps()
	javaCaps["runtimes"] = []string{"native", "java"}
	a.heartbeatCaps(nil, javaCaps)
	b.heartbeatCaps(nil, javaCaps)
	srv := e.createServer("minecraft", "s1", nil)
	hostAgent, execA, _ := e.startToRunning(srv, a, b)
	var otherAgent *agent
	if hostAgent == a {
		otherAgent = b
	} else {
		otherAgent = a
	}

	e.mustOK(e.do("POST", "/v1/servers/"+srv+"/move",
		map[string]any{"target_node_id": otherAgent.nodeID}, e.token))
	// no migration snapshot ever arrives; the deadline elapses
	e.clk.advance(10*60*1000 + 1)
	e.reconcile()
	var mstate string
	if err := e.st.DB.Get(&mstate, e.st.Rebind(
		`SELECT state FROM migrations WHERE server_id=?`), srv); err != nil {
		t.Fatalf("migration row: %v", err)
	}
	if mstate != "failed" {
		t.Fatalf("migration state=%q", mstate)
	}
	d, _ := hostAgent.heartbeat(nil)
	for _, ex := range d.Executions {
		if ex.ExecutionID == execA && (ex.Freeze || ex.Action == "stop") {
			t.Fatalf("stalled warm move should unfreeze source: %+v", ex)
		}
	}
}

// ---- federation (/v1/auth/external) ----

func mintFedToken(t *testing.T, secret, iss, aud, sub, email string, exp time.Time) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":   iss,
		"aud":   aud,
		"sub":   sub,
		"email": email,
		"name":  "Fed User",
		"iat":   time.Now().Unix(),
		"exp":   exp.Unix(),
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestExternalLogin(t *testing.T) {
	e := newEnv(t)
	// local mode: the endpoint is absent
	if r := e.do("POST", "/v1/auth/external", map[string]any{"token": "x"}, ""); r.Status != 404 {
		t.Fatalf("local mode external login: want 404, got %d %s", r.Status, r.Raw)
	}

	fed, err := auth.NewFederation(e.srv.Auth, "test-fed-secret")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Federation = fed
	exp := time.Now().Add(5 * time.Minute)

	tok := mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_1", "fed@example.com", exp)
	r := e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, "")
	b := e.mustOK(r)
	session := b["token"].(string)
	if session == "" {
		t.Fatal("no session token")
	}
	me := e.mustOK(e.do("GET", "/v1/me", nil, session))
	if me["user"].(map[string]any)["email"] != "fed@example.com" {
		t.Fatalf("me: %s", me)
	}
	// upsert: a second login reuses the same CP user
	first := me["user"].(map[string]any)["id"]
	r = e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, "")
	b = e.mustOK(r)
	me2 := e.mustOK(e.do("GET", "/v1/me", nil, b["token"].(string)))
	if me2["user"].(map[string]any)["id"] != first {
		t.Fatal("repeat login created a second user")
	}

	// wrong secret / issuer / audience / expired all rejected
	for _, bad := range []string{
		mintFedToken(t, "other-secret", "https://varde.games", "cp.varde.games", "wuser_2", "a@b.c", exp),
		mintFedToken(t, "test-fed-secret", "https://evil.example", "cp.varde.games", "wuser_2", "a@b.c", exp),
		mintFedToken(t, "test-fed-secret", "https://varde.games", "other-cp", "wuser_2", "a@b.c", exp),
		mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games", "wuser_2", "a@b.c", time.Now().Add(-time.Minute)),
		mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games", "wuser_2", "a@b.c", time.Now().Add(time.Hour)),
	} {
		if r := e.do("POST", "/v1/auth/external", map[string]any{"token": bad}, ""); r.Status != 401 {
			t.Fatalf("bad token accepted: %d %s", r.Status, r.Raw)
		}
	}

	// Email collision rebinding only applies to rows already bound to a
	// site identity: bound rows come from verified site tokens, so a new
	// sub + matching email is a recreated site identity reclaiming its
	// account.
	tok = mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_9", "rebind@example.com", exp)
	r = e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, "")
	b = e.mustOK(r)
	boundMe := e.mustOK(e.do("GET", "/v1/me", nil, b["token"].(string)))
	boundID := boundMe["user"].(map[string]any)["id"]

	// a recreated site identity (new sub, same email) rebinds the same
	// account instead of creating a second one
	tok = mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_99", "rebind@example.com", exp)
	r = e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, "")
	b = e.mustOK(r)
	reboundMe := e.mustOK(e.do("GET", "/v1/me", nil, b["token"].(string)))
	if reboundMe["user"].(map[string]any)["id"] != boundID {
		t.Fatal("rebound identity did not reach the same account")
	}

	// An unbound row (created before federation existed — no
	// website_user_id) can never be claimed by a token: its email was
	// never verified. The e.token bootstrap user is unbound; a token on
	// its email must conflict, not rebind.
	tok = mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_7", "op@example.com", exp)
	if r := e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, ""); r.Status != 409 {
		t.Fatalf("unbound email collision: want 409, got %d %s", r.Status, r.Raw)
	}

	// local signup/login are disabled in federated mode
	if r := e.do("POST", "/v1/auth/signup", map[string]any{
		"email": "new@example.com", "password": "password123"}, ""); r.Status != 404 {
		t.Fatalf("federated signup: want 404, got %d %s", r.Status, r.Raw)
	}
	if r := e.do("POST", "/v1/auth/login", map[string]any{
		"email": "op@example.com", "password": "password123"}, ""); r.Status != 404 {
		t.Fatalf("federated login: want 404, got %d %s", r.Status, r.Raw)
	}
}

// The first federated user gets operator, same as the first local signup.
func TestExternalLoginFirstUserIsOperator(t *testing.T) {
	e := newBareEnv(t)
	fed, err := auth.NewFederation(e.srv.Auth, "test-fed-secret")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Federation = fed
	tok := mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_1", "first@example.com", time.Now().Add(5*time.Minute))
	b := e.mustOK(e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, ""))
	if b["user"].(map[string]any)["is_operator"] != true {
		t.Fatalf("first federated user not operator: %s", b)
	}
	// second user is not
	tok = mintFedToken(t, "test-fed-secret", "https://varde.games", "cp.varde.games",
		"wuser_2", "second@example.com", time.Now().Add(5*time.Minute))
	b = e.mustOK(e.do("POST", "/v1/auth/external", map[string]any{"token": tok}, ""))
	if b["user"].(map[string]any)["is_operator"] != false {
		t.Fatalf("second federated user unexpectedly operator: %s", b)
	}
}

func TestFederatedState(t *testing.T) {
	e := newEnv(t)

	state := func(cookies ...string) map[string]any {
		req, _ := http.NewRequest("GET", e.http.URL+"/v1/federated/state", nil)
		for _, c := range cookies {
			req.Header.Add("Cookie", c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("federated/state: %d %s", resp.StatusCode, raw)
		}
		_ = json.Unmarshal(raw, &out)
		return out
	}

	// local mode: federation off regardless of cookies
	if s := state("__Secure-varde.session_token=abc"); s["enabled"] != false {
		t.Fatalf("local mode should report enabled=false: %v", s)
	}

	fed, err := auth.NewFederation(e.srv.Auth, "test-fed-secret")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Federation = fed

	// a domain-wide site session cookie is sniffed by name suffix, value opaque
	for _, c := range []string{
		"__Secure-varde.session_token=abc",
		"varde.session_token=abc",
		"unrelated=1; __Secure-varde.session_token=abc",
	} {
		if s := state(c); s["enabled"] != true || s["site_session"] != true {
			t.Fatalf("cookie %q: want enabled+site_session, got %v", c, s)
		}
	}
	if s := state("unrelated=1"); s["site_session"] != false {
		t.Fatalf("no site cookie should report site_session=false: %v", s)
	}
}

// ---- service tokens (machine-to-machine) ----

func mustServiceToken(t *testing.T, e *env, name string, scopes []string) string {
	t.Helper()
	secret, err := enroll.ServiceToken()
	if err != nil {
		t.Fatal(err)
	}
	scopeJSON, _ := json.Marshal(scopes)
	st := &store.ServiceToken{
		ID: "svt_" + name, Name: name, TokenHash: enroll.Hash(secret),
		ScopesJSON: string(scopeJSON), CreatedAt: e.st.NowMs(),
	}
	if err := e.st.CreateServiceToken(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	return secret
}

// A service token with enroll+nodes scopes can mint anchor enrollment tokens
// and read/delete nodes on groups it has no membership in; everything else
// stays unauthorized.
func TestServiceTokenScopedAccess(t *testing.T) {
	e := newEnv(t)
	secret := mustServiceToken(t, e, "provisioner", []string{"enroll", "nodes"})

	r := e.do("POST", "/v1/groups/"+e.group+"/enrollment-tokens",
		map[string]any{"anchor": true, "max_uses": 1}, secret)
	if r.Status != 201 {
		t.Fatalf("service create enrollment token: %d %s", r.Status, r.Raw)
	}
	if r.Body["anchor"] != true || r.Body["token"] == "" {
		t.Fatalf("bad enrollment token body: %s", r.Raw)
	}
	tokID := r.Body["id"].(string)

	if r := e.do("GET", "/v1/groups/"+e.group+"/enrollment-tokens", nil, secret); r.Status != 200 {
		t.Fatalf("service list enrollment tokens: %d %s", r.Status, r.Raw)
	}
	if r := e.do("DELETE", "/v1/groups/"+e.group+"/enrollment-tokens/"+tokID, nil, secret); r.Status != 204 {
		t.Fatalf("service delete enrollment token: %d %s", r.Status, r.Raw)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, secret); r.Status != 200 {
		t.Fatalf("service list nodes: %d %s", r.Status, r.Raw)
	}

	// Out of scope: anything outside enroll/nodes stays unauthorized.
	for _, path := range []string{"/v1/groups/" + e.group, "/v1/groups/" + e.group + "/servers"} {
		if r := e.do("GET", path, nil, secret); r.Status == 200 {
			t.Fatalf("service token reached %s without scope", path)
		}
	}

	// The audit trail records the service principal, not a user.
	var actorType, actorID string
	row := e.st.DB.QueryRowxContext(context.Background(),
		`SELECT actor_type, actor_id FROM audit_log WHERE action='enrollment_token.create' ORDER BY rowid DESC LIMIT 1`)
	if err := row.Scan(&actorType, &actorID); err != nil {
		t.Fatal(err)
	}
	if actorType != "system" || actorID != "service:provisioner" {
		t.Fatalf("audit actor = %s/%s, want system/service:provisioner", actorType, actorID)
	}
}

// A token bound to other groups may not act in this group, and the members
// scope gates the members list the same way enroll/nodes gate their handlers.
func TestServiceTokenGroupBindingAndMembers(t *testing.T) {
	e := newEnv(t)
	bound := mustServiceToken(t, e, "bound", []string{"enroll", "nodes", "members"})
	if _, err := e.st.DB.ExecContext(context.Background(),
		`UPDATE service_tokens SET group_ids='["grp_other"]' WHERE id='svt_bound'`); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, bound); r.Status != 403 {
		t.Fatalf("group-bound token reached nodes: %d, want 403", r.Status)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/members", nil, bound); r.Status != 403 {
		t.Fatalf("group-bound token reached members: %d, want 403", r.Status)
	}

	unbound := mustServiceToken(t, e, "unbound", []string{"members"})
	if r := e.do("GET", "/v1/groups/"+e.group+"/members", nil, unbound); r.Status != 200 {
		t.Fatalf("members scope list: %d %s", r.Status, r.Raw)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, unbound); r.Status != 403 {
		t.Fatalf("members-only token reached nodes: %d, want 403", r.Status)
	}
}

// A token without the needed scope gets 403; unknown and revoked tokens 401.
func TestServiceTokenDeniedAndRevoked(t *testing.T) {
	e := newEnv(t)
	narrow := mustServiceToken(t, e, "narrow", []string{"enroll"})

	if r := e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, narrow); r.Status != 403 {
		t.Fatalf("nodes list without nodes scope: %d, want 403", r.Status)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/nodes", nil, "vst_unknownsecret"); r.Status != 401 {
		t.Fatalf("unknown token: %d, want 401", r.Status)
	}
	if err := e.st.RevokeServiceToken(context.Background(), "svt_narrow"); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/groups/"+e.group+"/enrollment-tokens", nil, narrow); r.Status != 401 {
		t.Fatalf("revoked token: %d, want 401", r.Status)
	}
}
