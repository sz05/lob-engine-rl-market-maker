// Command dashboard is a terminal UI (Step 4.2) that polls the REST gateway
// and renders live order-book depth, mid/last price, a client-side OFI readout
// (Cont level-1 rule), and a recent-trades count for a selected symbol.
//
// It never talks to the engine directly: it only speaks HTTP/JSON to the
// gateway (default http://localhost:8090, override via LOB_ADDR). If the
// gateway is down it shows a "waiting for server" state instead of crashing.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const (
	defaultAddr = "http://localhost:8090"
	pollEvery   = 500 * time.Millisecond
	depth       = 10
)

// ----- JSON shapes (must match gateway/server.go) -----

type levelJSON struct {
	Price  float64 `json:"price"`
	Volume uint64  `json:"volume"`
}

type bookJSON struct {
	Symbol    string      `json:"symbol"`
	Bids      []levelJSON `json:"bids"`
	Asks      []levelJSON `json:"asks"`
	LastTrade *float64    `json:"lastTrade"`
	Spread    float64     `json:"spread"`
}

type recentTradeJSON struct {
	Price     float64 `json:"price"`
	Quantity  uint64  `json:"quantity"`
	TakerSide string  `json:"takerSide"`
	Timestamp int64   `json:"timestamp"`
}

// ----- client -----

type client struct {
	addr string
	http *http.Client
}

func newClient(addr string) *client {
	return &client{addr: addr, http: &http.Client{Timeout: 2 * time.Second}}
}

func (c *client) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.addr+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d for %s", resp.StatusCode, path)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ----- messages -----

type symbolsMsg struct {
	symbols []string
	err     error
}

type pollMsg struct {
	book   bookJSON
	trades []recentTradeJSON
	err    error
}

type tickMsg struct{}

// ----- model -----

type model struct {
	cli   *client
	addr  string
	ready bool // have we ever successfully reached the server?

	symbols []string
	symIdx  int

	book       bookJSON
	trades     []recentTradeJSON
	lastErr    error
	updatedAt  time.Time
	tradeCount int

	// OFI state (Cont level-1): track previous best bid/ask + volumes.
	haveOFI    bool
	prevBidPx  float64
	prevBidVol uint64
	prevAskPx  float64
	prevAskVol uint64
	ofi        int64 // running cumulative OFI since start of this symbol

	width  int
	height int
}

func initialModel(addr string) model {
	return model{cli: newClient(addr), addr: addr, width: 80, height: 24}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(fetchSymbolsCmd(m.cli), tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

func fetchSymbolsCmd(c *client) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var syms []string
		err := c.getJSON(ctx, "/api/symbols", &syms)
		return symbolsMsg{symbols: syms, err: err}
	}
}

