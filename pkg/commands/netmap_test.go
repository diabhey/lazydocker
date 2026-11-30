package commands

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseHexAddrPort(t *testing.T) {
	ap, ok := parseHexAddrPort("0100007F:1F90")
	assert.True(t, ok)
	assert.Equal(t, "127.0.0.1:8080", ap.String())

	ap, ok = parseHexAddrPort("0300A8C0:0050")
	assert.True(t, ok)
	assert.Equal(t, "192.168.0.3:80", ap.String())

	// IPv4-mapped IPv6 (::ffff:172.18.0.2) is unmapped to plain IPv4
	ap, ok = parseHexAddrPort("0000000000000000FFFF0000020012AC:1538")
	assert.True(t, ok)
	assert.Equal(t, "172.18.0.2:5432", ap.String())

	_, ok = parseHexAddrPort("nothex:0050")
	assert.False(t, ok)
}

const sampleProbe = `### aaa
  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   1: 020012AC:1F90 030012AC:D431 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0 20 4 30 10 -1
   2: 020012AC:9C40 040012AC:1538 01 00000000:00000000 00:00000000 00000000     0        0 3 1 0 20 4 30 10 -1
   3: 020012AC:9C41 040012AC:1538 06 00000000:00000000 03:00001000 00000000     0        0 0 3 0
  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  100       1    0    0    0     0          0         0      100       1    0    0    0     0       0          0
  eth0:  5000     10    0    0    0     0          0         0     7000      12    0    0    0     0       0          0
### bbb
MISSING
`

func TestParseProbe(t *testing.T) {
	sections := parseProbeOutput(sampleProbe)
	assert.Len(t, sections, 2)

	a := parseProbeSection(sections["aaa"])
	assert.Len(t, a.Sockets, 4)
	assert.True(t, a.HasDev)
	assert.Equal(t, uint64(5000), a.Rx)
	assert.Equal(t, uint64(7000), a.Tx)
	assert.Equal(t, map[uint16]bool{8080: true}, listeningPorts(a.Sockets))

	assert.True(t, parseProbeSection(sections["bbb"]).Missing)
}

func TestClassifyConnections(t *testing.T) {
	a := parseProbeSection(parseProbeOutput(sampleProbe)["aaa"])
	owners := map[string]string{"172.18.0.2": "web", "172.18.0.4": "db"}
	resolve := func(ip netip.Addr) string {
		if owner, ok := owners[ip.String()]; ok {
			return owner
		}
		if ip.String() == "172.18.0.1" {
			return NetMapHostID
		}
		return NetMapExternalID
	}

	// db's own view of the established connection from web
	db := []tcpSocket{
		{Local: netip.MustParseAddrPort("0.0.0.0:5432"), State: tcpListen},
		{Local: netip.MustParseAddrPort("172.18.0.4:5432"), Remote: netip.MustParseAddrPort("172.18.0.2:40000"), State: tcpEstablished},
	}

	conns := classifyConnections([]containerSockets{{NodeID: "web", Sockets: a.Sockets}, {NodeID: "db", Sockets: db}}, resolve)

	byEdge := map[string]int{}
	phases := map[string][]connPhase{}
	for _, info := range conns {
		key := info.From + ">" + info.To
		byEdge[key]++
		phases[key] = append(phases[key], info.Phase)
	}
	// 172.18.0.3 -> web:8080 is unknown, so it is "external" talking to web
	assert.Equal(t, 1, byEdge[NetMapExternalID+">web"])
	// web -> db: one established (seen from both sides, counted once) + one TIME_WAIT
	assert.Equal(t, 2, byEdge["web>db"])
	assert.ElementsMatch(t, []connPhase{phaseEstablished, phaseClosing}, phases["web>db"])
	for _, info := range conns {
		if info.To == "db" {
			assert.Equal(t, uint16(5432), info.Port)
		}
	}
}

