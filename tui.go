// bubble tea model, update loop, and commands.
//
// follows the Elm architecture: model holds all state, Update is a pure
// state transition (returns new model + command), View renders to string.
// all side effects happen in commands (tea.Cmd functions).
//
// cursor uses (col, row) addressing where col selects the display and
// row selects the space within that display. h/l moves between displays,
// j/k moves within. this mirrors the physical monitor layout.

package main

import (
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// -- messages --

type dataMsg fetchResult
type tickMsg time.Time

// metaMsg carries a fresh PlayingMeta sample from the dedicated 500ms
// meta-sampling goroutine. cheap relative to fetchAll (single script call,
// no yabai/tmux queries). between metaMsgs the renderer interpolates the
// position locally so visual scrolling stays smooth even though the actual
// player state isn't being polled every frame.
type metaMsg PlayingMeta

// renderTickMsg fires every ~100ms purely to trigger a re-render. it
// carries no payload — the View() function recomputes the interpolated
// position from m.playingMeta + wall-clock at draw time, so the lyrics
// scroll smoothly without paying the cost of an extra script call.
type renderTickMsg struct{}

// spaceChangedMsg is sent when yabai reports a space/display focus change via SIGUSR1
type spaceChangedMsg struct{}

// signalCh receives SIGUSR1 from yabai space_changed / display_changed signals.
// registered at init so the signal is always captured — prevents default
// termination in serve mode even when nobody reads from the channel.
var signalCh = make(chan os.Signal, 1)

func init() {
	signal.Notify(signalCh, syscall.SIGUSR1)
}

// -- derived view data --

type displayGroup struct {
	index     int
	spaces    []spaceRow
	freeCount int
	termCount int
}

type spaceRow struct {
	space   Space
	windows []Window
}

// -- model --

type model struct {
	// raw data from queries
	spaces              []Space
	windows             []Window
	tmuxPanes           []TmuxPane
	tmuxClients         []TmuxClient
	processTree         map[int]int
	productivePanePIDs  map[int]bool
	nvimBuffers         map[int][]NvimBuffer // pane_pid → open buffers
	playingMeta         PlayingMeta          // latest player sample; renderer interpolates from this

	// derived (rebuilt on each data refresh)
	displayGroups []displayGroup
	tmuxByDisplay map[int][]TmuxPane // display index → panes on that display
	detachedTmux  []TmuxPane         // sessions not attached to any terminal

	// cursor: (col, row) where col = display index, row = space within display
	cursorCol int
	cursorRow int

	// showDetached expands the detached tmux block into its full
	// session/window/pane listing. collapsed by default to a single
	// summary row — detached sessions accumulate and would otherwise
	// crowd out the spaces grid and lyrics viewport.
	showDetached bool

	width  int
	height int
	err    error
	ready  bool
}

func newModel() model {
	return model{}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(fetchCmd, tickCmd(), metaSampleCmd(), renderTickCmd(), waitForSignalCmd)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case dataMsg:
		return m.handleData(fetchResult(msg))
	case metaMsg:
		m.playingMeta = PlayingMeta(msg)
		if artist, title := parseNowPlaying(m.playingMeta.DisplayString()); artist != "" {
			ensureLyricsFetch(artist, title, m.playingMeta.songDuration())
			ensureTitleTranslation(artist, title)
		}
		return m, metaSampleCmd()
	case renderTickMsg:
		// no state change, just trigger a re-render so the interpolated
		// position recomputes against the latest wall-clock.
		return m, renderTickCmd()
	case tickMsg:
		return m, tea.Batch(fetchCmd, tickCmd())
	case spaceChangedMsg:
		return m, tea.Batch(fetchCmd, waitForSignalCmd)
	}
	return m, nil
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "q" || msg.String() == "ctrl+c" {
		return m, tea.Quit
	}
	// detached listing is modal: 'd' toggles it open, 'd' or escape closes.
	// handled before the empty-data guard so it works on a bare screen.
	if msg.String() == "d" {
		m.showDetached = !m.showDetached
		return m, nil
	}
	if msg.String() == "esc" {
		m.showDetached = false
		return m, nil
	}
	if len(m.displayGroups) == 0 {
		return m, nil
	}

	switch msg.String() {
	case "j", "down":
		dg := m.displayGroups[m.cursorCol]
		if m.cursorRow < len(dg.spaces)-1 {
			m.cursorRow++
		}
	case "k", "up":
		if m.cursorRow > 0 {
			m.cursorRow--
		}
	case "l", "right":
		if m.cursorCol < len(m.displayGroups)-1 {
			m.cursorCol++
			// clamp row to new display's row count
			dg := m.displayGroups[m.cursorCol]
			if m.cursorRow >= len(dg.spaces) && len(dg.spaces) > 0 {
				m.cursorRow = len(dg.spaces) - 1
			}
		}
	case "h", "left":
		if m.cursorCol > 0 {
			m.cursorCol--
			dg := m.displayGroups[m.cursorCol]
			if m.cursorRow >= len(dg.spaces) && len(dg.spaces) > 0 {
				m.cursorRow = len(dg.spaces) - 1
			}
		}
	case "g":
		m.cursorRow = 0
	case "G":
		dg := m.displayGroups[m.cursorCol]
		if len(dg.spaces) > 0 {
			m.cursorRow = len(dg.spaces) - 1
		}
	case "enter":
		if idx, ok := m.selectedSpaceIndex(); ok {
			return m, focusSpaceCmd(idx)
		}
	}
	return m, nil
}