func pollCmd(c *client, symbol string) tea.Cmd {
	return func() tea.Msg {
		if symbol == "" {
			return pollMsg{err: fmt.Errorf("no symbol")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var b bookJSON
		if err := c.getJSON(ctx, fmt.Sprintf("/api/book/%s?depth=%d", symbol, depth), &b); err != nil {
			return pollMsg{err: err}
		}
		var t []recentTradeJSON
		// Trades are best-effort; a failure here should not blank the book.
		_ = c.getJSON(ctx, "/api/trades/"+symbol, &t)
		return pollMsg{book: b, trades: t}
	}
}

func (m *model) currentSymbol() string {
	if len(m.symbols) == 0 {
		return ""
	}
	return m.symbols[m.symIdx]
}

// resetForSymbol clears per-symbol state (OFI baseline, trade count) when the
// user cycles symbols so stats don't bleed across instruments.
func (m *model) resetForSymbol() {
	m.haveOFI = false
	m.ofi = 0
	m.tradeCount = 0
	m.book = bookJSON{}
	m.trades = nil
}

// updateOFI applies the Cont et al. level-1 order-flow-imbalance rule using the
// previous and current best bid/ask price+volume.
//
//	e_bid = ( P_b >= P_b' ) * q_b  - ( P_b <= P_b' ) * q_b'
//	e_ask = ( P_a <= P_a' ) * q_a  - ( P_a >= P_a' ) * q_a'
//	OFI  += e_bid - e_ask
func (m *model) updateOFI(b bookJSON) {
	var bidPx, askPx float64
	var bidVol, askVol uint64
	if len(b.Bids) > 0 {
		bidPx, bidVol = b.Bids[0].Price, b.Bids[0].Volume
	}
	if len(b.Asks) > 0 {
		askPx, askVol = b.Asks[0].Price, b.Asks[0].Volume
	}

	if m.haveOFI {
		var eBid, eAsk int64
		switch {
		case bidPx > m.prevBidPx:
			eBid = int64(bidVol)
		case bidPx == m.prevBidPx:
			eBid = int64(bidVol) - int64(m.prevBidVol)
		default: // bidPx < prev
			eBid = -int64(m.prevBidVol)
		}
		switch {
		case askPx < m.prevAskPx:
			eAsk = int64(askVol)
		case askPx == m.prevAskPx:
			eAsk = int64(askVol) - int64(m.prevAskVol)
		default: // askPx > prev
			eAsk = -int64(m.prevAskVol)
		}
		m.ofi += eBid - eAsk
	}

	m.prevBidPx, m.prevBidVol = bidPx, bidVol
	m.prevAskPx, m.prevAskVol = askPx, askVol
	m.haveOFI = true
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "right", "n":
			if len(m.symbols) > 0 {
				m.symIdx = (m.symIdx + 1) % len(m.symbols)
				m.resetForSymbol()
				return m, pollCmd(m.cli, m.currentSymbol())
			}
		case "left", "p":
			if len(m.symbols) > 0 {
				m.symIdx = (m.symIdx - 1 + len(m.symbols)) % len(m.symbols)
				m.resetForSymbol()
				return m, pollCmd(m.cli, m.currentSymbol())
			}
		}
		return m, nil

	case tickMsg:
		// Every tick: poll the book. If we have no symbols yet, retry fetching
		// them (covers the "server started late" case).
		cmds := []tea.Cmd{tickCmd()}
		if len(m.symbols) == 0 {
			cmds = append(cmds, fetchSymbolsCmd(m.cli))
		} else {
			cmds = append(cmds, pollCmd(m.cli, m.currentSymbol()))
		}
		return m, tea.Batch(cmds...)

	case symbolsMsg:
		if msg.err != nil {
			m.lastErr = msg.err
			return m, nil
		}
		m.lastErr = nil
		m.ready = true
		// Preserve selection across refreshes when possible.
		prev := m.currentSymbol()
		m.symbols = msg.symbols
		m.symIdx = 0
		if prev != "" {
			for i, s := range m.symbols {
				if s == prev {
					m.symIdx = i
					break
				}
			}
		}
		if len(m.symbols) > 0 {
			return m, pollCmd(m.cli, m.currentSymbol())
		}
		return m, nil

	case pollMsg:
		if msg.err != nil {
			m.lastErr = msg.err
			return m, nil
		}
		m.lastErr = nil
		m.ready = true
		m.updateOFI(msg.book)
		m.book = msg.book
		m.trades = msg.trades
		m.tradeCount = len(msg.trades)
		m.updatedAt = time.Now()
		return m, nil
	}
	return m, nil
}

// ----- styles -----

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Background(lipgloss.Color("57")).Padding(0, 1)
	askStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	bidStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("46"))
	spreadStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("244")).Italic(true)
	labelStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	valueStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
	posStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("46")).Bold(true)
	negStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true)
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	helpStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	panelStyle   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	symbolActive = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(lipgloss.Color("46")).Padding(0, 1)
	symbolIdle   = lipgloss.NewStyle().Foreground(lipgloss.Color("244")).Padding(0, 1)
)

func (m model) View() string {
	var b strings.Builder

	title := titleStyle.Render(" LOB DASHBOARD ")
	b.WriteString(title + "  " + helpStyle.Render(m.addr))
	b.WriteString("\n\n")

	// Not-ready / waiting state.
	if !m.ready {
		b.WriteString(warnStyle.Render(fmt.Sprintf("⏳ waiting for server on %s ...", m.addr)))
		if m.lastErr != nil {
			b.WriteString("\n" + helpStyle.Render(m.lastErr.Error()))
		}
		b.WriteString("\n\n" + helpStyle.Render("q/ctrl+c quit"))
		return b.String()
	}

	if len(m.symbols) == 0 {
		b.WriteString(warnStyle.Render("connected, but no symbols reported by /api/symbols"))
		b.WriteString("\n\n" + helpStyle.Render("q/ctrl+c quit"))
		return b.String()
	}

	// Symbol selector tabs.
	var tabs []string
	for i, s := range m.symbols {
		if i == m.symIdx {
			tabs = append(tabs, symbolActive.Render(s))
		} else {
			tabs = append(tabs, symbolIdle.Render(s))
		}
	}
	b.WriteString(strings.Join(tabs, " "))
	b.WriteString("\n\n")

	// Panels side by side: book | stats.
	book := m.renderBook()
	stats := m.renderStats()
	b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top,
		panelStyle.Render(book),
		"  ",
		panelStyle.Render(stats),
	))

	b.WriteString("\n\n")
	if m.lastErr != nil {
		b.WriteString(warnStyle.Render("⚠ "+m.lastErr.Error()) + "\n")
	}
	b.WriteString(helpStyle.Render("←/→ or n/p cycle symbol   ·   q/ctrl+c quit"))
	return b.String()
}

