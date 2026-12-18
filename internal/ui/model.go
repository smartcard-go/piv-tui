// Package ui implements the Bubble Tea PIV smartcard dashboard, including
// live card watching, PIN prompt, physical ID card mockup, and portrait display.
package ui

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/smartcard-go/piv"
	"github.com/smartcard-go/piv-tui/internal/carddata"
	"github.com/smartcard-go/piv-tui/internal/termimg"
)

type viewState int

const (
	stateWaiting viewState = iota
	stateProbing
	statePIN
	stateLoading
	stateDashboard
)

// CardEvent mirrors a card insertion or removal on a reader.
type CardEvent struct {
	Reader  string
	Present bool
}

// Backend abstracts PC/SC watching and reading so --demo and tests work without hardware.
type Backend interface {
	Watch(ctx context.Context) <-chan CardEvent
	Probe(ctx context.Context, reader string) (*carddata.ProbeResult, error)
	ReadAll(ctx context.Context, reader string, ref piv.Reference, pin []byte) (*carddata.Snapshot, error)
}

type (
	cardEventMsg struct{ ev CardEvent }
	probeDoneMsg struct {
		reader string
		res    *carddata.ProbeResult
		err    error
	}
	readDoneMsg struct {
		reader string
		snap   *carddata.Snapshot
		err    error
	}
)

// portraitMarker is placed on the first cell of the reserved portrait area so
// we can compute its exact 1-based terminal (row, col) for Kitty/iTerm/Sixel.
const portraitMarker = "␆"
const (
	portraitCols = 18
	portraitRows = 9
)

var (
	colorAccent  = lipgloss.Color("#38BDF8")
	colorGold    = lipgloss.Color("#F59E0B")
	colorGreen   = lipgloss.Color("#22C55E")
	colorRed     = lipgloss.Color("#EF4444")
	colorMuted   = lipgloss.Color("#94A3B8")
	colorCardBG  = lipgloss.Color("#0F172A")
	colorCardHdr = lipgloss.Color("#1E3A8A")
	colorBorder  = lipgloss.Color("#334155")

	titleStyle = lipgloss.NewStyle().Bold(true).Foreground(colorAccent)
	mutedStyle = lipgloss.NewStyle().Foreground(colorMuted)
	okBadge    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#052E16")).Background(colorGreen).Padding(0, 1)
	warnBadge  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#451A03")).Background(colorGold).Padding(0, 1)
	errBadge   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#450A0A")).Background(colorRed).Padding(0, 1)
	infoBadge  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#082F49")).Background(colorAccent).Padding(0, 1)

	panelStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colorBorder).
			Padding(0, 1)

	sectionHdrStyle = lipgloss.NewStyle().Bold(true).Foreground(colorAccent).MarginBottom(0)
	keyStyle        = lipgloss.NewStyle().Foreground(colorMuted).Width(18)
	valStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("#F8FAFC"))
)

// Model is the Bubble Tea model for piv-tui.
type Model struct {
	ctx     context.Context
	cancel  context.CancelFunc
	backend Backend
	events  <-chan CardEvent

	width   int
	height  int
	state   viewState
	reader  string
	probe   *carddata.ProbeResult
	snap    *carddata.Snapshot
	notice  string
	errText string

	imgMode      termimg.Mode
	cachedBlocks string
	needClearImg bool

	spinner  spinner.Model
	pinInput textinput.Model
	viewport viewport.Model
	vpReady  bool
}

// New constructs a new PIV dashboard model.
func New(parent context.Context, backend Backend, imgMode termimg.Mode) *Model {
	ctx, cancel := context.WithCancel(parent)
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(colorAccent)

	ti := textinput.New()
	ti.Placeholder = "6–8 digits"
	ti.EchoMode = textinput.EchoPassword
	ti.EchoCharacter = '•'
	ti.CharLimit = 8
	ti.Width = 18

	return &Model{
		ctx:      ctx,
		cancel:   cancel,
		backend:  backend,
		events:   backend.Watch(ctx),
		state:    stateWaiting,
		imgMode:  imgMode,
		spinner:  sp,
		pinInput: ti,
		width:    100,
		height:   34,
	}
}