func (m model) handleData(result fetchResult) (tea.Model, tea.Cmd) {
	if result.err != nil {
		m.err = result.err
		return m, nil
	}
	m.spaces = result.spaces
	m.windows = result.windows
	m.tmuxPanes = result.tmuxPanes
	m.tmuxClients = result.tmuxClients
	m.processTree = result.processTree
	m.productivePanePIDs = result.productivePanePIDs
	m.nvimBuffers = result.nvimBuffers
	m.playingMeta = result.playingMeta

	// kick off lyrics fetch + title translation when a song is known.
	// both are cached per artist|title, so re-issuing on every tick is
	// cheap once the song's been resolved. duration is passed so the
	// fetch can use it as a cross-language disambiguator when matching
	// translated/transliterated metadata.
	if artist, title := parseNowPlaying(m.playingMeta.DisplayString()); artist != "" {
		ensureLyricsFetch(artist, title, m.playingMeta.songDuration())
		ensureTitleTranslation(artist, title)
	}

	m.err = nil
	m.ready = true
	m.displayGroups = buildDisplayGroups(m.spaces, m.windows)

	// map tmux sessions to displays via process tree walk
	m.tmuxByDisplay, m.detachedTmux = partitionTmuxByDisplay(
		m.tmuxPanes, m.tmuxClients, m.processTree, m.windows, m.displayGroups)

	// clamp cursor after data change (spaces may have been added/removed)
	if len(m.displayGroups) == 0 {
		m.cursorCol = 0
		m.cursorRow = 0
	} else {
		if m.cursorCol >= len(m.displayGroups) {
			m.cursorCol = len(m.displayGroups) - 1
		}
		dg := m.displayGroups[m.cursorCol]
		if m.cursorRow >= len(dg.spaces) && len(dg.spaces) > 0 {
			m.cursorRow = len(dg.spaces) - 1
		}
	}
	return m, nil
}

// -- derived data computation --

// buildDisplayGroups organizes spaces by display and attaches their
// visible (non-hidden, non-minimized) windows. each group gets its
// own free/terminal counts for the per-display summary.
func buildDisplayGroups(spaces []Space, windows []Window) []displayGroup {
	// index windows by space, filtering hidden and minimized
	windowsBySpace := make(map[int][]Window)
	for _, w := range windows {
		if w.Space <= 0 || w.IsHidden || w.IsMinimized {
			continue
		}
		windowsBySpace[w.Space] = append(windowsBySpace[w.Space], w)
	}

	// group spaces by display
	displayMap := make(map[int][]spaceRow)
	for _, s := range spaces {
		displayMap[s.Display] = append(displayMap[s.Display], spaceRow{
			space:   s,
			windows: windowsBySpace[s.Index],
		})
	}

	// sort displays, then spaces within each display
	var displayIndices []int
	for d := range displayMap {
		displayIndices = append(displayIndices, d)
	}
	sort.Ints(displayIndices)

	var groups []displayGroup
	for _, d := range displayIndices {
		rows := displayMap[d]
		sort.Slice(rows, func(i, j int) bool {
			return rows[i].space.Index < rows[j].space.Index
		})

		freeCount := 0
		termCount := 0
		for _, row := range rows {
			if len(row.windows) == 0 {
				freeCount++
			}
			for _, w := range row.windows {
				if isTerminal(w.App) {
					termCount++
					break
				}
			}
		}

		groups = append(groups, displayGroup{
			index:     d,
			spaces:    rows,
			freeCount: freeCount,
			termCount: termCount,
		})
	}

	return groups
}