func (m model) renderBook() string {
	var b strings.Builder
	b.WriteString(valueStyle.Render(fmt.Sprintf("%s Order Book", m.book.Symbol)) + "\n")
	b.WriteString(labelStyle.Render(fmt.Sprintf("%10s %12s", "PRICE", "VOLUME")) + "\n")

	// Asks: show descending (highest at top, best/lowest just above spread).
	asks := append([]levelJSON(nil), m.book.Asks...)
	sort.Slice(asks, func(i, j int) bool { return asks[i].Price > asks[j].Price })
	maxVol := maxVolume(m.book.Bids, m.book.Asks)
	for _, a := range asks {
		b.WriteString(askStyle.Render(fmt.Sprintf("%10s %12d", fmtPx(a.Price), a.Volume)))
		b.WriteString(" " + bar(a.Volume, maxVol, askStyle))
		b.WriteString("\n")
	}

	// Spread line.
	b.WriteString(spreadStyle.Render(fmt.Sprintf("──── spread %s ────", fmtPx(m.book.Spread))) + "\n")

	// Bids: descending (best/highest at top just below spread).
	bids := append([]levelJSON(nil), m.book.Bids...)
	sort.Slice(bids, func(i, j int) bool { return bids[i].Price > bids[j].Price })
	for _, bd := range bids {
		b.WriteString(bidStyle.Render(fmt.Sprintf("%10s %12d", fmtPx(bd.Price), bd.Volume)))
		b.WriteString(" " + bar(bd.Volume, maxVol, bidStyle))
		b.WriteString("\n")
	}
	if len(asks) == 0 && len(bids) == 0 {
		b.WriteString(helpStyle.Render("(empty book)") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m model) renderStats() string {
	var b strings.Builder
	b.WriteString(valueStyle.Render("Stats") + "\n\n")

	mid, hasMid := m.mid()
	if hasMid {
		b.WriteString(labelStyle.Render("Mid    ") + valueStyle.Render(fmtPx(mid)) + "\n")
	} else {
		b.WriteString(labelStyle.Render("Mid    ") + helpStyle.Render("n/a") + "\n")
	}

	b.WriteString(labelStyle.Render("Spread ") + valueStyle.Render(fmtPx(m.book.Spread)) + "\n")

	if m.book.LastTrade != nil {
		b.WriteString(labelStyle.Render("Last   ") + valueStyle.Render(fmtPx(*m.book.LastTrade)) + "\n")
	} else {
		b.WriteString(labelStyle.Render("Last   ") + helpStyle.Render("n/a") + "\n")
	}

	// OFI readout (Cont level-1).
	ofiStr := fmt.Sprintf("%+d", m.ofi)
	var ofiRendered string
	switch {
	case m.ofi > 0:
		ofiRendered = posStyle.Render(ofiStr + " ▲ buy")
	case m.ofi < 0:
		ofiRendered = negStyle.Render(ofiStr + " ▼ sell")
	default:
		ofiRendered = valueStyle.Render(ofiStr)
	}
	b.WriteString("\n" + labelStyle.Render("OFI    ") + ofiRendered + "\n")
	b.WriteString(helpStyle.Render("(Cont L1, cumulative)") + "\n")

	b.WriteString("\n" + labelStyle.Render("Trades ") + valueStyle.Render(fmt.Sprintf("%d recent", m.tradeCount)) + "\n")

	if !m.updatedAt.IsZero() {
		b.WriteString("\n" + helpStyle.Render("updated "+m.updatedAt.Format("15:04:05")))
	}
	return b.String()
}

func (m model) mid() (float64, bool) {
	if len(m.book.Bids) == 0 || len(m.book.Asks) == 0 {
		return 0, false
	}
	return (m.book.Bids[0].Price + m.book.Asks[0].Price) / 2, true
}

// ----- helpers -----

func fmtPx(p float64) string { return fmt.Sprintf("$%.2f", p) }

func maxVolume(bids, asks []levelJSON) uint64 {
	var mx uint64
	for _, l := range bids {
		if l.Volume > mx {
			mx = l.Volume
		}
	}
	for _, l := range asks {
		if l.Volume > mx {
			mx = l.Volume
		}
	}
	return mx
}

func bar(vol, max uint64, style lipgloss.Style) string {
	if max == 0 {
		return ""
	}
	const width = 12
	n := int(vol * width / max)
	if n == 0 && vol > 0 {
		n = 1
	}
	return style.Render(strings.Repeat("█", n))
}

func main() {
	addr := os.Getenv("LOB_ADDR")
	if addr == "" {
		addr = defaultAddr
	}
	addr = strings.TrimRight(addr, "/")

	p := tea.NewProgram(initialModel(addr), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "dashboard error:", err)
		os.Exit(1)
	}
}