func waitEvent(ch <-chan CardEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return cardEventMsg{ev: ev}
	}
}

func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, waitEvent(m.events))
}

func (m *Model) resetToWaiting(notice string) {
	if m.snap != nil {
		m.snap.Clear()
		m.snap = nil
	}
	m.probe = nil
	m.reader = ""
	m.cachedBlocks = ""
	m.errText = ""
	m.notice = notice
	m.pinInput.SetValue("")
	m.pinInput.Blur()
	m.needClearImg = true
	m.state = stateWaiting
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		hdrH := 3
		vpH := max(6, m.height-hdrH)
		if !m.vpReady {
			m.viewport = viewport.New(m.width, vpH)
			m.vpReady = true
		} else {
			m.viewport.Width = m.width
			m.viewport.Height = vpH
		}
		m.needClearImg = true
		if m.state == stateDashboard {
			m.refreshViewport()
		}

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		if m.state == stateWaiting || m.state == stateProbing || m.state == stateLoading {
			cmds = append(cmds, cmd)
		}

	case cardEventMsg:
		cmds = append(cmds, waitEvent(m.events))
		ev := msg.ev
		if !ev.Present {
			if ev.Reader == m.reader && m.state != stateWaiting {
				m.resetToWaiting(fmt.Sprintf("Card removed from %s", ev.Reader))
				cmds = append(cmds, m.spinner.Tick)
			}
			return m, tea.Batch(cmds...)
		}
		// Card inserted while waiting: probe it.
		if m.state == stateWaiting {
			m.state = stateProbing
			m.reader = ev.Reader
			m.errText = ""
			m.notice = fmt.Sprintf("Inspecting card in %s…", ev.Reader)
			reader := ev.Reader
			cmds = append(cmds, m.spinner.Tick, func() tea.Msg {
				res, err := m.backend.Probe(m.ctx, reader)
				return probeDoneMsg{reader: reader, res: res, err: err}
			})
		}

	case probeDoneMsg:
		if msg.reader != m.reader || m.state != stateProbing {
			return m, tea.Batch(cmds...)
		}
		if msg.err != nil {
			m.resetToWaiting(fmt.Sprintf("Ignored non-PIV card in %s (%v)", msg.reader, msg.err))
			cmds = append(cmds, m.spinner.Tick)
			return m, tea.Batch(cmds...)
		}
		m.probe = msg.res
		m.notice = ""
		m.errText = ""
		m.pinInput.SetValue("")
		m.state = statePIN
		if !m.probe.PINStatus.Blocked {
			cmds = append(cmds, m.pinInput.Focus())
		}

	case readDoneMsg:
		if msg.reader != m.reader || (m.state != stateLoading && m.state != stateDashboard) {
			return m, tea.Batch(cmds...)
		}
		if msg.err != nil {
			if st, ok := piv.VerificationStatusOf(msg.err); ok && m.probe != nil {
				m.probe.PINStatus = st
				if st.Blocked {
					m.errText = "PIN is now blocked."
				} else {
					m.errText = fmt.Sprintf("Incorrect PIN (%d %s left).", st.Retries, plural(st.Retries, "try", "tries"))
				}
			} else {
				m.errText = msg.err.Error()
			}
			m.pinInput.SetValue("")
			m.state = statePIN
			if m.probe == nil || !m.probe.PINStatus.Blocked {
				cmds = append(cmds, m.pinInput.Focus())
			}
			return m, tea.Batch(cmds...)
		}
		m.snap = msg.snap
		m.cachedBlocks = ""
		if m.snap.Portrait != nil {
			m.cachedBlocks = termimg.RenderBlocks(m.snap.Portrait, portraitCols, portraitRows)
		}
		m.errText = ""
		m.needClearImg = true
		m.state = stateDashboard
		m.refreshViewport()
		m.viewport.GotoTop()

	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			m.cancel()
			return m, tea.Quit
		case "q":
			if m.state != statePIN {
				m.cancel()
				return m, tea.Quit
			}
		case "esc":
			if m.state == statePIN && m.probe != nil {
				// Skip PIN: read public objects only.
				cmds = append(cmds, m.startRead(nil))
				return m, tea.Batch(cmds...)
			}
		case "enter":
			if m.state == statePIN && m.probe != nil && !m.probe.PINStatus.Blocked {
				val := strings.TrimSpace(m.pinInput.Value())
				if len(val) < 6 || len(val) > 8 || !allDigits(val) {
					m.errText = "PIN must be 6 to 8 digits."
					return m, nil
				}
				pin := []byte(val)
				m.pinInput.SetValue("")
				m.pinInput.Blur()
				cmds = append(cmds, m.startRead(pin))
				return m, tea.Batch(cmds...)
			}
		case "i":
			if m.state == stateDashboard {
				m.imgMode = m.imgMode.Next()
				m.needClearImg = true
				m.refreshViewport()
				return m, nil
			}
		case "r":
			if m.state == stateDashboard && m.probe != nil {
				// Re-prompt for PIN to re-read.
				m.state = statePIN
				m.errText = ""
				m.needClearImg = true
				cmds = append(cmds, m.pinInput.Focus())
				return m, tea.Batch(cmds...)
			}
		}

		if m.state == statePIN {
			var cmd tea.Cmd
			m.pinInput, cmd = m.pinInput.Update(msg)
			cmds = append(cmds, cmd)
		} else if m.state == stateDashboard && m.vpReady {
			oldY := m.viewport.YOffset
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			if m.viewport.YOffset != oldY {
				m.needClearImg = true
			}
			cmds = append(cmds, cmd)
		}
	}

	return m, tea.Batch(cmds...)
}

