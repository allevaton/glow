// Package ui provides the main UI for the glow application.
package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glow/v3/utils"
	"github.com/charmbracelet/log"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/muesli/gitcha"
)

const (
	statusMessageTimeout = time.Second * 3 // how long to show status messages like "stashed!"
	ellipsis             = "…"
)

var markdownExtensions = []string{
	"*.md", "*.mdown", "*.mkdn", "*.mkd", "*.markdown",
}

// NewProgram returns a new Tea program. The returned cleanup function
// restores the terminal state and must be called after the program exits.
func NewProgram(cfg Config, content string) (*tea.Program, func()) {
	log.Debug(
		"Starting glow",
		"glamour",
		cfg.GlamourEnabled,
	)

	m := newModel(cfg, content)

	if utils.TextSizingEnabled() {
		if tty, state, err := openRawTerminal(); err == nil {
			painter := newRawPainter(os.Stdout, tty, state, true)
			prog := tea.NewProgram(
				paintModel{inner: m, painter: painter},
				tea.WithoutRenderer(),
				tea.WithInput(tty),
			)
			painter.watchResize(prog)
			return prog, painter.stop
		}
	}

	return tea.NewProgram(m), func() {}
}

type errMsg struct{ err error }

func (e errMsg) Error() string { return e.err.Error() }

type (
	initLocalFileSearchMsg struct {
		cwd string
		ch  chan gitcha.SearchResult
	}
)

type (
	foundLocalFileMsg       gitcha.SearchResult
	localFileSearchFinished struct{}
	statusMessageTimeoutMsg applicationContext
)

type (
	// rescanTickMsg is emitted by scheduleRescan when it's time to consider
	// running another rescan.
	rescanTickMsg struct{}

	// rescanFinishedMsg carries the result of a periodic rescan: the full
	// set of file paths currently visible to gitcha.
	rescanFinishedMsg struct {
		paths []string
	}
)

// applicationContext indicates the area of the application something applies
// to. Occasionally used as an argument to commands and messages.
type applicationContext int

const (
	stashContext applicationContext = iota
	pagerContext
)

// state is the top-level application state.
type state int

const (
	stateShowStash state = iota
	stateShowDocument
)

func (s state) String() string {
	return map[state]string{
		stateShowStash:    "showing file listing",
		stateShowDocument: "showing document",
	}[s]
}

// Common stuff we'll need to access in all models.
type commonModel struct {
	cfg    Config
	cwd    string
	width  int
	height int
	styles Styles

	// imageProtocol is the graphics protocol resolved for the TUI. It is
	// ImageProtocolNone until the terminal is known to support displaying
	// images (see the kitty graphics query in model.Init), at which point
	// documents are re-rendered with it.
	imageProtocol ansi.ImageProtocol
}

type model struct {
	common   *commonModel
	state    state
	fatalErr error

	// Sub-models
	stash stashModel
	pager pagerModel

	// Channel that receives paths to local markdown files
	// (via the github.com/muesli/gitcha package)
	localFileFinder chan gitcha.SearchResult

	// autoRefreshStarted is set to true after the first auto-refresh tick
	// chain is scheduled. This prevents leaking additional concurrent tick
	// chains when the user presses F (manual refresh), which resets
	// m.stash.loaded and goes through the same localFileSearchFinished path.
	autoRefreshStarted bool
}

// unloadDocument unloads a document from the pager. Note that while this
// method alters the model we also need to send along any commands returned.
func (m *model) unloadDocument() []tea.Cmd {
	m.state = stateShowStash
	m.stash.viewState = stashStateReady
	m.pager.unload()
	m.pager.showHelp = false

	var batch []tea.Cmd
	if !m.stash.shouldSpin() {
		batch = append(batch, m.stash.spinner.Tick)
	}
	return batch
}