func TestParseConntrack(t *testing.T) {
	text := "ipv4     2 tcp      6 431999 ESTABLISHED src=172.18.0.2 dst=172.18.0.4 sport=40000 dport=5432 packets=10 bytes=1200 src=172.18.0.4 dst=172.18.0.2 sport=5432 dport=40000 packets=8 bytes=800 [ASSURED] mark=0 zone=0 use=2\n" +
		"ipv4     2 udp      17 20 src=172.18.0.2 dst=8.8.8.8 sport=1 dport=53 packets=1 bytes=60 src=8.8.8.8 dst=172.18.0.2 sport=53 dport=1 packets=1 bytes=90 mark=0 zone=0 use=2\n" +
		"ipv4     2 tcp      6 35 TIME_WAIT src=192.168.65.1 dst=192.168.65.7 sport=1 dport=2 src=192.168.65.7 dst=192.168.65.1 sport=2 dport=1 [ASSURED] mark=0 zone=0 use=2\n"
	got := parseConntrack(text)
	assert.Len(t, got, 1)
	assert.Equal(t, uint64(2000), got[connKey{
		Client: netip.MustParseAddrPort("172.18.0.2:40000"),
		Server: netip.MustParseAddrPort("172.18.0.4:5432"),
	}])
}

func TestClassifyServerThatStoppedListening(t *testing.T) {
	// busybox `nc -l` closes its listener after accepting: kv has no LISTEN on
	// 6379 while holder is connected, and a DNS listener on 127.0.0.11.
	kv := []tcpSocket{
		{Local: netip.MustParseAddrPort("127.0.0.11:44103"), State: tcpListen},
		{Local: netip.MustParseAddrPort("172.18.0.5:6379"), Remote: netip.MustParseAddrPort("172.18.0.6:45223"), State: tcpEstablished},
		{Local: netip.MustParseAddrPort("172.18.0.5:6379"), Remote: netip.MustParseAddrPort("172.18.0.6:45001"), State: tcpTimeWait},
	}
	assert.Empty(t, listeningPorts(kv))
	resolve := func(ip netip.Addr) string {
		return map[string]string{"172.18.0.5": "kv", "172.18.0.6": "holder"}[ip.String()]
	}
	conns := classifyConnections([]containerSockets{{NodeID: "kv", Sockets: kv}}, resolve)
	assert.Len(t, conns, 2)
	for _, info := range conns {
		assert.Equal(t, "holder", info.From)
		assert.Equal(t, "kv", info.To)
		assert.Equal(t, uint16(6379), info.Port)
	}
}

// Taken from a live evaligator run: the dashboard container talks to the MCP
// server over /mcp/live.sock on a shared volume. The server's ends of the
// accepted connections show up in the client's /proc/net/unix.
const liveUnixClient = `Num       RefCount Protocol Flags    Type St Inode Path
00000000be8d0f7d: 00000003 00000000 00000000 0001 03 861901 /mcp/live.sock
00000000539fe4a8: 00000003 00000000 00000000 0001 03 860702
000000004785fe21: 00000003 00000000 00000000 0001 03 862004 /mcp/live.sock
00000000aa000001: 00000002 00000000 00000000 0002 01 862100 /dev/log
`

const liveUnixServer = `Num       RefCount Protocol Flags    Type St Inode Path
0000000014b79f12: 00000002 00000000 00010000 0001 01 690187 /mcp/live.sock
`

func TestParseUnix(t *testing.T) {
	client := parseProbeSection(liveUnixClient)
	assert.Len(t, client.Unix, 3, "datagram sockets are skipped")
	assert.Empty(t, client.Sockets, "unix lines are not mistaken for TCP")
	assert.False(t, client.HasDev, "unix lines are not mistaken for interfaces")

	server := parseProbeSection(liveUnixServer)
	assert.Equal(t, []string{"/mcp/live.sock"}, unixListeners(server.Unix))
}

func TestClassifyUnix(t *testing.T) {
	volume := "/var/lib/docker/volumes/evaligator_live-socket/_data"
	containers := []containerUnix{
		{NodeID: "dashboard", Sockets: parseProbeSection(liveUnixClient).Unix, Mounts: []mountInfo{{Source: volume, Destination: "/mcp"}}},
		{NodeID: "mcp-live", Sockets: parseProbeSection(liveUnixServer).Unix, Mounts: []mountInfo{{Source: volume, Destination: "/mcp"}}},
		// an unrelated container that happens to listen on the same path
		{NodeID: "decoy", Sockets: parseProbeSection(liveUnixServer).Unix, Mounts: []mountInfo{{Source: "/elsewhere", Destination: "/mcp"}}},
	}
	conns := classifyUnix(containers)
	assert.Len(t, conns, 2)
	for _, conn := range conns {
		assert.Equal(t, unixConn{From: "dashboard", To: "mcp-live", Path: "/mcp/live.sock"}, conn)
	}
}