func (m *Model) startRead(pin []byte) tea.Cmd {
	m.state = stateLoading
	m.errText = ""
	reader := m.reader
	ref := m.probe.PrimaryPIN
	return tea.Batch(m.spinner.Tick, func() tea.Msg {
		snap, err := m.backend.ReadAll(m.ctx, reader, ref, pin)
		return readDoneMsg{reader: reader, snap: snap, err: err}
	})
}

func (m *Model) refreshViewport() {
	if !m.vpReady || m.snap == nil {
		return
	}
	m.viewport.SetContent(m.renderDashboardBody())
}

func (m *Model) View() string {
	var prefix string
	if m.needClearImg {
		prefix = termimg.ClearOverlay()
		m.needClearImg = false
	}

	switch m.state {
	case stateWaiting:
		return prefix + m.renderCentered(m.renderWaiting())
	case stateProbing:
		return prefix + m.renderCentered(m.spinner.View()+" "+m.notice)
	case statePIN:
		return prefix + m.renderCentered(m.renderPINPrompt())
	case stateLoading:
		return prefix + m.renderCentered(m.spinner.View()+" Reading PIV card data…")
	case stateDashboard:
		if !m.vpReady {
			return prefix + m.renderDashboardBody()
		}
		header := m.renderHeader()
		body := m.viewport.View()
		frame := header + "\n" + body

		// Position overlay graphics (Kitty/iTerm2/Sixel) over the marker cell.
		if m.snap != nil && m.snap.Portrait != nil && m.imgMode.IsOverlay() {
			row, col, cleaned, found := locateAndStripMarker(frame, portraitMarker)
			if found && row >= 1 && row+portraitRows <= m.height+1 {
				return prefix + cleaned + termimg.RenderOverlay(m.imgMode, m.snap.Portrait, row, col, portraitCols, portraitRows)
			}
			return prefix + cleaned
		}
		_, _, cleaned, _ := locateAndStripMarker(frame, portraitMarker)
		return prefix + cleaned
	default:
		return prefix
	}
}

func (m *Model) renderCentered(content string) string {
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, content)
}

