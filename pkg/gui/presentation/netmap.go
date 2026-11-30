package presentation

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jesseduffield/lazydocker/pkg/commands"
)

// NetMapView is everything RenderNetMap needs to draw one frame.
type NetMapView struct {
	Snapshot *commands.NetMapSnapshot
	Width    int
	Selected map[string]bool // node IDs to highlight
	Network  string          // only show containers on this network ("" = all)
	Frame    int             // animation frame, advances a few times per second
	Now      time.Time
}

// ---------------------------------------------------------------------------
// styles

type cellStyle uint8

const (
	stNone cellStyle = iota
	stMuted
	stBold
	stSelected
	stNew
	stGone
	stPseudo
	stEdgeStale
	stEdgeRecent
	stEdgeOpen
	stEdgeConnecting
	stEdgeActive
	stEdgeDot
	stLive
	stProject0
	stProject1
	stProject2
	stProject3
	stProject4
)

var styleCodes = map[cellStyle]string{
	stMuted:          "90",
	stBold:           "1",
	stSelected:       "1;33",
	stNew:            "1;32",
	stGone:           "31",
	stPseudo:         "35",
	stEdgeStale:      "90",
	stEdgeRecent:     "37",
	stEdgeOpen:       "36",
	stEdgeConnecting: "31",
	stEdgeActive:     "32",
	stEdgeDot:        "1;92",
	stLive:           "1;92",
	stProject0:       "36",
	stProject1:       "34",
	stProject2:       "96",
	stProject3:       "94",
	stProject4:       "37",
}

func projectStyle(project string) cellStyle {
	if project == "" {
		return stProject4
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(project))
	return stProject0 + cellStyle(h.Sum32()%4)
}