func newModel(cfg Config, content string) tea.Model {
	common := commonModel{
		cfg:    cfg,
		styles: newStyles(true),
	}
	if cfg.Images {
		switch cfg.ImageProtocol {
		case utils.ImageProtocolKitty:
			common.imageProtocol = ansi.ImageProtocolKittyPlaceholders
		case utils.ImageProtocolNone:
			common.imageProtocol = ansi.ImageProtocolNone
		}
	}

	m := model{
		common: &common,
		state:  stateShowStash,
		pager:  newPagerModel(&common),
		stash:  newStashModel(&common),
	}

	path := cfg.Path
	if path == "" && content != "" {
		m.state = stateShowDocument
		m.pager.currentDocument = markdown{Body: content}
		return m
	}

	if path == "" {
		path = "."
	}
	info, err := os.Stat(path)
	if err != nil {
		log.Error("unable to stat file", "file", path, "error", err)
		m.fatalErr = err
		return m
	}
	if info.IsDir() {
		m.state = stateShowStash
	} else {
		cwd, _ := os.Getwd()
		m.state = stateShowDocument
		// Keep the raw body around so the pager can re-render the document
		// on resize or when image support gets enabled mid-session.
		body := content
		if body == "" {
			b, err := os.ReadFile(path)
			if err != nil {
				log.Error("unable to read file", "file", path, "error", err)
				m.fatalErr = err
				return m
			}
			body = string(b)
		}
		m.pager.currentDocument = markdown{
			localPath: path,
			Note:      stripAbsolutePath(path, cwd),
			Modtime:   info.ModTime(),
			Body:      string(utils.RemoveFrontmatter([]byte(body))),
		}
	}

	return m
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.stash.spinner.Tick, tea.RequestBackgroundColor}

	// Detect support for the kitty graphics protocol by querying the
	// terminal. The response arrives as a uv.KittyGraphicsEvent.
	if m.common.cfg.Images && m.common.cfg.ImageProtocol == utils.ImageProtocolAuto {
		cmds = append(cmds, tea.Raw(utils.GraphicsQuery()))
	}

	switch m.state {
	case stateShowStash:
		cmds = append(cmds, findLocalFiles(*m.common))
	case stateShowDocument:
		cmds = append(cmds, renderWithGlamour(m.pager, m.pager.currentDocument.Body))
	}

	return tea.Batch(cmds...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// If there's been an error, any key exits
	if m.fatalErr != nil {
		if _, ok := msg.(tea.KeyPressMsg); ok {
			return m, tea.Quit
		}
	}

	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		m.common.styles = newStyles(msg.IsDark())
		m.stash.stylePaginators(m.common.styles)
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			if m.state == stateShowDocument || m.stash.viewState == stashStateLoadingDocument {
				batch := m.unloadDocument()
				return m, tea.Batch(batch...)
			}
		case "r":
			var cmd tea.Cmd
			if m.state == stateShowStash {
				// pass through all keys if we're editing the filter
				if m.stash.filterState == filtering {
					m.stash, cmd = m.stash.update(msg)
					return m, cmd
				}
				m.stash.markdowns = nil
				return m, m.Init()
			}

		case "q":
			var cmd tea.Cmd

			switch m.state { //nolint:exhaustive
			case stateShowStash:
				// pass through all keys if we're editing the filter
				if m.stash.filterState == filtering {
					m.stash, cmd = m.stash.update(msg)
					return m, cmd
				}
			}

			return m, tea.Quit

		case "left", "h", "delete":
			if m.state == stateShowDocument {
				cmds = append(cmds, m.unloadDocument()...)
				return m, tea.Batch(cmds...)
			}

		case "ctrl+z":
			return m, tea.Suspend

		// Ctrl+C always quits no matter where in the application you are.
		case "ctrl+c":
			return m, tea.Quit
		}

	// The mouse back button mirrors esc: return to the file list when viewing
	// (or still loading) a document. Only the click fires, not the release.
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseBackward {
			if m.state == stateShowDocument || m.stash.viewState == stashStateLoadingDocument {
				return m, tea.Batch(m.unloadDocument()...)
			}
		}

	// Window size is received when starting up and on every resize
	case tea.WindowSizeMsg:
		m.common.width = msg.Width
		m.common.height = msg.Height
		m.stash.setSize(msg.Width, msg.Height)
		m.pager.setSize(msg.Width, msg.Height)

	case initLocalFileSearchMsg:
		m.localFileFinder = msg.ch
		m.common.cwd = msg.cwd
		cmds = append(cmds, findNextLocalFile(m))

	case fetchedMarkdownMsg:
		// We've loaded a markdown file's contents for rendering
		m.pager.setDocument(*msg)
		body := string(utils.RemoveFrontmatter([]byte(msg.Body)))
		cmds = append(cmds, renderWithGlamour(m.pager, body))

	case uv.KittyGraphicsEvent:
		// The terminal answered our kitty graphics query from Init. Enable
		// images and re-render the current document, if any, with them.
		if m.common.cfg.Images && m.common.imageProtocol == ansi.ImageProtocolNone &&
			utils.KittyGraphicsOK(msg.Options.ID, msg.Payload) {
			m.common.imageProtocol = ansi.ImageProtocolKittyPlaceholders
			log.Debug("terminal supports the kitty graphics protocol")
			if m.state == stateShowDocument {
				body := string(utils.RemoveFrontmatter([]byte(m.pager.currentDocument.Body)))
				cmds = append(cmds, renderWithGlamour(m.pager, body))
			}
		}

	case contentRenderedMsg:
		m.state = stateShowDocument

	case localFileSearchFinished:
		// Always pass these messages to the stash so we can keep it updated
		// about network activity, even if the user isn't currently viewing
		// the stash.
		stashModel, cmd := m.stash.update(msg)
		m.stash = stashModel
		cmds = append(cmds, cmd)
		// Schedule the auto-refresh tick chain exactly once. We cannot gate
		// on m.stash.loaded because the F key resets loaded=false before
		// re-running findLocalFiles, so every F press would also arrive here
		// with loaded=false and schedule a second chain.
		if !m.autoRefreshStarted && m.common.cfg.RefreshInterval > 0 {
			m.autoRefreshStarted = true
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
		}
		return m, tea.Batch(cmds...)

	case foundLocalFileMsg:
		newMd := localFileToMarkdown(m.common.cwd, gitcha.SearchResult(msg))
		m.stash.addMarkdowns(newMd)
		if m.stash.filterApplied() {
			newMd.buildFilterValue()
		}
		if m.stash.shouldUpdateFilter() {
			cmds = append(cmds, filterMarkdowns(m.stash))
		}
		cmds = append(cmds, findNextLocalFile(m))

	case filteredMarkdownMsg:
		if m.state == stateShowDocument {
			newStashModel, cmd := m.stash.update(msg)
			m.stash = newStashModel
			cmds = append(cmds, cmd)
		}

	case rescanTickMsg:
		if m.common.cfg.RefreshInterval <= 0 {
			break
		}
		// Skip this tick if we shouldn't rescan right now; re-arm.
		if m.state != stateShowStash {
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
			break
		}
		if m.stash.rescanInFlight {
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
			break
		}
		if m.stash.viewState != stashStateReady {
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
			break
		}
		if m.stash.filterState == filtering {
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
			break
		}
		m.stash.rescanInFlight = true
		cmds = append(cmds, rescanLocalFiles(*m.common))

	case rescanFinishedMsg:
		m.stash.rescanInFlight = false
		cwd := m.common.cwd
		m.stash.applyRescan(msg.paths, func(p string) *markdown {
			return pathToMarkdown(cwd, p)
		})
		if m.stash.filterApplied() {
			cmds = append(cmds, filterMarkdowns(m.stash))
		}
		if m.common.cfg.RefreshInterval > 0 {
			cmds = append(cmds, scheduleRescan(m.common.cfg.RefreshInterval))
		}
	}

	// Process children
	switch m.state {
	case stateShowStash:
		newStashModel, cmd := m.stash.update(msg)
		m.stash = newStashModel
		cmds = append(cmds, cmd)

	case stateShowDocument:
		newPagerModel, cmd := m.pager.update(msg)
		m.pager = newPagerModel
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
}

