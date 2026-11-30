package presentation

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jesseduffield/lazydocker/pkg/commands"
	"github.com/stretchr/testify/assert"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

func sampleSnapshot(now time.Time) *commands.NetMapSnapshot {
	old := now.Add(-5 * time.Minute)
	return &commands.NetMapSnapshot{
		At:   now,
		Mode: "probe",
		Nodes: []commands.NetMapNode{
			{ID: "web", Name: "shop-web-1", Project: "shop", Service: "web", Number: "1", Listening: []uint16{3000}, Published: []string{"3000→3000"}, FirstSeen: old, RxRate: 2048, TxRate: 900},
			{ID: "api", Name: "shop-api-1", Project: "shop", Service: "api", Number: "1", Listening: []uint16{8080}, FirstSeen: old},
			{ID: "db", Name: "shop-db-1", Project: "shop", Service: "db", Number: "1", Listening: []uint16{5432}, FirstSeen: old},
			{ID: "cache", Name: "shop-cache-1", Project: "shop", Service: "cache", Number: "1", Listening: []uint16{6379}, FirstSeen: old},
			{ID: "job", Name: "shop-migrate-run-1", Project: "shop", Service: "migrate", OneOff: true, FirstSeen: now.Add(-3 * time.Second)},
			{ID: "idle", Name: "lonely", FirstSeen: old},
			{ID: commands.NetMapHostID, Kind: commands.NetMapHostNode, Name: "docker host"},
			{ID: commands.NetMapExternalID, Kind: commands.NetMapExternalNode, Name: "external", Remotes: []string{"140.82.112.3:443"}},
		},
		Edges: []commands.NetMapEdge{
			{From: commands.NetMapHostID, To: "web", Port: 3000, Established: 1, FirstSeen: old, LastSeen: now, LastActive: now},
			{From: "web", To: "api", Port: 8080, Established: 3, NewConns: 1, FirstSeen: old, LastSeen: now, LastActive: now},
			{From: "api", To: "db", Port: 5432, Established: 5, FirstSeen: old, LastSeen: now, LastActive: old},
			{From: "api", To: "cache", Port: 6379, Closing: 2, FirstSeen: old, LastSeen: now, LastActive: old},
			{From: "job", To: "db", Port: 5432, Connecting: 1, FirstSeen: now, LastSeen: now},
			{From: "web", To: "db", Port: 5432, Established: 1, FirstSeen: old, LastSeen: now, LastActive: old},
			{From: "api", To: commands.NetMapExternalID, Port: 443, Established: 1, FirstSeen: old, LastSeen: now, LastActive: old, Remotes: []string{"140.82.112.3:443"}},
			{From: "cache", To: "api", Port: 8080, Established: 1, FirstSeen: old, LastSeen: now, LastActive: old},
		},
	}
}

func TestRenderNetMap(t *testing.T) {
	now := time.Now()
	out := RenderNetMap(NetMapView{Snapshot: sampleSnapshot(now), Width: 160, Selected: map[string]bool{"api": true}, Frame: 1, Now: now})
	plain := ansi.ReplaceAllString(out, "")
	if os.Getenv("NETMAP_PRINT") != "" {
		os.Stdout.WriteString(plain)
		os.Stdout.WriteString("\n\n" + out)
	}
	for _, want := range []string{"LIVE NETWORK MAP", "web-1", "api-1", "db-1", "cache-1", "migrate", "docker host", "external", "lonely", "LINKS", ":5432", "▶"} {
		assert.Contains(t, plain, want)
	}
	assert.Contains(t, plain, "◀", "the cache -> api link closes a cycle and should be drawn right to left")
	assert.Contains(t, plain, "╔", "selected container is drawn with a double border")
}

func TestRenderNetMapNetworkFilter(t *testing.T) {
	now := time.Now()
	snap := sampleSnapshot(now)
	snap.Nodes[0].Networks = []string{"front"}
	out := ansi.ReplaceAllString(RenderNetMap(NetMapView{Snapshot: snap, Width: 120, Network: "front", Now: now}), "")
	assert.Contains(t, out, "web-1")
	assert.False(t, strings.Contains(out, "lonely"))
}

func TestRenderNetMapEmpty(t *testing.T) {
	assert.Contains(t, RenderNetMap(NetMapView{}), "starting")
	out := RenderNetMap(NetMapView{Snapshot: &commands.NetMapSnapshot{At: time.Now()}, Width: 80})
	assert.Contains(t, out, "No running containers")
}