func (m *Model) renderWaiting() string {
	cardArt := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorBorder).
		Width(38).
		Padding(1, 2).
		Align(lipgloss.Center).
		Render(
			lipgloss.NewStyle().Foreground(colorGold).Bold(true).Render("┌───┐\n│▓▓▓│\n└───┘") +
				"\n\n" +
				titleStyle.Render("PIV SMARTCARD DASHBOARD") +
				"\n" +
				mutedStyle.Render(m.spinner.View()+" Waiting for a PIV card…"),
		)
	var b strings.Builder
	b.WriteString(cardArt)
	if m.notice != "" {
		b.WriteString("\n\n")
		b.WriteString(mutedStyle.Render(m.notice))
	}
	b.WriteString("\n\n")
	b.WriteString(mutedStyle.Render("Insert or tap a PIV card  •  q quit"))
	return b.String()
}

func (m *Model) renderPINPrompt() string {
	var lines []string
	lines = append(lines, titleStyle.Render("PIV CARD DETECTED"))
	lines = append(lines, "")
	lines = append(lines, keyStyle.Render("Reader")+valStyle.Render(m.reader))
	if m.probe != nil {
		lines = append(lines, keyStyle.Render("PIV Version")+valStyle.Render(m.probe.Application.Version.String()))
		if m.probe.CardUUID != (uuid.UUID{}) {
			lines = append(lines, keyStyle.Render("Card UUID")+valStyle.Render(m.probe.CardUUID.String()))
		}
		st := m.probe.PINStatus
		var badge string
		switch {
		case st.Blocked:
			badge = errBadge.Render("BLOCKED")
		case st.Retries >= 0 && st.Retries <= 1:
			badge = errBadge.Render(fmt.Sprintf("%d try left", st.Retries))
		case st.Retries > 1:
			badge = infoBadge.Render(fmt.Sprintf("%d tries left", st.Retries))
		default:
			badge = mutedStyle.Render("unknown")
		}
		lines = append(lines, keyStyle.Render(m.probe.PrimaryPIN.Name())+badge)
		lines = append(lines, "")
		if st.Blocked {
			lines = append(lines, lipgloss.NewStyle().Foreground(colorRed).Render("PIN is blocked. Remove card or unblock with PUK."))
		} else {
			lines = append(lines, "Enter PIN: "+m.pinInput.View())
		}
	}
	if m.errText != "" {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Foreground(colorRed).Bold(true).Render(m.errText))
	}
	lines = append(lines, "")
	lines = append(lines, mutedStyle.Render("enter unlock  •  esc public only  •  remove card to cancel"))

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorAccent).
		Padding(1, 3).
		Width(58).
		Render(strings.Join(lines, "\n"))
}

func (m *Model) renderHeader() string {
	status := warnBadge.Render("PUBLIC ONLY")
	if m.snap != nil && m.snap.Unlocked {
		status = okBadge.Render("UNLOCKED")
	}
	modeTag := infoBadge.Render("IMG: " + strings.ToUpper(string(m.imgMode)))
	left := titleStyle.Render("PIV DASHBOARD") + "  " + status + "  " + modeTag
	right := mutedStyle.Render("↑/↓ scroll  •  i image mode  •  r re-auth  •  q quit")
	gap := max(2, m.width-lipgloss.Width(left)-lipgloss.Width(right)-2)
	bar := left + strings.Repeat(" ", gap) + right
	return lipgloss.NewStyle().
		Border(lipgloss.NormalBorder(), false, false, true, false).
		BorderForeground(colorBorder).
		Padding(0, 1).
		Width(m.width).
		Render(bar)
}

func (m *Model) renderDashboardBody() string {
	s := m.snap
	if s == nil {
		return ""
	}
	var sections []string

	// 1. Physical PIV Card Mockup (centered).
	mockup := m.renderCardMockup(s)
	sections = append(sections, lipgloss.NewStyle().Width(m.width-2).Align(lipgloss.Center).Render(mockup))

	// 2. Identity & Access panels side-by-side when terminal is wide enough.
	idPanel := m.renderIdentityPanel(s)
	accPanel := m.renderAccessPanel(s)
	if m.width >= 96 {
		half := (m.width - 6) / 2
		left := panelStyle.Width(half).Render(idPanel)
		right := panelStyle.Width(half).Render(accPanel)
		sections = append(sections, lipgloss.JoinHorizontal(lipgloss.Top, left, "  ", right))
	} else {
		sections = append(sections, panelStyle.Width(m.width-4).Render(idPanel))
		sections = append(sections, panelStyle.Width(m.width-4).Render(accPanel))
	}

	// 3. Certificates & Slots panel.
	sections = append(sections, panelStyle.Width(m.width-4).Render(m.renderSlotsPanel(s)))

	return lipgloss.NewStyle().Padding(1, 1).Render(strings.Join(sections, "\n\n"))
}