func (m model) View() tea.View {
	var content string
	switch {
	case m.fatalErr != nil:
		content = fillHeight(errorView(m.common.styles, m.fatalErr, true), m.common.height)
	case m.state == stateShowDocument:
		content = m.pager.View()
	default:
		content = m.stash.view()
	}

	v := tea.NewView(content)
	v.AltScreen = true
	// Mouse is always on so the stash list takes clicks and wheel scroll; --mouse is a no-op.
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func errorView(styles Styles, err error, fatal bool) string {
	exitMsg := "press any key to "
	if fatal {
		exitMsg += "exit"
	} else {
		exitMsg += "return"
	}
	s := fmt.Sprintf("%s\n\n%v\n\n%s",
		styles.errorTitleStyle.Render("ERROR"),
		err,
		styles.subtleStyle.Render(exitMsg),
	)
	return "\n" + indent(s, 3)
}

// COMMANDS

func findLocalFiles(m commonModel) tea.Cmd {
	return func() tea.Msg {
		log.Info("findLocalFiles")
		var (
			cwd = m.cfg.Path
			err error
		)

		if cwd == "" {
			cwd, err = os.Getwd()
		} else {
			var info os.FileInfo
			info, err = os.Stat(cwd)
			if err == nil && info.IsDir() {
				cwd, err = filepath.Abs(cwd)
			}
		}

		// Note that this is one error check for both cases above
		if err != nil {
			log.Error("error finding local files", "error", err)
			return errMsg{err}
		}

		log.Debug("local directory is", "cwd", cwd)

		// Switch between FindFiles and FindAllFiles to bypass .gitignore rules
		var ch chan gitcha.SearchResult
		if m.cfg.ShowAllFiles {
			ch, err = gitcha.FindAllFilesExcept(cwd, markdownExtensions, nil)
		} else {
			ch, err = gitcha.FindFilesExcept(cwd, markdownExtensions, ignorePatterns(m))
		}

		if err != nil {
			log.Error("error finding local files", "error", err)
			return errMsg{err}
		}

		return initLocalFileSearchMsg{ch: ch, cwd: cwd}
	}
}

func findNextLocalFile(m model) tea.Cmd {
	return func() tea.Msg {
		res, ok := <-m.localFileFinder

		if ok {
			// Okay now find the next one
			return foundLocalFileMsg(res)
		}
		// We're done
		log.Debug("local file search finished")
		return localFileSearchFinished{}
	}
}

// rescanLocalFiles runs the same gitcha walk as findLocalFiles but drains
// the result channel synchronously into a single rescanFinishedMsg so the
// stash can apply the diff atomically.
func rescanLocalFiles(m commonModel) tea.Cmd {
	return func() tea.Msg {
		var (
			cwd = m.cfg.Path
			err error
		)

		if cwd == "" {
			cwd, err = os.Getwd()
		} else {
			var info os.FileInfo
			info, err = os.Stat(cwd)
			if err == nil && info.IsDir() {
				cwd, err = filepath.Abs(cwd)
			}
		}
		if err != nil {
			log.Debug("rescanLocalFiles: cwd resolve failed", "error", err)
			return rescanFinishedMsg{paths: nil}
		}

		var ch chan gitcha.SearchResult
		if m.cfg.ShowAllFiles {
			ch, err = gitcha.FindAllFilesExcept(cwd, markdownExtensions, nil)
		} else {
			ch, err = gitcha.FindFilesExcept(cwd, markdownExtensions, ignorePatterns(m))
		}
		if err != nil {
			log.Debug("rescanLocalFiles: gitcha failed", "error", err)
			return rescanFinishedMsg{paths: nil}
		}

		var paths []string
		for res := range ch {
			paths = append(paths, res.Path)
		}
		return rescanFinishedMsg{paths: paths}
	}
}

// scheduleRescan returns a command that fires a rescanTickMsg after d.
// Callers should not call this with d <= 0; check the interval first.
func scheduleRescan(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg {
		return rescanTickMsg{}
	})
}

