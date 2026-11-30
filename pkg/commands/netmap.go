package commands

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/sirupsen/logrus"
)

// The live network map works out who talks to whom by reading each running
// container's TCP socket table (/proc/<pid>/net/tcp{,6}). It does that from one
// small helper container that shares the Docker host's PID and network
// namespaces, so it works for any container, including distroless ones. If the
// helper can't be started it falls back to `docker exec cat /proc/net/tcp` in
// each container.

const (
	NetMapHostID     = "@host"
	NetMapExternalID = "@external"

	netMapProbeName  = "lazydocker-netmap-probe"
	netMapProbeImage = "busybox:latest"
	NetMapProbeLabel = "lazydocker.netmap.probe"
	// each lazydocker gets its own helper, so quitting one doesn't pull the
	// helper out from under another that is still open
	netMapInstanceLabel = "lazydocker.netmap.instance"

	netMapInterval  = time.Second
	netMapIdleAfter = 5 * time.Second
	// how long a link or container stays on the map after it was last seen
	NetMapHistory = 30 * time.Second
)

// The helper removes itself (AutoRemove) once nobody has read through it for
// two minutes, so a killed lazydocker doesn't leave it running.
const netMapProbeScript = `trap 'exit 0' TERM INT
touch /tmp/heartbeat
while :; do
  sleep 10 & wait $!
  idle=$(( $(date +%s) - $(stat -c %Y /tmp/heartbeat) ))
  [ "$idle" -gt 120 ] && exit 0
done`

type NetMapNodeKind int

const (
	NetMapContainerNode NetMapNodeKind = iota
	NetMapHostNode
	NetMapExternalNode
)

type NetMapNode struct {
	ID        string
	Kind      NetMapNodeKind
	Name      string
	Project   string
	Service   string
	Number    string
	OneOff    bool
	HostNet   bool
	NoProbe   bool // we could not read its socket table
	IPs       []string
	Networks  []string
	Listening []uint16
	// unix socket paths it accepts connections on
	UnixListening []string
	Published     []string
	RxRate        float64 // bytes/s, all interfaces except lo
	TxRate        float64
	FirstSeen     time.Time
	GoneAt        time.Time // zero while running
	Remotes       []string  // external node only: sample remote addresses
}

type NetMapEdge struct {
	From        string
	To          string
	Port        uint16
	Unix        string // socket path for a unix-socket link (Port is 0)
	Established int
	Closing     int // TIME_WAIT and friends: connections that just ended
	Connecting  int // SYN_SENT / SYN_RECV: nobody answering yet
	NewConns    int // connections that appeared since the last sample
	BytesPerSec float64
	TotalConns  int // distinct connections seen since the link appeared
	FirstSeen   time.Time
	LastSeen    time.Time
	LastActive  time.Time
	Remotes     []string // for links to/from the external node
}

func (e *NetMapEdge) Key() string {
	return edgeKey(e.From, e.To, e.Port, e.Unix)
}

func edgeKey(from, to string, port uint16, unixPath string) string {
	if unixPath != "" {
		return fmt.Sprintf("%s>%s:unix:%s", from, to, unixPath)
	}
	return fmt.Sprintf("%s>%s:%d", from, to, port)
}

type NetMapSnapshot struct {
	At             time.Time
	Nodes          []NetMapNode
	Edges          []NetMapEdge
	Mode           string // "probe" or "exec"
	ByteAccounting bool
	Warning        string
	Samples        int
}

// ---------------------------------------------------------------------------
// parsing

type tcpSocket struct {
	Local  netip.AddrPort
	Remote netip.AddrPort
	State  uint8
}

const (
	tcpEstablished = 0x01
	tcpSynSent     = 0x02
	tcpSynRecv     = 0x03
	tcpFinWait1    = 0x04
	tcpFinWait2    = 0x05
	tcpTimeWait    = 0x06
	tcpClose       = 0x07
	tcpCloseWait   = 0x08
	tcpLastAck     = 0x09
	tcpListen      = 0x0A
	tcpClosing     = 0x0B
)

type connPhase int

const (
	phaseClosing connPhase = iota
	phaseConnecting
	phaseEstablished
)

func phaseOf(state uint8) (connPhase, bool) {
	switch state {
	case tcpEstablished, tcpCloseWait:
		return phaseEstablished, true
	case tcpSynSent, tcpSynRecv:
		return phaseConnecting, true
	case tcpFinWait1, tcpFinWait2, tcpTimeWait, tcpClose, tcpLastAck, tcpClosing:
		return phaseClosing, true
	}
	return 0, false
}