func (m *Model) renderCardMockup(s *carddata.Snapshot) string {
	const cardW = 66

	issuer := "PIV IDENTITY CREDENTIAL"
	if s.Printed != nil && s.Printed.IssuerIdentification != "" {
		issuer = strings.ToUpper(s.Printed.IssuerIdentification)
	}
	org := ""
	if s.Printed != nil && s.Printed.OrganizationAffiliation1 != "" {
		org = s.Printed.OrganizationAffiliation1
		if s.Printed.OrganizationAffiliation2 != "" {
			org += " · " + s.Printed.OrganizationAffiliation2
		}
	}

	hdrLeft := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Render(issuer)
	hdrRight := lipgloss.NewStyle().Foreground(colorAccent).Render("SP 800-73-5")
	hdrGap := max(1, cardW-4-lipgloss.Width(hdrLeft)-lipgloss.Width(hdrRight))
	header := lipgloss.NewStyle().
		Background(colorCardHdr).
		Width(cardW-2).
		Padding(0, 1).
		Render(hdrLeft + strings.Repeat(" ", hdrGap) + hdrRight)

	// Portrait box (18x9).
	var portraitStr string
	switch {
	case s.Portrait != nil && m.imgMode == termimg.ModeBlocks:
		portraitStr = m.cachedBlocks
	case s.Portrait != nil && m.imgMode.IsOverlay():
		var rows []string
		rows = append(rows, portraitMarker+strings.Repeat(" ", portraitCols-1))
		for range portraitRows - 1 {
			rows = append(rows, strings.Repeat(" ", portraitCols))
		}
		portraitStr = strings.Join(rows, "\n")
	default:
		label := "NO PHOTO"
		if s.Portrait != nil && m.imgMode == termimg.ModeOff {
			label = "PHOTO OFF"
		} else if !s.Unlocked {
			label = "LOCKED"
		}
		portraitStr = lipgloss.NewStyle().
			Width(portraitCols).
			Height(portraitRows).
			Align(lipgloss.Center, lipgloss.Center).
			Background(lipgloss.Color("#1E293B")).
			Foreground(colorMuted).
			Render("╭───╮\n│ ◠ │\n╰─┬─╯\n" + label)
	}
	portraitBox := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(colorBorder).
		Render(portraitStr)

	// Gold contact chip icon.
	chip := lipgloss.NewStyle().Foreground(colorGold).Bold(true).Render("╔═══╗\n║╬╬╬║\n╚═══╝")

	name := "UNNAMED HOLDER"
	if s.Printed != nil && s.Printed.Name != "" {
		name = strings.ToUpper(s.Printed.Name)
	} else if len(s.Slots) > 0 {
		name = s.Slots[0].Subject
	}
	affil := "—"
	if s.Printed != nil && s.Printed.EmployeeAffiliation != "" {
		affil = s.Printed.EmployeeAffiliation
	}
	serial := "—"
	if s.Printed != nil && s.Printed.AgencyCardSerialNumber != "" {
		serial = s.Printed.AgencyCardSerialNumber
	}
	var expiry time.Time
	if s.Printed != nil && !s.Printed.Expiry.IsZero() {
		expiry = s.Printed.Expiry
	} else if s.CHUID != nil && !s.CHUID.Expiry.IsZero() {
		expiry = s.CHUID.Expiry
	}
	expStr := "—"
	if !expiry.IsZero() {
		expStr = formatExpiry(expiry)
	}
	uuidStr := "—"
	if s.CHUID != nil && s.CHUID.CardUUID != (uuid.UUID{}) {
		uuidStr = s.CHUID.CardUUID.String()
	}

	fieldLbl := lipgloss.NewStyle().Foreground(colorMuted).Background(colorCardBG)
	fieldVal := lipgloss.NewStyle().Foreground(lipgloss.Color("#F8FAFC")).Background(colorCardBG)

	rightLines := []string{
		lipgloss.JoinHorizontal(lipgloss.Center,
			chip, "  ",
			lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(colorCardBG).Width(32).Render(name),
		),
		"",
		fieldLbl.Render("AFFILIATION  ") + fieldVal.Render(affil),
		fieldLbl.Render("SERIAL NO.   ") + fieldVal.Render(serial),
		fieldLbl.Render("EXPIRES      ") + expStr,
	}
	if org != "" {
		rightLines = append(rightLines, fieldLbl.Render("ORG          ")+fieldVal.Render(truncate(org, 28)))
	}
	rightLines = append(rightLines, fieldLbl.Render("UUID         ")+fieldVal.Render(truncate(uuidStr, 28)))

	rightCol := lipgloss.NewStyle().
		Background(colorCardBG).
		PaddingLeft(2).
		Render(strings.Join(rightLines, "\n"))

	body := lipgloss.NewStyle().
		Background(colorCardBG).
		Width(cardW-2).
		Padding(1, 1).
		Render(lipgloss.JoinHorizontal(lipgloss.Top, portraitBox, rightCol))

	footerText := "║▌│█║▌│ █║▌│█│║▌║  " + strings.ToUpper(s.Application.Version.String())
	if s.Portrait != nil {
		footerText += "  ·  " + strings.ToUpper(s.PortraitFormat)
		if s.PortraitSigned {
			footerText += " (SIGNED)"
		}
	}
	footer := lipgloss.NewStyle().
		Background(lipgloss.Color("#020617")).
		Foreground(colorMuted).
		Width(cardW-2).
		Padding(0, 1).
		Render(footerText)

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorAccent).
		Background(colorCardBG).
		Render(header + "\n" + body + "\n" + footer)
}