func waitForStatusMessageTimeout(appCtx applicationContext, t *time.Timer) tea.Cmd {
	return func() tea.Msg {
		<-t.C
		return statusMessageTimeoutMsg(appCtx)
	}
}

// ETC

// Convert a Gitcha result to an internal representation of a markdown
// document. Note that we could be doing things like checking if the file is
// a directory, but we trust that gitcha has already done that.
func localFileToMarkdown(cwd string, res gitcha.SearchResult) *markdown {
	return &markdown{
		localPath: res.Path,
		Note:      stripAbsolutePath(res.Path, cwd),
		Modtime:   res.Info.ModTime(),
	}
}

// pathToMarkdown builds a *markdown for a path discovered by a rescan,
// statting the file for its modtime. Returns nil if the file can no longer
// be stat'd (it may have been deleted between the walk and now).
func pathToMarkdown(cwd, path string) *markdown {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return &markdown{
		localPath: path,
		Note:      stripAbsolutePath(path, cwd),
		Modtime:   info.ModTime(),
	}
}

func stripAbsolutePath(fullPath, cwd string) string {
	fp, _ := filepath.EvalSymlinks(fullPath)
	cp, _ := filepath.EvalSymlinks(cwd)
	return strings.ReplaceAll(fp, cp+string(os.PathSeparator), "")
}

// fillHeight pads a view with newlines so that it fills the given number of
// terminal lines. Views that don't cover the whole terminal leave whatever the
// previous frame drew on screen, which is visible as stale lines, e.g. the
// status bar of a document stuck at the bottom after going back to the stash.
func fillHeight(s string, height int) string {
	missing := height - (strings.Count(s, "\n") + 1)
	if height <= 0 || missing <= 0 {
		return s
	}
	return s + strings.Repeat("\n", missing)
}

// Lightweight version of reflow's indent function.
func indent(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	l := strings.Split(s, "\n")
	b := strings.Builder{}
	i := strings.Repeat(" ", n)
	for _, v := range l {
		fmt.Fprintf(&b, "%s%s\n", i, v)
	}
	return b.String()
}