// -- tmux-to-display mapping --

// partitionTmuxByDisplay correlates tmux sessions to yabai displays.
// walks from each tmux client PID up the process tree to find the terminal
// emulator's PID, which matches a yabai window PID → space → display.
// when multiple windows share a PID (e.g. kitty is single-process),
// disambiguates by matching window title to tmux session name.
// sessions without an attached client (or unmappable) go into detached.
func partitionTmuxByDisplay(
	panes []TmuxPane,
	clients []TmuxClient,
	processTree map[int]int,
	windows []Window,
	groups []displayGroup,
) (byDisplay map[int][]TmuxPane, detached []TmuxPane) {
	byDisplay = make(map[int][]TmuxPane)

	if len(panes) == 0 {
		return byDisplay, nil
	}

	// build space → display lookup
	spaceToDisplay := make(map[int]int)
	for _, g := range groups {
		for _, row := range g.spaces {
			spaceToDisplay[row.space.Index] = g.index
		}
	}

	// group terminal windows by PID with their display info.
	// kitty is single-process so all its OS windows share one PID.
	type windowInfo struct {
		title   string
		display int
	}
	windowsByPID := make(map[int][]windowInfo)
	for _, w := range windows {
		if !isTerminal(w.App) {
			continue
		}
		if display, ok := spaceToDisplay[w.Space]; ok {
			windowsByPID[w.PID] = append(windowsByPID[w.PID], windowInfo{
				title:   w.Title,
				display: display,
			})
		}
	}

	// for each tmux client, walk up process tree to find terminal PID,
	// then resolve to a specific window/display
	sessionToDisplay := make(map[string]int)
	for _, client := range clients {
		termPID := -1
		pid := client.PID
		for depth := 0; depth < 20; depth++ {
			if _, ok := windowsByPID[pid]; ok {
				termPID = pid
				break
			}
			ppid, ok := processTree[pid]
			if !ok || ppid <= 1 {
				break
			}
			pid = ppid
		}

		if termPID < 0 {
			continue
		}

		wins := windowsByPID[termPID]
		if len(wins) == 1 {
			// single window for this PID — unambiguous
			sessionToDisplay[client.SessionName] = wins[0].display
		} else {
			// multiple windows share this PID (e.g. kitty)
			// match window title to session name
			for _, wi := range wins {
				if wi.title == client.SessionName {
					sessionToDisplay[client.SessionName] = wi.display
					break
				}
			}
		}
	}

	// partition panes into per-display buckets or detached
	for _, p := range panes {
		if display, ok := sessionToDisplay[p.SessionName]; ok {
			byDisplay[display] = append(byDisplay[display], p)
		} else {
			detached = append(detached, p)
		}
	}

	return byDisplay, detached
}

// -- navigation --

func (m model) selectedSpaceIndex() (int, bool) {
	if m.cursorCol >= len(m.displayGroups) {
		return 0, false
	}
	dg := m.displayGroups[m.cursorCol]
	if m.cursorRow >= len(dg.spaces) {
		return 0, false
	}
	return dg.spaces[m.cursorRow].space.Index, true
}

// -- commands --

func fetchCmd() tea.Msg {
	return dataMsg(fetchAll())
}

func tickCmd() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// metaSampleCmd schedules a fresh PlayingMeta sample in 500ms. one
// osascript call resolves state + position + duration + artist + title,
// so this is the only shell work that runs between full fetchAll ticks.
// the renderer interpolates the position between these samples using
// wall-clock time, which lets the visible scroll stay smooth at 100ms
// render cadence without the cost of a script call every frame.
func metaSampleCmd() tea.Cmd {
	return tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
		return metaMsg(queryPlayingMeta())
	})
}

// renderTickCmd fires every 100ms purely to nudge bubbletea into calling
// View() again so the interpolated play head advances smoothly. zero work
// in the callback itself — all the actual computation happens in View().
func renderTickCmd() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
		return renderTickMsg{}
	})
}

// waitForSignalCmd blocks until SIGUSR1 arrives, then returns spaceChangedMsg.
// re-issued after each signal so the TUI continuously listens.
func waitForSignalCmd() tea.Msg {
	<-signalCh
	return spaceChangedMsg{}
}

func focusSpaceCmd(index int) tea.Cmd {
	return func() tea.Msg {
		focusSpace(index)
		// refresh immediately after switching so the view updates
		return dataMsg(fetchAll())
	}
}