func (m *Model) renderIdentityPanel(s *carddata.Snapshot) string {
	lines := []string{sectionHdrStyle.Render("CARD & IDENTITY")}
	lines = append(lines, keyStyle.Render("Reader")+valStyle.Render(s.Reader))
	lines = append(lines, keyStyle.Render("PIV Version")+valStyle.Render(s.Application.Version.String()))
	if s.Application.Label != "" {
		lines = append(lines, keyStyle.Render("App Label")+valStyle.Render(s.Application.Label))
	}
	if s.CHUID != nil {
		if s.CHUID.CardUUID != (uuid.UUID{}) {
			lines = append(lines, keyStyle.Render("Card UUID")+valStyle.Render(s.CHUID.CardUUID.String()))
		}
		if s.CHUID.CardholderUUID != (uuid.UUID{}) {
			lines = append(lines, keyStyle.Render("Holder UUID")+valStyle.Render(s.CHUID.CardholderUUID.String()))
		}
		if !s.CHUID.Expiry.IsZero() {
			lines = append(lines, keyStyle.Render("CHUID Expiry")+formatExpiry(s.CHUID.Expiry))
		}
		signed := "no"
		if len(s.CHUID.Signature) > 0 {
			signed = "yes"
		}
		lines = append(lines, keyStyle.Render("CHUID Signed")+valStyle.Render(signed))
	}
	if s.CCC != nil && len(s.CCC.CardIdentifier) > 0 {
		lines = append(lines, keyStyle.Render("CCC Card ID")+valStyle.Render(strings.ToUpper(hex.EncodeToString(s.CCC.CardIdentifier))))
	}
	if s.KeyHistory != nil {
		lines = append(lines, keyStyle.Render("Retired Keys")+valStyle.Render(fmt.Sprintf("%d on-card, %d off-card", s.KeyHistory.OnCardCerts, s.KeyHistory.OffCardCerts)))
	}
	return strings.Join(lines, "\n")
}

