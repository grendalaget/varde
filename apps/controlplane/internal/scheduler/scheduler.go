// Package scheduler is a pure, deterministic placement function. Same input
// always produces the same output; ties break on node_id. Reasons are stored
// in placement_json and shown to users as "Why".
package scheduler

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// ServerView is what Place needs to know about the server.
type ServerView struct {
	ID              string
	GameID          string
	PreferredNodeID string
}

// GameView describes the catalog entry for the server's game. A nil OS slice
// is unrestricted; a non-nil empty slice means no OS is eligible.
type GameView struct {
	ExcludeAnchors bool
	ID             string
	MinMemoryMB    int64
	MinDiskMB      int64
	SteamApp       int64 // installed app is preferred; otherwise runtimes provision it
	OS             []string
	Arch           []string
	Runtimes       []string
}

// NodeView is what Place needs to know about a candidate node.
type NodeView struct {
	ID                string
	Name              string // shown in reasons; ID when empty
	Online            bool
	Draining          bool // agent is draining executions on shutdown
	AdminState        string
	HostingEnabled    bool
	Anchor            bool
	Priority          int64 // 0–100
	OS                string
	Arch              string
	Drivers           []string
	Runtimes          []string
	CachedDeployments []string
	SteamApps         []int64
	MemoryAvailableMB *int64 // nil when the agent hasn't reported available RAM
	MaxMemoryMB       *int64
	DiskFreeBytes     int64
	DiskTotalBytes    int64 // 0 = unknown (skip the <10% penalty)
	OnBattery         bool
	UserActive        bool
	UptimeS           int64
	DirectPeerPaths   int // peers with a direct path
	OnlinePeers       int // total online peers in group
	HasRestoreLocal   bool
	NeededDeployment  string // deployment_id that must be runnable
}

// SnapView supplies restore/deploy sizes for disk checks.
type SnapView struct {
	RestoreBytes   int64
	DeploymentSize int64
}

// Decision is the placement result.
type Decision struct {
	NodeID           string
	Score            float64
	Reasons          []string
	LowMemoryWarning *LowMemoryWarning
}

// LowMemoryWarning records the selected machine's available RAM at placement.
type LowMemoryWarning struct {
	NodeName      string `json:"node_name"`
	AvailableMB   int64  `json:"available_mb"`
	RecommendedMB int64  `json:"recommended_mb"`
}

// LowMemoryWarning reports a shortfall when the node has a valid RAM reading.
func (n NodeView) LowMemoryWarning(recommendedMB int64) *LowMemoryWarning {
	available := n.MemoryAvailableMB
	if available == nil || *available < 0 || *available >= recommendedMB {
		return nil
	}
	return &LowMemoryWarning{
		NodeName: cmp.Or(n.Name, n.ID), AvailableMB: *available, RecommendedMB: recommendedMB,
	}
}

// Error is why placement failed; Reasons are user-visible.
type Error struct {
	Reasons []string
}

func (e *Error) Error() string {
	return "No machine can run this server: " + strings.Join(e.Reasons, "; ")
}

func ExclusionReason(game GameView, node NodeView) string {
	if game.ExcludeAnchors && node.Anchor {
		return "requires a group PC (cloud anchors excluded)"
	}
	return ""
}