// parseHexAddrPort decodes the "0100007F:1F90" form used by /proc/net/tcp{,6}.
// Addresses are stored as 32-bit words in host (little-endian) byte order.
func parseHexAddrPort(s string) (netip.AddrPort, bool) {
	ipHex, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, false
	}
	raw, err := hex.DecodeString(ipHex)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return netip.AddrPort{}, false
	}
	for i := 0; i+3 < len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	addr, ok := netip.AddrFromSlice(raw)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), true
}

func parseTCPLine(line string) (tcpSocket, bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 || !strings.HasSuffix(fields[0], ":") {
		return tcpSocket{}, false
	}
	local, ok := parseHexAddrPort(fields[1])
	if !ok {
		return tcpSocket{}, false
	}
	remote, ok := parseHexAddrPort(fields[2])
	if !ok {
		return tcpSocket{}, false
	}
	state, err := strconv.ParseUint(fields[3], 16, 8)
	if err != nil {
		return tcpSocket{}, false
	}
	return tcpSocket{Local: local, Remote: remote, State: uint8(state)}, true
}

// parseDevLine reads one interface line of /proc/net/dev.
func parseDevLine(line string) (iface string, rx, tx uint64, ok bool) {
	name, rest, found := strings.Cut(line, ":")
	if !found {
		return "", 0, 0, false
	}
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " |") {
		return "", 0, 0, false
	}
	fields := strings.Fields(rest)
	if len(fields) < 9 {
		return "", 0, 0, false
	}
	rx, err1 := strconv.ParseUint(fields[0], 10, 64)
	tx, err2 := strconv.ParseUint(fields[8], 10, 64)
	if err1 != nil || err2 != nil {
		return "", 0, 0, false
	}
	return name, rx, tx, true
}

// unixSocket is one line of /proc/net/unix.
type unixSocket struct {
	Inode     uint64
	Path      string
	State     uint8
	Listening bool
}

const (
	unixAcceptCon = 0x10000 // __SO_ACCEPTCON: a listening socket
	unixConnected = 0x03    // SS_CONNECTED
)

// parseUnixLine reads a stream or seqpacket socket from /proc/net/unix:
// "Num: RefCount Protocol Flags Type St Inode [Path]".
func parseUnixLine(line string) (unixSocket, bool) {
	fields := strings.Fields(line)
	if len(fields) < 7 || !strings.HasSuffix(fields[0], ":") {
		return unixSocket{}, false
	}
	if _, err := hex.DecodeString(strings.TrimSuffix(fields[0], ":")); err != nil || len(fields[0]) < 9 {
		return unixSocket{}, false
	}
	flags, err1 := strconv.ParseUint(fields[3], 16, 32)
	kind, err2 := strconv.ParseUint(fields[4], 16, 16)
	state, err3 := strconv.ParseUint(fields[5], 16, 8)
	inode, err4 := strconv.ParseUint(fields[6], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return unixSocket{}, false
	}
	if kind != 1 && kind != 5 { // SOCK_STREAM, SOCK_SEQPACKET
		return unixSocket{}, false
	}
	path := ""
	if len(fields) > 7 {
		path = strings.Join(fields[7:], " ")
	}
	return unixSocket{Inode: inode, Path: path, State: uint8(state), Listening: flags&unixAcceptCon != 0}, true
}

type probeResult struct {
	Sockets []tcpSocket
	Unix    []unixSocket
	Rx, Tx  uint64
	HasDev  bool
	Missing bool
}

// parseProbeSection turns the concatenated output of
// `cat tcp tcp6 dev` into sockets and traffic counters.
func parseProbeSection(text string) *probeResult {
	result := &probeResult{}
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "MISSING" {
			result.Missing = true
			continue
		}
		if sock, ok := parseTCPLine(line); ok {
			result.Sockets = append(result.Sockets, sock)
			continue
		}
		if sock, ok := parseUnixLine(line); ok {
			result.Unix = append(result.Unix, sock)
			continue
		}
		if iface, rx, tx, ok := parseDevLine(line); ok {
			result.HasDev = true
			if iface != "lo" {
				result.Rx += rx
				result.Tx += tx
			}
		}
	}
	return result
}