func (m *Model) renderAccessPanel(s *carddata.Snapshot) string {
	lines := []string{sectionHdrStyle.Render("ACCESS & OBJECTS")}
	for _, a := range s.Access {
		var st string
		switch {
		case a.Status.Verified:
			st = lipgloss.NewStyle().Foreground(colorGreen).Render("verified")
		case a.Status.Blocked:
			st = lipgloss.NewStyle().Foreground(colorRed).Render("blocked")
		case a.Status.Retries >= 0:
			st = fmt.Sprintf("%d %s left", a.Status.Retries, plural(a.Status.Retries, "try", "tries"))
		default:
			st = "—"
		}
		lines = append(lines, keyStyle.Render(a.Name)+valStyle.Render(st))
	}
	if s.Discovery != nil {
		var flags []string
		if s.Discovery.ApplicationPIN {
			flags = append(flags, "AppPIN")
		}
		if s.Discovery.GlobalPIN {
			flags = append(flags, "GlobalPIN")
		}
		if s.Discovery.OnCardComparison {
			flags = append(flags, "OCC")
		}
		if s.Discovery.VCI {
			flags = append(flags, "VCI")
		}
		lines = append(lines, keyStyle.Render("Capabilities")+valStyle.Render(strings.Join(flags, ", ")))
	}
	yesNo := func(b bool) string {
		if b {
			return lipgloss.NewStyle().Foreground(colorGreen).Render("present")
		}
		return mutedStyle.Render("absent")
	}
	lines = append(lines, keyStyle.Render("Printed Info")+yesNo(s.Printed != nil))
	lines = append(lines, keyStyle.Render("Facial Image")+yesNo(s.Portrait != nil))
	lines = append(lines, keyStyle.Render("Fingerprints")+yesNo(s.HasFingerprints))
	lines = append(lines, keyStyle.Render("Iris Images")+yesNo(s.HasIris))
	lines = append(lines, keyStyle.Render("Security Obj")+yesNo(s.HasSecurityObj))
	if s.PortraitErr != "" {
		lines = append(lines, keyStyle.Render("Photo Error")+lipgloss.NewStyle().Foreground(colorRed).Render(s.PortraitErr))
	}
	return strings.Join(lines, "\n")
}

func (m *Model) renderSlotsPanel(s *carddata.Snapshot) string {
	lines := []string{sectionHdrStyle.Render("CERTIFICATES & SLOTS")}
	if len(s.Slots) == 0 {
		lines = append(lines, mutedStyle.Render("No certificates found on card."))
		return strings.Join(lines, "\n")
	}
	hdr := fmt.Sprintf("%-4s  %-22s  %-10s  %-10s  %s", "SLOT", "PURPOSE", "KEY", "EXPIRES", "SUBJECT")
	lines = append(lines, mutedStyle.Render(hdr))
	lines = append(lines, mutedStyle.Render(strings.Repeat("─", min(110, max(60, m.width-8)))))
	for _, sl := range s.Slots {
		row := fmt.Sprintf("%-4s  %-22s  %-10s  %s  %s",
			sl.Slot.String(),
			truncate(sl.Name, 22),
			truncate(sl.Algorithm, 10),
			sl.NotAfter.Format("2006-01-02"),
			truncate(sl.Subject, max(16, m.width-62)),
		)
		lines = append(lines, row)
	}
	return strings.Join(lines, "\n")
}

func locateAndStripMarker(frame, marker string) (row, col int, cleaned string, found bool) {
	lines := strings.Split(frame, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, marker); idx >= 0 {
			row = i + 1
			col = lipgloss.Width(line[:idx]) + 1
			lines[i] = strings.Replace(line, marker, " ", 1)
			return row, col, strings.Join(lines, "\n"), true
		}
	}
	return 0, 0, frame, false
}

func formatExpiry(t time.Time) string {
	s := t.Format("2006-01-02")
	switch {
	case time.Now().After(t):
		return lipgloss.NewStyle().Foreground(colorRed).Bold(true).Render(s + " (expired)")
	case time.Until(t) < 60*24*time.Hour:
		return lipgloss.NewStyle().Foreground(colorGold).Bold(true).Render(s)
	default:
		return lipgloss.NewStyle().Foreground(colorGreen).Render(s)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n || n <= 1 {
		return s
	}
	return s[:n-1] + "…"
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