func paint(style cellStyle, s string) string {
	code, ok := styleCodes[style]
	if !ok || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// ---------------------------------------------------------------------------
// canvas

const (
	dirUp uint8 = 1 << iota
	dirDown
	dirLeft
	dirRight
)

var lineRunes = map[uint8]rune{
	dirLeft: '─', dirRight: '─', dirLeft | dirRight: '─',
	dirUp: '│', dirDown: '│', dirUp | dirDown: '│',
	dirDown | dirRight: '┌', dirDown | dirLeft: '┐', dirUp | dirRight: '└', dirUp | dirLeft: '┘',
	dirUp | dirDown | dirRight: '├', dirUp | dirDown | dirLeft: '┤',
	dirLeft | dirRight | dirDown: '┬', dirLeft | dirRight | dirUp: '┴',
	dirUp | dirDown | dirLeft | dirRight: '┼',
}

type cell struct {
	r     rune
	dirs  uint8
	fixed bool
	style cellStyle
}

type canvas struct {
	w, h  int
	cells [][]cell
}

func newCanvas(w, h int) *canvas {
	c := &canvas{w: w, h: h, cells: make([][]cell, h)}
	for y := range c.cells {
		c.cells[y] = make([]cell, w)
	}
	return c
}

func (c *canvas) in(x, y int) bool { return x >= 0 && y >= 0 && x < c.w && y < c.h }

func (c *canvas) set(x, y int, r rune, style cellStyle) {
	if !c.in(x, y) {
		return
	}
	c.cells[y][x] = cell{r: r, fixed: true, style: style}
}

func (c *canvas) text(x, y int, s string, style cellStyle) {
	for i, r := range []rune(s) {
		c.set(x+i, y, r, style)
	}
}

func (c *canvas) line(x, y int, dirs uint8, style cellStyle) {
	if !c.in(x, y) || c.cells[y][x].fixed {
		return
	}
	c.cells[y][x].dirs |= dirs
	c.cells[y][x].style = style
}

func (c *canvas) String() string {
	var out strings.Builder
	for y := 0; y < c.h; y++ {
		row := c.cells[y]
		end := len(row)
		for end > 0 && row[end-1].r == 0 && row[end-1].dirs == 0 {
			end--
		}
		current := stNone
		for x := 0; x < end; x++ {
			cl := row[x]
			r := cl.r
			if !cl.fixed {
				r = lineRunes[cl.dirs]
			}
			if r == 0 {
				r = ' '
			}
			if cl.style != current {
				if current != stNone {
					out.WriteString("\x1b[0m")
				}
				if code, ok := styleCodes[cl.style]; ok {
					out.WriteString("\x1b[" + code + "m")
				}
				current = cl.style
			}
			out.WriteRune(r)
		}
		if current != stNone {
			out.WriteString("\x1b[0m")
		}
		out.WriteByte('\n')
	}
	return out.String()
}

// ---------------------------------------------------------------------------
// layout model

type lnode struct {
	id      string
	node    *commands.NetMapNode // nil for a dummy (a long link passing through a column)
	layer   int
	order   float64
	x, y    int
	w, h    int
	lines   []string
	inSegs  []*segment
	outSegs []*segment
}

func (n *lnode) dummy() bool { return n.node == nil }

func (n *lnode) centerY() int { return n.y + n.h/2 }

type segment struct {
	left, right   *lnode
	link          *link
	leftY, rightY int
	channelX      int
}

type link struct {
	edge     *commands.NetMapEdge
	from, to string
	reversed bool // the arrow points right-to-left
	chain    []*lnode
	segs     []*segment
	state    cellStyle
	label    string
}

func edgeState(edge *commands.NetMapEdge, now time.Time) cellStyle {
	switch {
	case edge.Established+edge.Closing+edge.Connecting > 0 && now.Sub(edge.LastActive) < 2500*time.Millisecond:
		return stEdgeActive
	case edge.Connecting > 0 && edge.Established == 0:
		return stEdgeConnecting
	case edge.Established > 0:
		return stEdgeOpen
	case edge.Closing > 0:
		return stEdgeRecent
	default:
		return stEdgeStale
	}
}

var stateRank = map[cellStyle]int{stEdgeStale: 0, stEdgeRecent: 1, stEdgeOpen: 2, stEdgeConnecting: 3, stEdgeActive: 4}

// ---------------------------------------------------------------------------
// entry point

func RenderNetMap(view NetMapView) string {
	snap := view.Snapshot
	if view.Now.IsZero() {
		view.Now = time.Now()
	}
	if snap == nil {
		return "\n  " + paint(stLive, "●") + " starting the live network map…\n\n" +
			paint(stMuted, "  The first sample starts a small helper container (lazydocker-netmap-probe-…, busybox)\n  that reads each container's TCP and unix socket tables. It is removed when lazydocker exits.\n")
	}

	nodes, edges := filterMap(snap, view.Network)

	var out strings.Builder
	out.WriteString(header(snap, view, nodes, edges))

	connected := map[string]bool{}
	for i := range edges {
		connected[edges[i].From] = true
		connected[edges[i].To] = true
	}
	var linked, idle []*commands.NetMapNode
	for i := range nodes {
		if connected[nodes[i].ID] {
			linked = append(linked, &nodes[i])
		} else {
			idle = append(idle, &nodes[i])
		}
	}

	if len(nodes) == 0 {
		if view.Network != "" {
			out.WriteString("\n  No running containers on network " + view.Network + ".\n")
		} else {
			out.WriteString("\n  No running containers.\n")
		}
		return out.String()
	}

	if len(linked) > 0 {
		out.WriteString(renderGraph(linked, edges, view))
	} else {
		out.WriteString(paint(stMuted, "\n  No TCP connections between containers yet. Links appear here as soon as one opens.\n"))
	}

	if len(idle) > 0 {
		out.WriteString("\n" + paint(stMuted, "  no connections") + "\n")
		out.WriteString(renderIdle(idle, view))
	}

	if len(edges) > 0 {
		out.WriteString(linkTable(snap, nodes, edges, view))
	}
	return out.String()
}

func filterMap(snap *commands.NetMapSnapshot, network string) ([]commands.NetMapNode, []commands.NetMapEdge) {
	if network == "" {
		return snap.Nodes, snap.Edges
	}
	keep := map[string]bool{}
	for _, node := range snap.Nodes {
		if node.Kind != commands.NetMapContainerNode {
			continue
		}
		for _, name := range node.Networks {
			if name == network {
				keep[node.ID] = true
			}
		}
	}
	var edges []commands.NetMapEdge
	for _, edge := range snap.Edges {
		fromOK := keep[edge.From] || edge.From == commands.NetMapHostID || edge.From == commands.NetMapExternalID
		toOK := keep[edge.To] || edge.To == commands.NetMapHostID || edge.To == commands.NetMapExternalID
		if fromOK && toOK && (keep[edge.From] || keep[edge.To]) {
			edges = append(edges, edge)
			keep[edge.From], keep[edge.To] = true, true
		}
	}
	var nodes []commands.NetMapNode
	for _, node := range snap.Nodes {
		if keep[node.ID] {
			nodes = append(nodes, node)
		}
	}
	return nodes, edges
}

func header(snap *commands.NetMapSnapshot, view NetMapView, nodes []commands.NetMapNode, edges []commands.NetMapEdge) string {
	containers, gone := 0, 0
	for _, node := range nodes {
		if node.Kind == commands.NetMapContainerNode {
			if node.GoneAt.IsZero() {
				containers++
			} else {
				gone++
			}
		}
	}
	live := 0
	for i := range edges {
		if edges[i].Established+edges[i].Connecting > 0 {
			live++
		}
	}
	dot := paint(stLive, "●")
	if view.Frame%4 >= 2 {
		dot = paint(stEdgeActive, "○")
	}
	age := view.Now.Sub(snap.At)
	parts := []string{
		fmt.Sprintf("%d running", containers),
		fmt.Sprintf("%d open links", live),
	}
	if gone > 0 {
		parts = append(parts, fmt.Sprintf("%d just stopped", gone))
	}
	if view.Network != "" {
		parts = append(parts, "network "+view.Network)
	}
	parts = append(parts, fmt.Sprintf("updated %.1fs ago", age.Seconds()))

	var out strings.Builder
	out.WriteString(" " + dot + " " + paint(stBold, "LIVE NETWORK MAP") + "  " + paint(stMuted, strings.Join(parts, " · ")) + "\n")
	out.WriteString(" " + paint(stEdgeOpen, "──▶") + " open   " +
		paint(stEdgeDot, "•") + paint(stEdgeActive, "─▶") + " traffic/new conns   " +
		paint(stEdgeConnecting, "──▶") + " no answer   " +
		paint(stEdgeRecent, "──▶") + " just closed   " +
		paint(stEdgeStale, "──▶") + " idle <30s   " +
		paint(stMuted, "arrow = client → server:port (unix = unix socket)") + "\n")
	if snap.Warning != "" {
		out.WriteString(" " + paint(stGone, "! "+snap.Warning) + "\n")
	}
	return out.String()
}

// ---------------------------------------------------------------------------
// graph layout

const (
	minBoxW      = 16
	maxBoxW      = 30
	labelReserve = 9
	rowGap       = 1
)

func renderGraph(nodes []*commands.NetMapNode, edges []commands.NetMapEdge, view NetMapView) string {
	byID := map[string]*lnode{}
	var all []*lnode
	for i, node := range nodes {
		ln := &lnode{id: node.ID, node: node, order: float64(i)}
		ln.lines = boxLines(node, view)
		byID[node.ID] = ln
		all = append(all, ln)
	}

	// links, drawn least important first
	links := make([]*link, 0, len(edges))
	for i := range edges {
		edge := &edges[i]
		if byID[edge.From] == nil || byID[edge.To] == nil {
			continue
		}
		label := portLabel(edge)
		links = append(links, &link{edge: edge, from: edge.From, to: edge.To, state: edgeState(edge, view.Now), label: label})
	}

	// break cycles: a link that points back up the DFS stack is drawn reversed
	adj := map[string][]*link{}
	for _, l := range links {
		adj[l.from] = append(adj[l.from], l)
	}
	visit := map[string]int{} // 0 new, 1 on stack, 2 done
	var dfs func(id string)
	dfs = func(id string) {
		visit[id] = 1
		for _, l := range adj[id] {
			switch visit[l.to] {
			case 0:
				dfs(l.to)
			case 1:
				l.reversed = true
			}
		}
		visit[id] = 2
	}
	// start from the host and pure clients so they end up on the left
	starts := append([]*lnode(nil), all...)
	inDegree := map[string]int{}
	for _, l := range links {
		inDegree[l.to]++
	}
	sort.SliceStable(starts, func(i, j int) bool {
		return inDegree[starts[i].id] < inDegree[starts[j].id]
	})
	for _, n := range starts {
		if visit[n.id] == 0 {
			dfs(n.id)
		}
	}

	// effective direction: left -> right
	type pair struct{ l, r string }
	ends := func(l *link) pair {
		if l.reversed {
			return pair{l.to, l.from}
		}
		return pair{l.from, l.to}
	}

	// longest-path layering
	succ := map[string][]string{}
	pred := map[string][]string{}
	indeg := map[string]int{}
	for _, l := range links {
		p := ends(l)
		succ[p.l] = append(succ[p.l], p.r)
		pred[p.r] = append(pred[p.r], p.l)
		indeg[p.r]++
	}
	var queue []string
	for _, n := range all {
		if indeg[n.id] == 0 {
			queue = append(queue, n.id)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, next := range succ[id] {
			if byID[next].layer < byID[id].layer+1 {
				byID[next].layer = byID[id].layer + 1
			}
			indeg[next]--
			if indeg[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	// pull pure clients next to the servers they use
	for _, n := range all {
		if len(pred[n.id]) > 0 || len(succ[n.id]) == 0 {
			continue
		}
		minLayer := 1 << 30
		for _, next := range succ[n.id] {
			if byID[next].layer < minLayer {
				minLayer = byID[next].layer
			}
		}
		n.layer = minLayer - 1
	}
	minLayer, maxLayer := 1<<30, 0
	for _, n := range all {
		if n.layer < minLayer {
			minLayer = n.layer
		}
	}
	for _, n := range all {
		n.layer -= minLayer
		if n.layer > maxLayer {
			maxLayer = n.layer
		}
	}

	// chains with dummy nodes for long links
	layers := make([][]*lnode, maxLayer+1)
	for _, n := range all {
		layers[n.layer] = append(layers[n.layer], n)
	}
	for _, l := range links {
		p := ends(l)
		left, right := byID[p.l], byID[p.r]
		chain := []*lnode{left}
		for layer := left.layer + 1; layer < right.layer; layer++ {
			d := &lnode{id: fmt.Sprintf("~%s~%d", l.edge.Key(), layer), layer: layer, order: left.order, h: 1}
			layers[layer] = append(layers[layer], d)
			chain = append(chain, d)
		}
		chain = append(chain, right)
		l.chain = chain
		for i := 0; i+1 < len(chain); i++ {
			s := &segment{left: chain[i], right: chain[i+1], link: l}
			chain[i].outSegs = append(chain[i].outSegs, s)
			chain[i+1].inSegs = append(chain[i+1].inSegs, s)
			l.segs = append(l.segs, s)
		}
	}

	// order within layers: barycenter sweeps
	renumber := func(layer []*lnode) {
		for i, n := range layer {
			n.order = float64(i)
		}
	}
	for _, layer := range layers {
		sort.SliceStable(layer, func(i, j int) bool { return layer[i].order < layer[j].order })
		renumber(layer)
	}
	bary := func(n *lnode, useIn bool) (float64, bool) {
		segs := n.outSegs
		if useIn {
			segs = n.inSegs
		}
		if len(segs) == 0 {
			return 0, false
		}
		sum := 0.0
		for _, s := range segs {
			if useIn {
				sum += s.left.order
			} else {
				sum += s.right.order
			}
		}
		return sum / float64(len(segs)), true
	}
	for iter := 0; iter < 6; iter++ {
		down := iter%2 == 0
		for k := range layers {
			idx := k
			if !down {
				idx = len(layers) - 1 - k
			}
			layer := layers[idx]
			keys := make(map[*lnode]float64, len(layer))
			for _, n := range layer {
				if b, ok := bary(n, down); ok {
					keys[n] = b
				} else {
					keys[n] = n.order
				}
			}
			sort.SliceStable(layer, func(i, j int) bool { return keys[layer[i]] < keys[layer[j]] })
			renumber(layer)
		}
	}

	// sizes
	colW := make([]int, len(layers))
	for li, layer := range layers {
		colW[li] = minBoxW
		for _, n := range layer {
			if n.dummy() {
				continue
			}
			w := 4
			for _, line := range n.lines {
				if len([]rune(line))+4 > w {
					w = len([]rune(line)) + 4
				}
			}
			if title := boxTitle(n.node); title != "" && len([]rune(title))+6 > w {
				w = len([]rune(title)) + 6
			}
			if w < minBoxW {
				w = minBoxW
			}
			if w > maxBoxW {
				w = maxBoxW
			}
			n.w = w
			rows := len(n.lines)
			if len(n.inSegs) > rows {
				rows = len(n.inSegs)
			}
			if len(n.outSegs) > rows {
				rows = len(n.outSegs)
			}
			n.h = rows + 2
			if w > colW[li] {
				colW[li] = w
			}
		}
	}

	// x: columns, with routing channels and label room in each gap
	colX := make([]int, len(layers))
	gapSegs := make([][]*segment, len(layers))
	x := 1
	for li, layer := range layers {
		colX[li] = x
		for _, n := range layer {
			n.x = x
			if n.dummy() {
				n.w = colW[li]
			}
		}
		if li == len(layers)-1 {
			break
		}
		for _, n := range layer {
			gapSegs[li] = append(gapSegs[li], n.outSegs...)
		}
		stub := 2
		for _, s := range gapSegs[li] {
			if s.link.reversed && s.left == s.link.chain[0] {
				stub = labelReserve
			}
		}
		x += colW[li] + stub + 2*len(gapSegs[li]) + labelReserve
	}
	totalW := x + colW[len(layers)-1] + 2

	// y: stack each column, centred on the tallest
	colH := make([]int, len(layers))
	maxH := 0
	for li, layer := range layers {
		y := 0
		for _, n := range layer {
			n.y = y
			y += n.h + rowGap
		}
		colH[li] = y - rowGap
		if colH[li] > maxH {
			maxH = colH[li]
		}
	}
	for li, layer := range layers {
		offset := (maxH - colH[li]) / 2
		for _, n := range layer {
			n.y += offset
		}
	}

	// attachment rows on box sides
	attach := func(n *lnode, segs []*segment, outgoing bool) {
		if n.dummy() {
			for _, s := range segs {
				if outgoing {
					s.leftY = n.y
				} else {
					s.rightY = n.y
				}
			}
			return
		}
		sorted := append([]*segment(nil), segs...)
		sort.SliceStable(sorted, func(i, j int) bool {
			if outgoing {
				return sorted[i].right.centerY() < sorted[j].right.centerY()
			}
			return sorted[i].left.centerY() < sorted[j].left.centerY()
		})
		inner := n.h - 2
		for k, s := range sorted {
			row := n.y + 1 + (k*inner+inner/2)/len(sorted)
			if outgoing {
				s.leftY = row
			} else {
				s.rightY = row
			}
		}
	}
	for _, n := range append(all, dummiesOf(layers)...) {
		attach(n, n.outSegs, true)
		attach(n, n.inSegs, false)
	}

	// channels: order by the row the segment leaves from
	for li, segs := range gapSegs {
		sort.SliceStable(segs, func(i, j int) bool {
			if segs[i].leftY != segs[j].leftY {
				return segs[i].leftY < segs[j].leftY
			}
			return segs[i].rightY < segs[j].rightY
		})
		stub := 2
		for _, s := range segs {
			if s.link.reversed && s.left == s.link.chain[0] {
				stub = labelReserve
			}
		}
		for k, s := range segs {
			s.channelX = colX[li] + colW[li] + stub + 2*k
		}
	}

	cv := newCanvas(totalW, maxH+1)

	// boxes first, so links can't overwrite them
	for _, n := range all {
		drawBox(cv, n, view)
	}

	sort.SliceStable(links, func(i, j int) bool { return stateRank[links[i].state] < stateRank[links[j].state] })
	for _, l := range links {
		drawLink(cv, l, view)
	}
	return cv.String()
}

func dummiesOf(layers [][]*lnode) []*lnode {
	var out []*lnode
	for _, layer := range layers {
		for _, n := range layer {
			if n.dummy() {
				out = append(out, n)
			}
		}
	}
	return out
}

type point struct{ x, y int }

func linkPath(l *link) []point {
	var pts []point
	add := func(p point) {
		if len(pts) > 0 && pts[len(pts)-1] == p {
			return
		}
		pts = append(pts, p)
	}
	hline := func(x1, x2, y int) {
		step := 1
		if x2 < x1 {
			step = -1
		}
		for x := x1; ; x += step {
			add(point{x, y})
			if x == x2 {
				break
			}
		}
	}
	vline := func(x, y1, y2 int) {
		step := 1
		if y2 < y1 {
			step = -1
		}
		for y := y1; ; y += step {
			add(point{x, y})
			if y == y2 {
				break
			}
		}
	}
	for i, s := range l.segs {
		xL := s.left.x + s.left.w
		xR := s.right.x - 1
		if i > 0 { // leaving a dummy: run across its column first
			hline(s.left.x, xL, s.leftY)
		}
		hline(xL, s.channelX, s.leftY)
		vline(s.channelX, s.leftY, s.rightY)
		hline(s.channelX, xR, s.rightY)
	}
	if l.reversed {
		for i, j := 0, len(pts)-1; i < j; i, j = i+1, j-1 {
			pts[i], pts[j] = pts[j], pts[i]
		}
	}
	return pts
}

func dirBetween(a, b point) uint8 {
	switch {
	case b.x > a.x:
		return dirRight
	case b.x < a.x:
		return dirLeft
	case b.y > a.y:
		return dirDown
	default:
		return dirUp
	}
}

func drawLink(cv *canvas, l *link, view NetMapView) {
	pts := linkPath(l)
	if len(pts) < 2 {
		return
	}
	style := l.state
	source := l.chain[0]
	if l.reversed {
		source = l.chain[len(l.chain)-1]
	}

	// arrowhead and label at the target end
	last := pts[len(pts)-1]
	arrow := '▶'
	labelX := last.x - len([]rune(l.label))
	if l.reversed {
		arrow = '◀'
		labelX = last.x + 1
	}
	run := 0 // straight cells before the arrow on the same row
	for i := len(pts) - 2; i >= 0 && pts[i].y == last.y; i-- {
		run++
	}
	showLabel := run >= len([]rune(l.label))+1

	// lines
	for i := 0; i+1 < len(pts); i++ {
		d := dirBetween(pts[i], pts[i+1])
		cv.line(pts[i].x, pts[i].y, d, style)
		cv.line(pts[i+1].x, pts[i+1].y, opposite(d), style)
	}
	// join the source box border
	first := pts[0]
	if l.reversed {
		cv.line(first.x, first.y, dirRight, style)
		joinBorder(cv, first.x+1, first.y, '┤', '╢', source, view)
	} else {
		cv.line(first.x, first.y, dirLeft, style)
		joinBorder(cv, first.x-1, first.y, '├', '╟', source, view)
	}

	// traffic: dots flowing toward the target
	if style == stEdgeActive {
		for i := 0; i+1 < len(pts); i++ {
			if ((i-view.Frame)%4+4)%4 == 0 {
				p := pts[i]
				dirs := cv.cells[p.y][p.x].dirs
				straight := dirs == dirLeft|dirRight || dirs == dirUp|dirDown
				if !cv.cells[p.y][p.x].fixed && straight {
					cv.set(p.x, p.y, '•', stEdgeDot)
				}
			}
		}
	}

	if showLabel {
		cv.text(labelX, last.y, l.label, labelStyle(style))
	}
	cv.set(last.x, last.y, arrow, style)
}

func labelStyle(style cellStyle) cellStyle {
	if style == stEdgeActive {
		return stNew
	}
	return style
}

func joinBorder(cv *canvas, x, y int, single, double rune, n *lnode, view NetMapView) {
	if !cv.in(x, y) || n.dummy() {
		return
	}
	r := single
	borderStyle := cv.cells[y][x].style
	if view.Selected[n.id] {
		r = double
	}
	cv.set(x, y, r, borderStyle)
}

func opposite(d uint8) uint8 {
	switch d {
	case dirLeft:
		return dirRight
	case dirRight:
		return dirLeft
	case dirUp:
		return dirDown
	default:
		return dirUp
	}
}

// ---------------------------------------------------------------------------
// boxes

func displayName(node *commands.NetMapNode) string {
	if node.Service != "" && !node.OneOff {
		if node.Number != "" && !node.OneOff {
			return node.Service + "-" + node.Number
		}
		return node.Service
	}
	return node.Name
}

func boxTitle(node *commands.NetMapNode) string {
	switch node.Kind {
	case commands.NetMapHostNode:
		return "host"
	case commands.NetMapExternalNode:
		return "outside"
	}
	return node.Project
}

func boxTag(node *commands.NetMapNode, now time.Time) (string, cellStyle) {
	if !node.GoneAt.IsZero() {
		return "stopped " + shortDuration(now.Sub(node.GoneAt)) + " ago", stGone
	}
	var tags []string
	if node.Kind == commands.NetMapContainerNode && now.Sub(node.FirstSeen) < 15*time.Second {
		tags = append(tags, "NEW")
	}
	if node.OneOff {
		tags = append(tags, "one-off")
	}
	if len(tags) == 0 {
		return "", stNone
	}
	return strings.Join(tags, " · "), stNew
}

func boxLines(node *commands.NetMapNode, view NetMapView) []string {
	switch node.Kind {
	case commands.NetMapHostNode:
		return []string{"docker host", "published ports,", "host.docker.internal"}
	case commands.NetMapExternalNode:
		lines := []string{"external"}
		for i, remote := range node.Remotes {
			if i == 3 {
				lines = append(lines, fmt.Sprintf("+%d more", len(node.Remotes)-3))
				break
			}
			lines = append(lines, remote)
		}
		return lines
	}
	lines := []string{displayName(node)}
	if !node.GoneAt.IsZero() {
		return append(lines, "")
	}
	if node.NoProbe {
		lines = append(lines, "sockets unreadable")
	} else if len(node.Listening)+len(node.UnixListening) > 0 {
		var ports []string
		for _, port := range node.Listening {
			ports = append(ports, ":"+strconv.Itoa(int(port)))
		}
		for _, path := range node.UnixListening {
			ports = append(ports, path[strings.LastIndex(path, "/")+1:])
		}
		lines = append(lines, "listens "+strings.Join(ports, " "))
	} else {
		lines = append(lines, "no listeners")
	}
	lines = append(lines, "↓"+formatRate(node.RxRate)+" ↑"+formatRate(node.TxRate))
	if len(node.Published) > 0 {
		lines = append(lines, "pub "+strings.Join(node.Published, " "))
	}
	return lines
}

func drawBox(cv *canvas, n *lnode, view NetMapView) {
	node := n.node
	selected := view.Selected[n.id]
	style := projectStyle(node.Project)
	if node.Kind != commands.NetMapContainerNode {
		style = stPseudo
	}
	if !node.GoneAt.IsZero() {
		style = stMuted
	}
	if selected {
		style = stSelected
	}
	h, v, tl, tr, bl, br := '─', '│', '┌', '┐', '└', '┘'
	if selected {
		h, v, tl, tr, bl, br = '═', '║', '╔', '╗', '╚', '╝'
	}
	x0, y0, x1, y1 := n.x, n.y, n.x+n.w-1, n.y+n.h-1
	for x := x0 + 1; x < x1; x++ {
		cv.set(x, y0, h, style)
		cv.set(x, y1, h, style)
	}
	for y := y0 + 1; y < y1; y++ {
		cv.set(x0, y, v, style)
		cv.set(x1, y, v, style)
		for x := x0 + 1; x < x1; x++ {
			cv.set(x, y, ' ', stNone)
		}
	}
	cv.set(x0, y0, tl, style)
	cv.set(x1, y0, tr, style)
	cv.set(x0, y1, bl, style)
	cv.set(x1, y1, br, style)

	inner := n.w - 4
	if title := boxTitle(node); title != "" {
		cv.text(x0+2, y0, " "+truncate(title, n.w-6)+" ", style)
	}
	if tag, tagStyle := boxTag(node, view.Now); tag != "" {
		tag = " " + truncate(tag, n.w-4) + " "
		cv.text(x1-len([]rune(tag)), y1, tag, tagStyle)
	}
	for i, line := range n.lines {
		if i >= n.h-2 {
			break
		}
		lineStyle := stMuted
		if i == 0 {
			lineStyle = stBold
			if selected {
				lineStyle = stSelected
			}
		}
		if !node.GoneAt.IsZero() {
			lineStyle = stMuted
		}
		cv.text(x0+2, y0+1+i, truncate(line, inner), lineStyle)
	}
}

func renderIdle(nodes []*commands.NetMapNode, view NetMapView) string {
	width := view.Width
	if width < 40 {
		width = 40
	}
	var boxes []*lnode
	for _, node := range nodes {
		ln := &lnode{id: node.ID, node: node, lines: boxLines(node, view)}
		w := minBoxW
		for _, line := range ln.lines {
			if len([]rune(line))+4 > w {
				w = len([]rune(line)) + 4
			}
		}
		if title := boxTitle(node); len([]rune(title))+6 > w {
			w = len([]rune(title)) + 6
		}
		if w > maxBoxW {
			w = maxBoxW
		}
		ln.w, ln.h = w, len(ln.lines)+2
		boxes = append(boxes, ln)
	}
	// flow layout
	x, y, rowH, maxY := 1, 0, 0, 0
	for _, b := range boxes {
		if x+b.w > width-1 && x > 1 {
			x, y = 1, y+rowH+rowGap
			rowH = 0
		}
		b.x, b.y = x, y
		x += b.w + 2
		if b.h > rowH {
			rowH = b.h
		}
		if b.y+b.h > maxY {
			maxY = b.y + b.h
		}
	}
	cv := newCanvas(width, maxY)
	for _, b := range boxes {
		drawBox(cv, b, view)
	}
	return cv.String()
}

// ---------------------------------------------------------------------------
// table

func linkTable(snap *commands.NetMapSnapshot, nodes []commands.NetMapNode, edges []commands.NetMapEdge, view NetMapView) string {
	names := map[string]string{}
	for i := range nodes {
		names[nodes[i].ID] = displayName(&nodes[i])
		if nodes[i].Kind == commands.NetMapContainerNode && nodes[i].Project != "" && nodes[i].Service != "" {
			names[nodes[i].ID] = nodes[i].Name
		}
	}
	sorted := append([]commands.NetMapEdge(nil), edges...)
	sort.SliceStable(sorted, func(i, j int) bool {
		si, sj := stateRank[edgeState(&sorted[i], view.Now)], stateRank[edgeState(&sorted[j], view.Now)]
		if si != sj {
			return si > sj
		}
		return sorted[i].Key() < sorted[j].Key()
	})

	nameW := 12
	for _, e := range sorted {
		for _, id := range []string{e.From, e.To} {
			if l := len([]rune(names[id])); l > nameW {
				nameW = l
			}
		}
	}
	if nameW > 36 {
		nameW = 36
	}

	var out strings.Builder
	out.WriteString("\n " + paint(stBold, "LINKS") + paint(stMuted, "  (client → server)") + "\n")
	head := fmt.Sprintf("   %-*s     %-*s %7s %5s %4s %7s %10s %6s", nameW, "FROM", nameW, "TO", "PORT", "OPEN", "NEW", "CLOSING", "RATE", "AGE")
	out.WriteString(paint(stMuted, head) + "\n")
	for _, e := range sorted {
		state := edgeState(&e, view.Now)
		marker := "  "
		if view.Selected[e.From] || view.Selected[e.To] {
			marker = paint(stSelected, "▸ ")
		}
		rate := "—"
		if snap.ByteAccounting {
			rate = formatRate(e.BytesPerSec) + "/s"
		}
		to := names[e.To]
		if e.To == commands.NetMapExternalID && len(e.Remotes) > 0 {
			to = e.Remotes[0]
		}
		from := names[e.From]
		if e.From == commands.NetMapHostID && len(e.Remotes) > 0 {
			from = "host " + e.Remotes[0]
		}
		row := fmt.Sprintf("%-*s %s %-*s %7s %5d %4d %7d %10s %6s",
			nameW, truncate(from, nameW),
			paint(state, "──▶"),
			nameW, truncate(to, nameW),
			portLabel(&e), e.Established, e.NewConns, e.Closing, rate, shortDuration(view.Now.Sub(e.FirstSeen)))
		if e.Unix != "" {
			row += paint(stMuted, "  "+e.Unix)
		}
		if e.Connecting > 0 {
			row += paint(stEdgeConnecting, fmt.Sprintf("  %d waiting for answer", e.Connecting))
		}
		out.WriteString(" " + marker + row + "\n")
	}
	if !snap.ByteAccounting {
		out.WriteString(paint(stMuted, "\n   RATE needs conntrack accounting in the Docker VM (off). Turn it on until the VM restarts:\n"+
			"   docker run --rm --privileged --net=host busybox sysctl -w net.netfilter.nf_conntrack_acct=1\n"))
	}
	return out.String()
}

// ---------------------------------------------------------------------------
// helpers

// portLabel is ":5432" for TCP and "unix" for a unix-socket link.
func portLabel(edge *commands.NetMapEdge) string {
	if edge.Unix != "" {
		return "unix"
	}
	return ":" + strconv.Itoa(int(edge.Port))
}

func truncate(s string, max int) string {
	r := []rune(s)
	if max <= 0 {
		return ""
	}
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	// keep the end: container names differ at the end (…-api-1)
	head := (max - 1) / 2
	tail := max - 1 - head
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}

func formatRate(bytesPerSec float64) string {
	switch {
	case bytesPerSec >= 1<<30:
		return fmt.Sprintf("%.1fG", bytesPerSec/(1<<30))
	case bytesPerSec >= 1<<20:
		return fmt.Sprintf("%.1fM", bytesPerSec/(1<<20))
	case bytesPerSec >= 1<<10:
		return fmt.Sprintf("%.1fK", bytesPerSec/(1<<10))
	default:
		return fmt.Sprintf("%.0fB", bytesPerSec)
	}
}

func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