// Place picks the node for a server.
// Deterministic: candidates sorted by node_id, equal scores keep node_id
// order, so ties always resolve to the lexicographically smaller node_id.
func Place(srv ServerView, game GameView, nodes []NodeView, snap SnapView) (*Decision, error) {
	sorted := append([]NodeView(nil), nodes...)
	slices.SortFunc(sorted, func(a, b NodeView) int { return strings.Compare(a.ID, b.ID) })

	var reasons []string
	var best *Decision

	for _, n := range sorted {
		who := cmp.Or(n.Name, n.ID)
		if reason := ExclusionReason(game, n); reason != "" {
			reasons = append(reasons, who+": "+reason)
			continue
		}
		if !n.Online {
			reasons = append(reasons, who+": offline")
			continue
		}
		if n.Draining {
			reasons = append(reasons, who+": shutting down")
			continue
		}
		if n.AdminState != "active" {
			reasons = append(reasons, who+": admin_state="+n.AdminState)
			continue
		}
		if !n.HostingEnabled {
			reasons = append(reasons, who+": hosting disabled")
			continue
		}
		if !slices.Contains(n.Drivers, game.ID) {
			reasons = append(reasons, who+": missing driver "+game.ID)
			continue
		}
		if game.OS != nil && !slices.Contains(game.OS, n.OS) {
			reasons = append(reasons, who+": unsupported os "+n.OS)
			continue
		}
		if len(game.Arch) > 0 && !slices.Contains(game.Arch, n.Arch) {
			reasons = append(reasons, who+": unsupported arch "+n.Arch)
			continue
		}
		if n.MaxMemoryMB != nil && game.MinMemoryMB > *n.MaxMemoryMB {
			reasons = append(reasons, fmt.Sprintf(
				"%s: the game recommends %d MB RAM, above this machine's %d MB hosting limit",
				who, game.MinMemoryMB, *n.MaxMemoryMB,
			))
			continue
		}
		installed := game.SteamApp != 0 && slices.Contains(n.SteamApps, game.SteamApp)
		minimum := game.MinDiskMB * 1_000_000
		if installed {
			minimum = 0
		}
		need := snap.RestoreBytes*2 + max(snap.DeploymentSize, minimum)
		if need > 0 && n.DiskFreeBytes < need {
			reasons = append(reasons, who+": insufficient disk")
			continue
		}
		// Runtime: any game runtime must be present.
		if !installed && len(game.Runtimes) > 0 {
			ok := false
			for _, rt := range game.Runtimes {
				if slices.Contains(n.Runtimes, rt) {
					ok = true
					break
				}
			}
			if !ok {
				reasons = append(reasons, who+": missing runtime")
				continue
			}
		}

		var score float64
		var rsn []string
		add := func(w float64, why string) { score += w; rsn = append(rsn, why) }

		if installed {
			add(120, fmt.Sprintf("Steam app %d already installed", game.SteamApp))
		}

		if n.HasRestoreLocal {
			add(100, "restore snapshot already local")
		}
		if n.NeededDeployment != "" && slices.Contains(n.CachedDeployments, n.NeededDeployment) {
			add(30, "deployment cached")
		}
		if n.Anchor {
			add(80, "anchor (always-on)")
		}
		if n.ID == srv.PreferredNodeID {
			add(60, "preferred node")
		}
		if n.Priority > 0 {
			add(float64(n.Priority)*0.5, fmt.Sprintf("priority %d", n.Priority))
		}
		if n.UptimeS >= 24*3600 {
			add(20, "uptime ≥ 24h")
		}
		if n.OnlinePeers > 0 && n.DirectPeerPaths*2 >= n.OnlinePeers {
			add(20, "direct paths to most peers")
		}
		if n.UserActive {
			add(-40, "user active (gaming)")
		}
		lowMemory := n.LowMemoryWarning(game.MinMemoryMB)
		if lowMemory != nil {
			add(-100, "low available RAM")
		}
		if n.DiskTotalBytes > 0 && n.DiskFreeBytes*10 < n.DiskTotalBytes {
			add(-50, "disk free < 10%")
		}
		if n.OnBattery {
			add(-500, "on battery")
		}

		if best == nil || score > best.Score {
			best = &Decision{NodeID: n.ID, Score: score, Reasons: rsn, LowMemoryWarning: lowMemory}
		}
	}

	if best == nil {
		if len(reasons) == 0 {
			reasons = []string{"this group has no machines yet (add one on the Machines page)"}
		}
		return nil, &Error{Reasons: reasons}
	}
	return best, nil
}

// --- Replication target selection (deterministic) ---
//
// All online anchors first (up to replicationFactor-1), then other online
// nodes by score: already has parent snapshot +50 · hosting enabled +20 ·
// free disk headroom · node_id tie-break. The producing node is excluded.

type ReplCandidate struct {
	NodeID         string
	Online         bool
	Anchor         bool
	HostingEnabled bool
	HasParent      bool
	DiskFreeBytes  int64
}

// SelectReplicationTargets returns up to replicationFactor-1 target node ids
// (the producer's local copy counts as one), anchors first.
func SelectReplicationTargets(producerID string, replicationFactor int, candidates []ReplCandidate) []string {
	sorted := append([]ReplCandidate(nil), candidates...)
	slices.SortFunc(sorted, func(a, b ReplCandidate) int { return strings.Compare(a.NodeID, b.NodeID) })

	remaining := replicationFactor - 1
	var out []string

	// pass 1: online anchors
	for _, n := range sorted {
		if remaining <= 0 {
			break
		}
		if n.NodeID == producerID || !n.Online || !n.Anchor {
			continue
		}
		out = append(out, n.NodeID)
		remaining--
	}

	// pass 2: others by score
	type scored struct {
		id    string
		score int64
	}
	var rest []scored
	for _, n := range sorted {
		if n.NodeID == producerID || !n.Online || n.Anchor {
			continue
		}
		var sc int64
		if n.HasParent {
			sc += 50
		}
		if n.HostingEnabled {
			sc += 20
		}
		sc += n.DiskFreeBytes >> 30 // free GiB headroom, bounded vs. the fixed weights
		rest = append(rest, scored{n.NodeID, sc})
	}
	// deterministic: score desc, node_id asc
	slices.SortFunc(rest, func(a, b scored) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		return strings.Compare(a.id, b.id)
	})
	for _, r := range rest {
		if remaining <= 0 {
			break
		}
		out = append(out, r.id)
		remaining--
	}
	return out
}