// parseProbeOutput splits helper output on "### <key>" markers.
func parseProbeOutput(out string) map[string]string {
	sections := map[string]string{}
	var key string
	var buf strings.Builder
	flush := func() {
		if key != "" {
			sections[key] = buf.String()
		}
		buf.Reset()
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "### ") {
			flush()
			key = strings.TrimSpace(strings.TrimPrefix(line, "### "))
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	flush()
	return sections
}

type connKey struct {
	Client netip.AddrPort
	Server netip.AddrPort
}

// parseConntrack reads /proc/net/nf_conntrack lines that carry byte counters
// (net.netfilter.nf_conntrack_acct=1) and returns total bytes per TCP flow,
// keyed by the original direction (client -> server).
func parseConntrack(text string) map[connKey]uint64 {
	result := map[connKey]uint64{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[2] != "tcp" {
			continue
		}
		var src, dst, sport, dport string
		var total uint64
		bytesSeen := 0
		for _, field := range fields {
			name, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch name {
			case "src":
				if src == "" {
					src = value
				}
			case "dst":
				if dst == "" {
					dst = value
				}
			case "sport":
				if sport == "" {
					sport = value
				}
			case "dport":
				if dport == "" {
					dport = value
				}
			case "bytes":
				if n, err := strconv.ParseUint(value, 10, 64); err == nil {
					total += n
					bytesSeen++
				}
			}
		}
		if bytesSeen == 0 {
			continue
		}
		srcAddr, err1 := netip.ParseAddr(src)
		dstAddr, err2 := netip.ParseAddr(dst)
		sp, err3 := strconv.ParseUint(sport, 10, 16)
		dp, err4 := strconv.ParseUint(dport, 10, 16)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		result[connKey{
			Client: netip.AddrPortFrom(srcAddr.Unmap(), uint16(sp)),
			Server: netip.AddrPortFrom(dstAddr.Unmap(), uint16(dp)),
		}] = total
	}
	return result
}

// ---------------------------------------------------------------------------
// classification

type containerSockets struct {
	NodeID  string
	Sockets []tcpSocket
}

type connInfo struct {
	From, To string
	Port     uint16
	Phase    connPhase
	// the client or server address that isn't a known container (for host/external)
	Remote string
}

// listeningPorts returns the ports a container listens on for other hosts.
// Loopback-only listeners are left out: every container on a user network has
// Docker's embedded DNS resolver listening on 127.0.0.11:<random port>.
func listeningPorts(sockets []tcpSocket) map[uint16]bool {
	ports := map[uint16]bool{}
	for _, sock := range sockets {
		if sock.State == tcpListen && !sock.Local.Addr().IsLoopback() {
			ports[sock.Local.Port()] = true
		}
	}
	return ports
}

// Linux picks client ports from 32768-60999 by default.
func isEphemeralPort(port uint16) bool { return port >= 32768 }

// classifyConnections turns raw socket tables into directed client -> server
// connections between nodes. Each connection is reported once even when both
// ends are containers we read.
func classifyConnections(containers []containerSockets, resolve func(netip.Addr) string) map[connKey]connInfo {
	conns := map[connKey]connInfo{}
	listeningBy := map[string]map[uint16]bool{}
	for _, cs := range containers {
		listeningBy[cs.NodeID] = listeningPorts(cs.Sockets)
	}
	for _, cs := range containers {
		listening := listeningBy[cs.NodeID]
		for _, sock := range cs.Sockets {
			phase, ok := phaseOf(sock.State)
			if !ok {
				continue
			}
			remoteIP := sock.Remote.Addr()
			if !remoteIP.IsValid() || remoteIP.IsUnspecified() || remoteIP.IsLoopback() || remoteIP == sock.Local.Addr() {
				continue
			}
			inbound := isInbound(sock, listening, listeningBy[resolve(remoteIP)])
			var info connInfo
			var key connKey
			if inbound {
				key = connKey{Client: sock.Remote, Server: sock.Local}
				info = connInfo{From: resolve(remoteIP), To: cs.NodeID, Port: sock.Local.Port(), Phase: phase}
				if info.From == NetMapHostID || info.From == NetMapExternalID {
					info.Remote = remoteIP.String()
				}
			} else {
				key = connKey{Client: sock.Local, Server: sock.Remote}
				info = connInfo{From: cs.NodeID, To: resolve(remoteIP), Port: sock.Remote.Port(), Phase: phase}
				if info.To == NetMapHostID || info.To == NetMapExternalID {
					info.Remote = sock.Remote.String()
				}
			}
			if info.From == info.To {
				continue
			}
			if existing, found := conns[key]; found {
				// prefer the view from a container we know over host/external guesses
				if existing.Phase >= info.Phase {
					continue
				}
				if existing.From != NetMapHostID && existing.From != NetMapExternalID {
					info.From = existing.From
				}
				if existing.To != NetMapHostID && existing.To != NetMapExternalID {
					info.To = existing.To
				}
			}
			conns[key] = info
		}
	}
	return conns
}

// isInbound decides whether a socket is the server end of its connection.
// Servers that stop listening after accepting (e.g. `nc -l`) and connections
// lingering in TIME_WAIT after the listener is gone fall through to the port
// heuristic: the side on a non-ephemeral port is the server.
func isInbound(sock tcpSocket, local, peer map[uint16]bool) bool {
	switch {
	case sock.State == tcpSynRecv || local[sock.Local.Port()]:
		return true
	case peer[sock.Remote.Port()]:
		return false
	}
	return !isEphemeralPort(sock.Local.Port()) && isEphemeralPort(sock.Remote.Port())
}

// Addresses the Docker host uses to reach containers besides the bridge
// gateways: Docker Desktop's VM network (port forwards arrive from
// 192.168.65.1, host.docker.internal is 192.168.65.254) and OrbStack's.
var hostRanges = []netip.Prefix{
	netip.MustParsePrefix("192.168.65.0/24"),
	netip.MustParsePrefix("0.250.250.0/24"),
}

func isHostRange(ip netip.Addr) bool {
	for _, prefix := range hostRanges {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

type mountInfo struct {
	Source      string
	Destination string
}

type containerUnix struct {
	NodeID  string
	Sockets []unixSocket
	Mounts  []mountInfo
}

type unixConn struct {
	From, To, Path string
}

// unixListeners returns the filesystem paths a container accepts unix
// connections on. Abstract sockets (@name) never cross network namespaces.
func unixListeners(sockets []unixSocket) []string {
	var paths []string
	for _, sock := range sockets {
		if sock.Listening && sock.Path != "" && !strings.HasPrefix(sock.Path, "@") && !contains(paths, sock.Path) {
			paths = append(paths, sock.Path)
		}
	}
	sort.Strings(paths)
	return paths
}

// classifyUnix finds unix-socket connections between containers, keyed by
// socket inode. When a client connects, the kernel creates the server's end
// of the connection in the client's network namespace, under the listener's
// path. So a connected socket in container C carrying a path that container X
// listens on means C is a client of X.
func classifyUnix(containers []containerUnix) map[uint64]unixConn {
	listeners := map[string][]int{}
	for i, cu := range containers {
		for _, path := range unixListeners(cu.Sockets) {
			listeners[path] = append(listeners[path], i)
		}
	}
	conns := map[uint64]unixConn{}
	for i, cu := range containers {
		own := map[string]bool{}
		for _, path := range unixListeners(cu.Sockets) {
			own[path] = true
		}
		for _, sock := range cu.Sockets {
			if sock.State != unixConnected || sock.Listening || sock.Path == "" || own[sock.Path] {
				continue
			}
			var candidates []int
			for _, j := range listeners[sock.Path] {
				if j != i {
					candidates = append(candidates, j)
				}
			}
			if len(candidates) == 0 {
				continue
			}
			server := candidates[0]
			for _, j := range candidates {
				if sharesSocketMount(containers[j], cu, sock.Path) {
					server = j
					break
				}
			}
			conns[sock.Inode] = unixConn{From: cu.NodeID, To: containers[server].NodeID, Path: sock.Path}
		}
	}
	return conns
}

// sharesSocketMount reports whether client mounts the volume or directory
// that holds the server's socket.
func sharesSocketMount(server, client containerUnix, path string) bool {
	for _, mount := range server.Mounts {
		if !strings.HasPrefix(path, strings.TrimSuffix(mount.Destination, "/")+"/") {
			continue
		}
		for _, other := range client.Mounts {
			if other.Source == mount.Source {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// collector

type netMapInspect struct {
	Pid       int
	IPs       []netip.Addr
	Gateways  []netip.Addr
	Networks  []string
	NetMode   string
	StartedAt time.Time
	Mounts    []mountInfo
}

type NetMapCollector struct {
	client *client.Client
	log    *logrus.Entry

	mu         sync.Mutex
	snapshot   *NetMapSnapshot
	lastWanted time.Time
	started    bool
	cancel     context.CancelFunc
	done       chan struct{}

	// owned by the collect loop
	inspectCache map[string]*netMapInspect
	nodes        map[string]*NetMapNode
	edges        map[string]*NetMapEdge
	prevConns    map[connKey]bool
	prevUnix     map[uint64]bool
	prevBytes    map[connKey]uint64
	prevDev      map[string][2]uint64
	prevAt       time.Time
	probeID      string
	instance     string
	probeFailed  error
	samples      int
}

func NewNetMapCollector(dockerClient *client.Client, log *logrus.Entry) *NetMapCollector {
	return &NetMapCollector{
		client:       dockerClient,
		log:          log,
		inspectCache: map[string]*netMapInspect{},
		instance:     newInstanceID(),
		nodes:        map[string]*NetMapNode{},
		edges:        map[string]*NetMapEdge{},
		prevConns:    map[connKey]bool{},
		prevUnix:     map[uint64]bool{},
		prevBytes:    map[connKey]uint64{},
		prevDev:      map[string][2]uint64{},
	}
}

// Snapshot returns the latest map and keeps the collector sampling. The
// collector goes idle when nobody has asked for a snapshot for a few seconds.
func (c *NetMapCollector) Snapshot() *NetMapSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastWanted = time.Now()
	if !c.started {
		c.started = true
		ctx, cancel := context.WithCancel(context.Background())
		c.cancel = cancel
		c.done = make(chan struct{})
		go c.loop(ctx)
	}
	return c.snapshot
}

func (c *NetMapCollector) wanted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.lastWanted) < netMapIdleAfter
}

func (c *NetMapCollector) loop(ctx context.Context) {
	defer close(c.done)
	ticker := time.NewTicker(netMapInterval)
	defer ticker.Stop()
	for {
		if c.wanted() {
			c.collect(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Close stops sampling and removes the helper container.
func (c *NetMapCollector) Close() error {
	c.mu.Lock()
	cancel, done, started := c.cancel, c.done, c.started
	c.mu.Unlock()
	if !started {
		return nil
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	if c.probeID != "" {
		ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = c.client.ContainerRemove(ctx, c.probeID, container.RemoveOptions{Force: true})
	}
	return nil
}

func (c *NetMapCollector) publish(snapshot *NetMapSnapshot) {
	c.mu.Lock()
	c.snapshot = snapshot
	c.mu.Unlock()
}

func (c *NetMapCollector) collect(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	now := time.Now()
	summaries, err := c.client.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		c.publish(&NetMapSnapshot{At: now, Warning: "listing containers: " + err.Error()})
		return
	}

	running := make([]container.Summary, 0, len(summaries))
	for _, summary := range summaries {
		if summary.Labels[NetMapProbeLabel] == "true" {
			continue
		}
		running = append(running, summary)
	}

	// inspect new containers (pid, addresses, networks)
	for _, summary := range running {
		if _, ok := c.inspectCache[summary.ID]; ok {
			continue
		}
		info, err := c.inspect(ctx, summary.ID)
		if err != nil {
			c.log.Warnf("netmap: inspecting %s: %v", summary.ID, err)
			continue
		}
		c.inspectCache[summary.ID] = info
	}
	runningIDs := map[string]bool{}
	for _, summary := range running {
		runningIDs[summary.ID] = true
	}
	for id := range c.inspectCache {
		if !runningIDs[id] {
			delete(c.inspectCache, id)
		}
	}

	// read socket tables
	results, conntrack, mode, warning := c.readTables(ctx, running)

	// address book
	ipOwner := map[netip.Addr]string{}
	hostIPs := map[netip.Addr]bool{}
	for id, info := range c.inspectCache {
		for _, ip := range info.IPs {
			ipOwner[ip] = id
		}
		for _, gw := range info.Gateways {
			hostIPs[gw] = true
		}
	}
	resolve := func(ip netip.Addr) string {
		ip = ip.Unmap()
		if owner, ok := ipOwner[ip]; ok {
			return owner
		}
		if hostIPs[ip] || isHostRange(ip) {
			return NetMapHostID
		}
		return NetMapExternalID
	}

	// nodes
	dt := now.Sub(c.prevAt).Seconds()
	tables := make([]containerSockets, 0, len(running))
	unixTables := make([]containerUnix, 0, len(running))
	for _, summary := range running {
		node, ok := c.nodes[summary.ID]
		if !ok {
			node = &NetMapNode{ID: summary.ID, Kind: NetMapContainerNode, FirstSeen: now}
			c.nodes[summary.ID] = node
		}
		node.GoneAt = time.Time{}
		node.Name = strings.TrimPrefix(firstOr(summary.Names, summary.ID[:12]), "/")
		node.Project = summary.Labels["com.docker.compose.project"]
		node.Service = summary.Labels["com.docker.compose.service"]
		node.Number = summary.Labels["com.docker.compose.container-number"]
		node.OneOff = summary.Labels["com.docker.compose.oneoff"] == "True"
		node.Published = publishedPorts(summary)
		info := c.inspectCache[summary.ID]
		node.IPs, node.Networks = nil, nil
		if info != nil {
			for _, ip := range info.IPs {
				node.IPs = append(node.IPs, ip.String())
			}
			node.Networks = info.Networks
			node.HostNet = info.NetMode == "host"
			if !info.StartedAt.IsZero() {
				node.FirstSeen = info.StartedAt
			}
		}

		result := results[summary.ID]
		node.NoProbe = result == nil || len(result.Sockets) == 0 && !result.HasDev
		if result == nil {
			continue
		}
		if result.Missing {
			delete(c.inspectCache, summary.ID) // pid changed (restart): re-inspect next time
		}
		ports := listeningPorts(result.Sockets)
		node.Listening = node.Listening[:0]
		for port := range ports {
			node.Listening = append(node.Listening, port)
		}
		sort.Slice(node.Listening, func(i, j int) bool { return node.Listening[i] < node.Listening[j] })
		if result.HasDev {
			prev, had := c.prevDev[summary.ID]
			if had && dt > 0 && result.Rx >= prev[0] && result.Tx >= prev[1] {
				node.RxRate = float64(result.Rx-prev[0]) / dt
				node.TxRate = float64(result.Tx-prev[1]) / dt
			}
			c.prevDev[summary.ID] = [2]uint64{result.Rx, result.Tx}
		}
		tables = append(tables, containerSockets{NodeID: summary.ID, Sockets: result.Sockets})
		node.UnixListening = unixListeners(result.Unix)
		cu := containerUnix{NodeID: summary.ID, Sockets: result.Unix}
		if info != nil {
			cu.Mounts = info.Mounts
		}
		unixTables = append(unixTables, cu)
	}
	for id, node := range c.nodes {
		if runningIDs[id] || node.Kind != NetMapContainerNode {
			continue
		}
		if node.GoneAt.IsZero() {
			node.GoneAt = now
			node.RxRate, node.TxRate = 0, 0
		} else if now.Sub(node.GoneAt) > NetMapHistory {
			delete(c.nodes, id)
			delete(c.prevDev, id)
		}
	}

	// edges
	conns := classifyConnections(tables, resolve)
	type agg struct {
		est, closing, connecting, fresh int
		bytes                           uint64
		remotes                         []string
	}
	current := map[string]*agg{}
	edgeOf := map[string]NetMapEdge{}
	firstSample := c.samples == 0
	for key, info := range conns {
		edgeKey := edgeKey(info.From, info.To, info.Port, "")
		a, ok := current[edgeKey]
		if !ok {
			a = &agg{}
			current[edgeKey] = a
			edgeOf[edgeKey] = NetMapEdge{From: info.From, To: info.To, Port: info.Port}
		}
		switch info.Phase {
		case phaseEstablished:
			a.est++
		case phaseConnecting:
			a.connecting++
		default:
			a.closing++
		}
		if !firstSample && !c.prevConns[key] {
			a.fresh++
		}
		if total, ok := conntrack[key]; ok {
			if prev, had := c.prevBytes[key]; had && total >= prev {
				a.bytes += total - prev
			} else if !had && !firstSample {
				a.bytes += total
			}
		}
		if info.Remote != "" && len(a.remotes) < 4 && !contains(a.remotes, info.Remote) {
			a.remotes = append(a.remotes, info.Remote)
		}
	}
	newPrevConns := make(map[connKey]bool, len(conns))
	for key := range conns {
		newPrevConns[key] = true
	}
	c.prevConns = newPrevConns
	c.prevBytes = conntrack

	unixConns := classifyUnix(unixTables)
	for inode, info := range unixConns {
		edgeKey := edgeKey(info.From, info.To, 0, info.Path)
		a, ok := current[edgeKey]
		if !ok {
			a = &agg{}
			current[edgeKey] = a
			edgeOf[edgeKey] = NetMapEdge{From: info.From, To: info.To, Unix: info.Path}
		}
		a.est++
		if !firstSample && !c.prevUnix[inode] {
			a.fresh++
		}
	}
	newPrevUnix := make(map[uint64]bool, len(unixConns))
	for inode := range unixConns {
		newPrevUnix[inode] = true
	}
	c.prevUnix = newPrevUnix

	for edgeKey, a := range current {
		edge, ok := c.edges[edgeKey]
		if !ok {
			template := edgeOf[edgeKey]
			edge = &NetMapEdge{From: template.From, To: template.To, Port: template.Port, Unix: template.Unix, FirstSeen: now}
			c.edges[edgeKey] = edge
		}
		edge.Established, edge.Closing, edge.Connecting = a.est, a.closing, a.connecting
		edge.NewConns = a.fresh
		edge.TotalConns += a.fresh
		if edge.TotalConns == 0 {
			edge.TotalConns = a.est + a.closing + a.connecting
		}
		edge.BytesPerSec = 0
		if dt > 0 {
			edge.BytesPerSec = float64(a.bytes) / dt
		}
		edge.LastSeen = now
		if a.fresh > 0 || a.bytes > 0 {
			edge.LastActive = now
		}
		edge.Remotes = mergeRemotes(edge.Remotes, a.remotes)
	}
	for edgeKey, edge := range c.edges {
		if _, ok := current[edgeKey]; ok {
			continue
		}
		edge.Established, edge.Closing, edge.Connecting, edge.NewConns, edge.BytesPerSec = 0, 0, 0, 0, 0
		if now.Sub(edge.LastSeen) > NetMapHistory {
			delete(c.edges, edgeKey)
		}
	}

	// pseudo nodes for the host and the outside world
	usesHost, usesExternal := false, false
	var externalRemotes []string
	for _, edge := range c.edges {
		if edge.From == NetMapHostID || edge.To == NetMapHostID {
			usesHost = true
		}
		if edge.From == NetMapExternalID || edge.To == NetMapExternalID {
			usesExternal = true
			externalRemotes = mergeRemotes(externalRemotes, edge.Remotes)
		}
	}

	snapshot := &NetMapSnapshot{At: now, Mode: mode, Warning: warning, ByteAccounting: conntrack != nil}
	for _, node := range c.nodes {
		snapshot.Nodes = append(snapshot.Nodes, *node)
	}
	if usesHost {
		snapshot.Nodes = append(snapshot.Nodes, NetMapNode{ID: NetMapHostID, Kind: NetMapHostNode, Name: "docker host"})
	}
	if usesExternal {
		snapshot.Nodes = append(snapshot.Nodes, NetMapNode{ID: NetMapExternalID, Kind: NetMapExternalNode, Name: "external", Remotes: externalRemotes})
	}
	sort.Slice(snapshot.Nodes, func(i, j int) bool {
		a, b := snapshot.Nodes[i], snapshot.Nodes[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Name < b.Name
	})
	for _, edge := range c.edges {
		e := *edge
		e.Remotes = append([]string(nil), edge.Remotes...)
		snapshot.Edges = append(snapshot.Edges, e)
	}
	sort.Slice(snapshot.Edges, func(i, j int) bool { return snapshot.Edges[i].Key() < snapshot.Edges[j].Key() })

	c.samples++
	snapshot.Samples = c.samples
	c.prevAt = now
	c.publish(snapshot)
}

func (c *NetMapCollector) inspect(ctx context.Context, id string) (*netMapInspect, error) {
	details, err := c.client.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	info := &netMapInspect{}
	if details.State != nil {
		info.Pid = details.State.Pid
		if started, err := time.Parse(time.RFC3339Nano, details.State.StartedAt); err == nil {
			info.StartedAt = started
		}
	}
	if details.HostConfig != nil {
		info.NetMode = string(details.HostConfig.NetworkMode)
	}
	for _, mount := range details.Mounts {
		info.Mounts = append(info.Mounts, mountInfo{Source: mount.Source, Destination: mount.Destination})
	}
	if details.NetworkSettings != nil {
		for name, endpoint := range details.NetworkSettings.Networks {
			if endpoint == nil {
				continue
			}
			info.Networks = append(info.Networks, name)
			for _, raw := range []string{endpoint.IPAddress, endpoint.GlobalIPv6Address} {
				if ip, err := netip.ParseAddr(raw); err == nil {
					info.IPs = append(info.IPs, ip.Unmap())
				}
			}
			for _, raw := range []string{endpoint.Gateway, endpoint.IPv6Gateway} {
				if ip, err := netip.ParseAddr(raw); err == nil {
					info.Gateways = append(info.Gateways, ip.Unmap())
				}
			}
		}
		sort.Strings(info.Networks)
	}
	return info, nil
}

// readTables returns socket tables per container ID, conntrack byte counters
// (nil when accounting is off) and how they were read.
func (c *NetMapCollector) readTables(ctx context.Context, running []container.Summary) (map[string]*probeResult, map[connKey]uint64, string, string) {
	results := map[string]*probeResult{}
	if len(running) == 0 {
		return results, nil, "probe", ""
	}

	if c.probeFailed == nil {
		if err := c.ensureProbe(ctx); err != nil {
			c.probeFailed = err
			c.log.Warnf("netmap: helper container unavailable, falling back to docker exec: %v", err)
		}
	}

	if c.probeFailed == nil {
		var script strings.Builder
		for _, summary := range running {
			info := c.inspectCache[summary.ID]
			if info == nil || info.Pid <= 0 || strings.HasPrefix(info.NetMode, "container:") {
				continue
			}
			fmt.Fprintf(&script, "echo '### %s'; if [ -d /proc/%d ]; then cat /proc/%d/net/tcp /proc/%d/net/tcp6 /proc/%d/net/unix /proc/%d/net/dev 2>/dev/null; else echo MISSING; fi\n",
				summary.ID, info.Pid, info.Pid, info.Pid, info.Pid, info.Pid)
		}
		script.WriteString("touch /tmp/heartbeat\n")
		script.WriteString("if [ \"$(cat /proc/sys/net/netfilter/nf_conntrack_acct 2>/dev/null)\" = 1 ]; then echo '### @conntrack'; cat /proc/net/nf_conntrack 2>/dev/null; fi\n")
		out, err := c.exec(ctx, c.probeID, []string{"sh", "-c", script.String()})
		if err != nil {
			// the helper may have exited after sitting idle: start a new one and retry once
			c.probeID = ""
			if probeErr := c.ensureProbe(ctx); probeErr == nil {
				out, err = c.exec(ctx, c.probeID, []string{"sh", "-c", script.String()})
			}
		}
		if err == nil {
			sections := parseProbeOutput(out)
			var conntrack map[connKey]uint64
			for key, text := range sections {
				if key == "@conntrack" {
					conntrack = parseConntrack(text)
					continue
				}
				results[key] = parseProbeSection(text)
			}
			return results, conntrack, "probe", ""
		}
		c.log.Warnf("netmap: helper exec failed: %v", err)
		c.probeID = "" // recreate next time
		return results, nil, "probe", "helper container: " + err.Error()
	}

	// fallback: read each container's own table
	for _, summary := range running {
		info := c.inspectCache[summary.ID]
		if info != nil && strings.HasPrefix(info.NetMode, "container:") {
			continue
		}
		out, err := c.exec(ctx, summary.ID, []string{"cat", "/proc/net/tcp", "/proc/net/tcp6", "/proc/net/unix", "/proc/net/dev"})
		if err != nil && out == "" {
			continue
		}
		results[summary.ID] = parseProbeSection(out)
	}
	return results, nil, "exec", "helper container unavailable (" + c.probeFailed.Error() + "); reading each container with docker exec"
}

func (c *NetMapCollector) ensureProbe(ctx context.Context) error {
	if c.probeID != "" {
		return nil
	}
	existing, err := c.client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", netMapInstanceLabel+"="+c.instance)),
	})
	if err != nil {
		return err
	}
	for _, summary := range existing {
		if summary.State == "running" && c.probeID == "" {
			c.probeID = summary.ID
			continue
		}
		_ = c.client.ContainerRemove(ctx, summary.ID, container.RemoveOptions{Force: true})
	}
	if c.probeID != "" {
		return nil
	}

	config := &container.Config{
		Image:  netMapProbeImage,
		Cmd:    []string{"sh", "-c", netMapProbeScript},
		Labels: map[string]string{NetMapProbeLabel: "true", netMapInstanceLabel: c.instance},
	}
	hostConfig := &container.HostConfig{
		PidMode:     "host",
		NetworkMode: "host",
		AutoRemove:  true,
	}
	created, err := c.client.ContainerCreate(ctx, config, hostConfig, nil, nil, netMapProbeName+"-"+c.instance)
	if errdefs.IsNotFound(err) {
		pullCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		reader, pullErr := c.client.ImagePull(pullCtx, netMapProbeImage, image.PullOptions{})
		if pullErr != nil {
			return fmt.Errorf("pulling %s: %w", netMapProbeImage, pullErr)
		}
		_, _ = io.Copy(io.Discard, reader)
		reader.Close()
		created, err = c.client.ContainerCreate(ctx, config, hostConfig, nil, nil, netMapProbeName+"-"+c.instance)
	}
	if err != nil {
		return err
	}
	if err := c.client.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = c.client.ContainerRemove(ctx, created.ID, container.RemoveOptions{Force: true})
		return err
	}
	c.probeID = created.ID
	return nil
}

func (c *NetMapCollector) exec(ctx context.Context, containerID string, cmd []string) (string, error) {
	created, err := c.client.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", err
	}
	attached, err := c.client.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	defer attached.Close()
	go func() {
		<-ctx.Done()
		attached.Close()
	}()
	var stdout bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, io.Discard, attached.Reader)
	return stdout.String(), err
}

func newInstanceID() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()%1e8, 16)
	}
	return hex.EncodeToString(buf)
}

func publishedPorts(summary container.Summary) []string {
	seen := map[string]bool{}
	var ports []string
	for _, port := range summary.Ports {
		if port.PublicPort == 0 {
			continue
		}
		label := fmt.Sprintf("%d→%d", port.PublicPort, port.PrivatePort)
		if !seen[label] {
			seen[label] = true
			ports = append(ports, label)
		}
	}
	sort.Strings(ports)
	return ports
}

func mergeRemotes(existing, more []string) []string {
	for _, remote := range more {
		if len(existing) >= 6 {
			break
		}
		if !contains(existing, remote) {
			existing = append(existing, remote)
		}
	}
	return existing
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func firstOr(list []string, fallback string) string {
	if len(list) > 0 {
		return list[0]
	}
	return fallback
}
