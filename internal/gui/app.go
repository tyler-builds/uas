// Package gui is the uas desktop app, built with jamb.
package gui

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tyler-builds/jamb/icons"
	"github.com/tyler-builds/jamb/ui"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/appearance"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/gearlever"
	"github.com/tyler-builds/uas/internal/client/refresh"
	"github.com/tyler-builds/uas/internal/client/session"
	"github.com/tyler-builds/uas/internal/client/shellext"
	"github.com/tyler-builds/uas/internal/client/state"
)

// Pages. A view is a page and its argument: the category key, the source, or the app ID.
const (
	pageHome      = "home"
	pageSearch    = "search"
	pageSources   = "sources"
	pageCategory  = "category"
	pageSource    = "source"
	pageApp       = "app"
	pageInstalled = "installed"
	pageUpdates   = "updates"
	pageSettings  = "settings"
	pageTools     = "tools"
	// pageExtensions lists GNOME Shell extensions; pageExtension is one extension, by its catalog ID.
	pageExtensions = "extensions"
	pageExtension  = "extension"
	// pageAppearance lists fonts and icon and cursor themes; pageLook is one of them, by its catalog ID.
	pageAppearance = "appearance"
	pageLook       = "look"
	// pageLookPreset is a preset's page, by the preset's name.
	pageLookPreset = "look-preset"
)

// view is one place in the app.
type view struct {
	page string
	arg  string
}

// isList reports whether the view is one whose own lists the top bar filters, such as Installed and Updates.
func (v view) isList() bool {
	return v.page == pageInstalled || v.page == pageUpdates || v.page == pageTools || v.page == pageExtensions ||
		v.page == pageAppearance
}

// isDetail reports whether the view is one app's, extension's, font's or theme's page, which the sidebar has
// no item for.
func (v view) isDetail() bool {
	return v.page == pageApp || v.page == pageExtension || v.page == pageLook || v.page == pageLookPreset
}

// navKey is the sidebar key of a view, such as "category:Game".
func (v view) navKey() string {
	if v.arg != "" && !v.isDetail() {
		return v.page + ":" + v.arg
	}
	return v.page
}

// App is the window's state.
type App struct {
	s *session.Session

	// history is the stack of views; the last one is shown. The sidebar starts a new stack.
	history *ui.Signal[[]view]
	navSel  *ui.Signal[string] // the sidebar's selected key

	query  *ui.Signal[string] // the search field's text
	search *ui.Signal[string] // the query being searched, set after a pause in typing
	// listFilter and listSource narrow the Installed and Updates lists.
	listFilter   *ui.Signal[string]
	listSource   *ui.Signal[catalog.SourceID]
	searchSource *ui.Signal[catalog.SourceID]
	searchOrder  *ui.Signal[catalog.Order]
	browseOrder  *ui.Signal[catalog.Order]

	jobs     *ui.Signal[map[string]job]
	confirm  *ui.Signal[*pending]     // an install waiting for the user's OK
	removing *ui.Signal[*removal]     // a removal waiting for the user's OK
	restore  *ui.Signal[*restorePlan] // a restore waiting for the user's OK
	whatsNew *ui.Signal[*whatsNew]    // an open "What's new" dialog
	// linkDialog is whether the "Install from a link" dialog is open, and linkText what is typed in it.
	linkDialog *ui.Signal[bool]
	linkText   *ui.Signal[string]
	// repoAdd is the Add repository dialog, repoRemoving a repository's removal waiting for the user's OK, and
	// filePlan what installing a Flatpak file does, waiting for the user's OK.
	repoAdd      *ui.Signal[*repoAdding]
	repoRemoving *ui.Signal[*flatpak.Remote]
	filePlan     *ui.Signal[*session.FilePlan]

	migrate *ui.Signal[*migratePlan] // an open Migrate dialog
	// scanMigrations, migrateOne and clearLeftovers do the dialog's work: the session's, unless a test
	// replaces them.
	scanMigrations func(context.Context) (session.MigrationScan, error)
	migrateOne     func(context.Context, session.Migration, func(backend.Progress)) error
	clearLeftovers func([]gearlever.Entry) error

	// updatedTo is the version of uas a self-update installed while this window was open, which a restart
	// starts; "" until then.
	updatedTo *ui.Signal[string]
	// Restart closes the app and starts it again, as its installed program now is. The program that runs the
	// app sets it; without it the About row only says to restart.
	Restart func()
	// Uninstall removes uas itself (its programs, launcher and background update check), and Quit closes the
	// app. The program that runs the app sets them; without Uninstall, Settings has no Uninstall row.
	Uninstall    func(context.Context) error
	Quit         func()
	uninstalling *ui.Signal[bool] // the Uninstall dialog is open

	extTab   *ui.Signal[string]        // the Extensions page's tab: extInstalled or extBrowse
	extOrder *ui.Signal[catalog.Order] // how its Browse tab is sorted
	// extSearchOrder is how its Browse tab is sorted while the top bar has a search.
	extSearchOrder *ui.Signal[catalog.Order]
	extRemoving    *ui.Signal[*shellext.Extension] // an extension's removal waiting for the user's OK

	// lookTab is the Appearance page's tab: lookPresets, lookFonts, lookIcons, lookCursors, lookGTK, lookShell
	// or lookInstalled, or
	// "" until one is picked (see lookTabNow).
	lookTab   *ui.Signal[string]
	lookOrder *ui.Signal[catalog.Order] // how its grids are sorted
	// lookSearchOrder is how its grids are sorted while the top bar has a search.
	lookSearchOrder *ui.Signal[catalog.Order]
	lookRemoving    *ui.Signal[*state.AppearanceInstall] // a font's or theme's removal waiting for the user's OK
	// userThemesAsk is the Shell theme waiting for the user's OK to turn the User Themes extension on.
	userThemesAsk *ui.Signal[*string]

	// presetSaving counts the openings of the Save current look dialog: positive while it is open, the
	// opening's number negated once it is closed.
	presetSaving   *ui.Signal[int]
	presetNaming   *ui.Signal[*presetNaming] // the New preset or Rename dialog
	presetName     *ui.Signal[string]        // the name in those dialogs
	presetErr      *ui.Signal[string]        // why the name can't be used
	presetReplace  *ui.Signal[bool]          // Save current look replaces the preset of its name
	presetApplying *ui.Signal[*presetApply]  // an apply waiting for the user's OK
	// presetUserThemes is the apply dialog's "Turn on User Themes" box, for a Shell theme that needs it.
	presetUserThemes *ui.Signal[bool]
	presetDeleting   *ui.Signal[*appearance.Preset] // a preset's deletion waiting for the user's OK
	presetApplied    *ui.Signal[*presetApplied]     // what the last apply did, for its note with Undo
	wallChooser      *ui.Signal[*wallSlot]          // the slot the system wallpapers chooser fills

	// catalogGen changes when a refreshed catalog replaces the open one, so queries keyed by it reload.
	catalogGen *ui.Signal[int]
	mu         sync.Mutex
	db         *catalog.DB
	icons      *iconLoader

	startup sync.Once // the background catalog check at start
	// checkedAt is when updates were last checked, in Unix nanoseconds.
	checkedAt atomic.Int64
	// extCheckedAt is when GNOME Shell was last asked to look for extension updates, in Unix nanoseconds.
	extCheckedAt atomic.Int64
}

// New creates the app for a session.
func New(s *session.Session) *App {
	return &App{
		s:              s,
		history:        ui.NewSignal([]view{{page: pageHome}}),
		navSel:         ui.NewSignal(pageHome),
		query:          ui.NewSignal(""),
		search:         ui.NewSignal(""),
		listFilter:     ui.NewSignal(""),
		listSource:     ui.NewSignal[catalog.SourceID](""),
		searchSource:   ui.NewSignal[catalog.SourceID](""),
		searchOrder:    ui.NewSignal(catalog.OrderRelevance),
		browseOrder:    ui.NewSignal(catalog.OrderPopular),
		jobs:           ui.NewSignal(map[string]job{}),
		confirm:        ui.NewSignal[*pending](nil),
		removing:       ui.NewSignal[*removal](nil),
		restore:        ui.NewSignal[*restorePlan](nil),
		whatsNew:       ui.NewSignal[*whatsNew](nil),
		linkDialog:     ui.NewSignal(false),
		linkText:       ui.NewSignal(""),
		repoAdd:        ui.NewSignal[*repoAdding](nil),
		repoRemoving:   ui.NewSignal[*flatpak.Remote](nil),
		filePlan:       ui.NewSignal[*session.FilePlan](nil),
		updatedTo:      ui.NewSignal(""),
		uninstalling:   ui.NewSignal(false),
		migrate:        ui.NewSignal[*migratePlan](nil),
		scanMigrations: s.ScanMigrations,
		migrateOne: func(ctx context.Context, m session.Migration, p func(backend.Progress)) error {
			_, err := s.Migrate(ctx, m, p)
			return err
		},
		clearLeftovers:   func(l []gearlever.Entry) error { return s.ClearLeftovers(context.Background(), l) },
		extTab:           ui.NewSignal(extInstalled),
		extOrder:         ui.NewSignal(catalog.OrderPopular),
		extSearchOrder:   ui.NewSignal(catalog.OrderRelevance),
		extRemoving:      ui.NewSignal[*shellext.Extension](nil),
		lookTab:          ui.NewSignal(""),
		lookOrder:        ui.NewSignal(catalog.OrderPopular),
		lookSearchOrder:  ui.NewSignal(catalog.OrderRelevance),
		lookRemoving:     ui.NewSignal[*state.AppearanceInstall](nil),
		userThemesAsk:    ui.NewSignal[*string](nil),
		presetUserThemes: ui.NewSignal(false),
		presetSaving:     ui.NewSignal(0),
		presetNaming:     ui.NewSignal[*presetNaming](nil),
		presetName:       ui.NewSignal(""),
		presetErr:        ui.NewSignal(""),
		presetReplace:    ui.NewSignal(false),
		presetApplying:   ui.NewSignal[*presetApply](nil),
		presetDeleting:   ui.NewSignal[*appearance.Preset](nil),
		presetApplied:    ui.NewSignal[*presetApplied](nil),
		wallChooser:      ui.NewSignal[*wallSlot](nil),
		catalogGen:       ui.NewSignal(0),
		icons:            newIconLoader(),
	}
}

// current is the view on screen.
func (a *App) current() view {
	h := a.history.Get()
	return h[len(h)-1]
}

// open goes to v, keeping the way back.
func (a *App) open(v view) {
	h := a.history.Peek()
	if h[len(h)-1] == v {
		return
	}
	a.history.Set(append(slices.Clone(h), v))
	if !v.isDetail() {
		a.navSel.Set(v.navKey())
	}
}

// openApp shows an app's page.
func (a *App) openApp(id string) { a.open(view{page: pageApp, arg: id}) }

// goTo starts over at v, as the sidebar does.
func (a *App) goTo(v view) {
	if !v.isList() {
		a.listFilter.Set("")
		a.listSource.Set("")
	}
	a.history.Set([]view{v})
	a.navSel.Set(v.navKey())
}

// back returns to the previous view.
func (a *App) back() {
	h := a.history.Peek()
	if len(h) < 2 {
		return
	}
	h = h[:len(h)-1]
	a.history.Set(slices.Clone(h))
	for i := len(h) - 1; i >= 0; i-- {
		if !h[i].isDetail() {
			a.navSel.Set(h[i].navKey())
			break
		}
	}
}

// navView turns a sidebar key back into a view.
func navView(key string) view {
	page, arg, _ := strings.Cut(key, ":")
	return view{page: page, arg: arg}
}

// catalog returns the open catalog, opening (and if needed downloading) it on first use. It runs off the
// UI thread, inside queries.
func (a *App) catalog(ctx context.Context) (*catalog.DB, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db != nil {
		return a.db, nil
	}
	db, err := a.s.OpenCatalog(ctx, nil)
	if err != nil {
		return nil, err
	}
	a.db = db
	return db, nil
}

// refreshCatalog downloads a newer catalog if there is one and switches to it. It runs off the UI thread.
func (a *App) refreshCatalog(ctx context.Context) (refresh.Result, error) {
	res, err := refresh.Refresh(ctx, session.RefreshOptions(a.s.CatalogPath))
	if err != nil || !res.Updated {
		return res, err
	}
	// The file was replaced; the open handle still reads the old one, so reopen.
	a.mu.Lock()
	old := a.db
	a.db = nil
	a.mu.Unlock()
	if old != nil {
		// Give queries that hold the old handle a moment to finish.
		time.AfterFunc(10*time.Second, func() { old.Close() })
	}
	return res, nil
}

// sidebarWidth is the width of the navigation pane.
const sidebarWidth = 224

// Root renders the window.
func (a *App) Root(ctx *ui.Context) ui.Element {
	t := ctx.Theme()
	// Open the catalog first; until it is ready, the window shows its progress.
	res := ui.Query(ctx, a.key("catalog"), func(c context.Context) (catalog.BuildInfo, error) {
		db, err := a.catalog(c)
		if err != nil {
			return catalog.BuildInfo{}, err
		}
		return db.Info(), nil
	}, ui.QueryStaleTime(time.Hour))

	if !res.Loading && res.Err == nil {
		// Look for a newer catalog in the background once the window is up.
		a.startup.Do(func() { ctx.Post(func() { a.checkCatalog(ctx, false) }) })
	}

	var content ui.Element
	switch {
	case res.Loading:
		content = ui.Div().Column().Center().Gap(space4).Grow(1).
			Child(brandMark(ctx, 64)).
			Child(subhead("Getting the app catalog ready")).
			Child(muted(ctx, "The first start downloads about 8 MB.")).
			Child(ui.ProgressRing().Size(ui.RingMedium).Label("Loading the app catalog"))
	case res.Err != nil:
		content = ui.Div().Column().Center().Grow(1).Child(
			ui.Empty("Could not load the app catalog").Icon(icons.CloudOff).Description(res.Err.Error()).
				Action(ui.Button("Try again").OnClick(res.Refetch)))
	default:
		content = a.page(ctx, res.Data)
	}

	// The window has no system title bar: the app's own runs above the pages, with the window's buttons at its
	// end. The pages sit below it on an inset panel, a step off the sidebar, with a hairline border.
	return ui.Div().Row().Size(ui.Full, ui.Full).Background(t.Panel).TextColor(t.Text).
		Child(a.sidebar(ctx, res.Data, !res.Loading && res.Err == nil)).
		Child(ui.Div().Column().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
			Child(a.titleBar(ctx)).
			Child(ui.Div().Column().Grow(1).Basis(ui.Px(0)).MinHeight(ui.Px(0)).
				MarginRight(space2).MarginBottom(space2).
				Radius(radiusXL).Border(1, t.Border).Background(t.Background).ClipContent().
				Child(content))).
		Child(a.confirmDialog(ctx)).
		Child(a.removeDialog(ctx)).
		Child(a.restoreDialog(ctx)).
		Child(a.whatsNewDialog(ctx)).
		Child(a.installLinkDialog(ctx)).
		Child(a.repoAddDialog(ctx)).
		Child(a.repoRemoveDialog(ctx)).
		Child(a.fileDialog(ctx)).
		Child(a.extRemoveDialog(ctx)).
		Child(a.lookRemoveDialog(ctx)).
		Child(a.userThemesDialog(ctx)).
		Child(a.presetSaveDialog(ctx)).
		Child(a.presetNamingDialog(ctx)).
		Child(a.presetApplyDialog(ctx)).
		Child(a.presetDeleteDialog(ctx)).
		Child(a.wallChooserDialog(ctx)).
		Child(a.migrateDialog(ctx)).
		Child(a.uninstallDialog(ctx)).
		Child(ui.Toaster().Key("toaster"))
}

// page renders the current view.
func (a *App) page(ctx *ui.Context, info catalog.BuildInfo) ui.Element {
	v := a.current()
	switch v.page {
	case pageApp:
		return a.detailPage(ctx, v.arg)
	case pageSearch:
		return a.searchPage(ctx)
	case pageSources:
		return a.sourcesPage(ctx)
	case pageSource:
		return a.sourcePage(ctx, catalog.SourceID(v.arg))
	case pageCategory:
		return a.categoryPage(ctx, v.arg)
	case pageInstalled:
		return a.installedPage(ctx)
	case pageUpdates:
		return a.updatesPage(ctx)
	case pageSettings:
		return a.settingsPage(ctx, info)
	case pageTools:
		return a.toolsPage(ctx)
	case pageExtensions:
		return a.extensionsPage(ctx, info)
	case pageExtension:
		return a.extensionPage(ctx, v.arg)
	case pageAppearance:
		return a.appearancePage(ctx, info)
	case pageLook:
		return a.lookPage(ctx, v.arg)
	case pageLookPreset:
		return a.presetPage(ctx, v.arg)
	}
	return a.homePage(ctx, info)
}

// navCategories are the categories in the sidebar.
var navCategories = []struct {
	key, label, tip, blurb string
	icon                   *icons.Icon
}{
	{"Development", "Development", "Code editors, IDEs, debuggers and other tools for programmers", "Editors, IDEs, tools", icons.Code},
	{"Game", "Games", "Games, game launchers and emulators", "Games, launchers, emulators", icons.Gamepad2},
	{"Graphics", "Graphics", "Image editors, drawing and painting, photo tools, 3D and design apps", "Photo, drawing, 3D", icons.Palette},
	{"Network", "Internet", "Browsers, chat, email, file sharing and remote desktop apps", "Browsers, chat, email", icons.Globe},
	{"AudioVideo", "Multimedia", "Music and video players, editors, recorders and streaming apps", "Players, editors, streaming", icons.Play},
	{"Office", "Productivity", "Documents, spreadsheets, notes, calendars and other productivity apps", "Documents, notes, calendars", icons.CircleCheck},
	{"System", "System", "System monitors, settings, terminals, disk and hardware tools", "Monitors, terminals, disks", icons.Settings},
	{"Utility", "Utilities", "Small tools: calculators, archivers, clipboard managers and the like", "Calculators, archivers", icons.Wrench},
}

func categoryLabel(key string) string {
	for _, c := range navCategories {
		if c.key == key {
			return c.label
		}
	}
	if key == "" {
		return "Popular"
	}
	return key
}

func categoryTip(key string) string {
	for _, c := range navCategories {
		if c.key == key {
			return c.tip
		}
	}
	return "The most installed desktop apps from every source"
}

// sidebar is the navigation pane.
func (a *App) sidebar(ctx *ui.Context, info catalog.BuildInfo, ready bool) ui.Element {
	installed := ui.Query(ctx, "installed", a.s.Installed, ui.QueryStaleTime(30*time.Second))
	items := []ui.SidebarItem{
		{Key: pageHome, Label: "Home", Icon: icons.LayoutGrid},
		{Key: pageSearch, Label: "Search", Icon: icons.Search},
		{Key: pageSources, Label: "Sources", Icon: icons.Layers},
		ui.SidebarHeading("Categories"),
	}
	for _, c := range navCategories {
		items = append(items, ui.SidebarItem{Key: pageCategory + ":" + c.key, Label: c.label, Icon: c.icon})
	}
	items = append(items, ui.SidebarHeading("Library"),
		ui.SidebarItem{Key: pageInstalled, Label: "Installed", Icon: icons.Download, Badge: len(installed.Data)},
		ui.SidebarItem{Key: pageUpdates, Label: "Updates", Icon: icons.RefreshCw, Badge: len(a.updates(ctx).Data)},
	)
	if a.s.Extensions != nil {
		items = append(items, ui.SidebarItem{Key: pageExtensions, Label: "Extensions", Icon: icons.Puzzle})
	}
	if a.s.Looks != nil {
		items = append(items, ui.SidebarItem{Key: pageAppearance, Label: "Appearance", Icon: icons.SwatchBook})
	}
	if a.s.Tools != nil {
		items = append(items, ui.SidebarItem{Key: pageTools, Label: a.toolsTitle(), Icon: icons.SquareTerminal})
	}
	// The selected item's fill marks it; no bar beside it.
	return ui.Sidebar(a.navSel, items...).Label("uas").Width(ui.Px(sidebarWidth)).NoIndicator().
		OnChange(func(key string) { a.goTo(navView(key)) }).
		// The header lines up with the title bar beside it (titleBarHeight), and moves the window like it.
		Header(ui.Div().Row().Align(ui.Center).Gap(space2 + 2).PaddingX(space2).PaddingTop(space1).PaddingBottom(space3).
			WindowArea(ui.WindowAreaDrag).
			Child(brandMark(ctx, 24)).
			Child(ui.Text("uas").FontSize(15).Semibold())).
		Footer(a.sidebarFooter(ctx, info, ready))
}

// sidebarFooter shows how fresh the catalog is.
func (a *App) sidebarFooter(ctx *ui.Context, info catalog.BuildInfo, ready bool) ui.Element {
	t := ctx.Theme()
	if !ready {
		return ui.Div()
	}
	_, checking := a.running("catalog")
	status := "Updated " + ui.FormatRelative(info.BuiltAt, time.Now())
	if checking {
		status = "Checking for a newer catalog…"
	}
	return ui.Div().Column().Gap(2).PaddingX(space2 + 2).PaddingY(space3).
		Child(ui.Div().Row().Align(ui.Center).Gap(6).
			Child(ui.Div().Size(ui.Px(6), ui.Px(6)).Radius(3).Background(t.Success.Alpha(0.7))).
			Child(ui.Text(compactThousands(info.Apps) + " apps").FontSize(12).Medium())).
		Child(caption(ctx, status))
}

// titleBarHeight is the height of the window's title bar. The sidebar's header, beside it, is as high: the
// sidebar's 8 px padding, 4 px above the mark, the 24 px mark and 12 px below it.
const titleBarHeight = 48

// titleBar is the window's own title bar, above the pages: the back button and where you are, then the search
// field, the settings button and the window's buttons (minimize, maximize and close, as the desktop sets
// them). Its empty parts move the window, and a double-click maximizes it.
func (a *App) titleBar(ctx *ui.Context) ui.Element {
	var back ui.Element
	if len(a.history.Get()) > 1 {
		back = ui.IconButton(icons.ArrowLeft).Ghost().Small().Label("Back").Tooltip("Back").OnClick(a.back)
	}
	var search ui.Element
	if v := a.current(); v.isList() {
		// Installed and Updates filter their own list instead of searching the catalog.
		placeholder := "Filter installed apps…"
		switch v.page {
		case pageUpdates:
			placeholder = "Filter updates…"
		case pageTools:
			placeholder = "Filter commands…"
		case pageExtensions:
			placeholder = "Search extensions…"
		case pageAppearance:
			placeholder = map[string]string{lookPresets: "Filter presets…", lookFonts: "Search fonts…",
				lookIcons: "Search icon themes…", lookCursors: "Search cursor themes…",
				lookInstalled: "Search what's installed…"}[a.lookTabNow(ctx)]
		}
		label := "Filter apps"
		switch v.page {
		case pageExtensions:
			label = "Search extensions"
		case pageAppearance:
			label = "Search fonts and themes"
		}
		search = ui.TextInput(a.listFilter).Label(label).Placeholder(placeholder).Icon(icons.ListFilter).
			Small().Clearable().Width(ui.Full).Key("list-filter")
	} else {
		search = ui.TextInput(a.query).Label("Search apps").Placeholder("Search apps…").Icon(icons.Search).
			Small().Clearable().Width(ui.Full).Key("search").
			OnChange(a.typed).
			OnSubmit(func(s string) {
				a.search.Set(strings.TrimSpace(s))
				a.showSearch()
			})
	}
	settings := ui.IconButton(icons.Settings).Ghost().Small().Label("Settings").Tooltip("Settings").
		OnClick(func() { a.goTo(view{page: pageSettings}) })
	return ui.TitleBar().Height(ui.Px(titleBarHeight)).
		Styles(ui.TitleBarStyle{Bar: ui.Style{Padding: ui.Edges{Left: space4}}}).
		Child(back).Child(a.crumbs(ctx)).
		Trailing(ui.Div().Width(ui.Px(searchWidth(ctx))).Child(search), settings)
}

// searchWidth is the width of the title bar's search field: 340 px, narrower in a narrow window, so that where
// you are keeps room beside it.
func searchWidth(ctx *ui.Context) float32 {
	w, _ := ctx.WindowSize()
	return min(max(w-sidebarWidth-520, 180), 340)
}

// crumbs names the page on screen, after the page it was opened from when that helps.
func (a *App) crumbs(ctx *ui.Context) ui.Element {
	t := ctx.Theme()
	h := a.history.Get()
	v := h[len(h)-1]
	name := func(v view) string {
		switch v.page {
		case pageHome:
			return "Home"
		case pageSearch:
			return "Search"
		case pageSources:
			return "Sources"
		case pageCategory:
			return categoryLabel(v.arg)
		case pageSource:
			return catalog.SourceID(v.arg).Name()
		case pageInstalled:
			return "Installed"
		case pageUpdates:
			return "Updates"
		case pageSettings:
			return "Settings"
		case pageTools:
			return a.toolsTitle()
		case pageExtensions:
			return "Extensions"
		case pageAppearance:
			return "Appearance"
		}
		return ""
	}
	row := ui.Div().Row().Align(ui.Center).Gap(6).Shrink(1).MinWidth(ui.Px(0))
	if v.isDetail() {
		// The app's name comes from the query its page runs, so it is usually there already.
		app := v.arg // a preset's
		if v.page != pageLookPreset {
			res := a.appQuery(ctx, v.arg)
			app = ""
			if res.Data != nil {
				app = res.Data.Name
			}
		}
		for i := len(h) - 2; i >= 0; i-- {
			if n := name(h[i]); n != "" {
				row = row.Child(ui.Text(n).FontSize(13).TextColor(t.TextMuted).Shrink(0)).
					Child(ui.Text("/").FontSize(13).TextColor(t.TextSubtle))
				break
			}
		}
		return row.Child(ui.Text(app).FontSize(13).Medium().Truncate())
	}
	mark := ui.Element(ui.Icon(crumbIcon(v)).Size(15).Color(t.TextMuted))
	if v.page == pageSource {
		mark = sourceMark(ctx, catalog.SourceID(v.arg), 15, t.TextMuted)
	}
	return row.Child(mark).Child(ui.Text(name(v)).FontSize(13).Medium().Truncate())
}

// crumbIcon is the sidebar's icon for a view; a source's page shows the source's mark instead.
func crumbIcon(v view) *icons.Icon {
	switch v.page {
	case pageSearch:
		return icons.Search
	case pageSources:
		return icons.Layers
	case pageCategory:
		for _, c := range navCategories {
			if c.key == v.arg {
				return c.icon
			}
		}
		return icons.Flame
	case pageInstalled:
		return icons.Download
	case pageUpdates:
		return icons.RefreshCw
	case pageSettings:
		return icons.Settings
	case pageTools:
		return icons.SquareTerminal
	case pageExtensions:
		return icons.Puzzle
	case pageAppearance:
		return icons.SwatchBook
	}
	return icons.LayoutGrid
}

// typed reacts to the search field: it opens the search page and searches what the field holds, on every
// keystroke. A search takes 1 to 10 ms and the page keeps showing the previous results until the new ones
// are in, so there is no debounce: a debounce timer once left the page searching an older prefix of what
// was typed ("Godo" for "Godot").
func (a *App) typed(s string) {
	q := strings.TrimSpace(s)
	if q != "" {
		a.showSearch()
	}
	a.search.Set(q)
}

// showSearch opens the search page, unless it is open.
func (a *App) showSearch() {
	if a.current().page != pageSearch {
		a.open(view{page: pageSearch})
	}
}

// updates returns the available updates by InstalledApp.Key. Checking asks the network, so it is kept for
// ten minutes; jobs and the Refresh button check again.
func (a *App) updates(ctx *ui.Context) ui.QueryResult[map[string]string] {
	return ui.Query(ctx, "updates", func(c context.Context) (map[string]string, error) {
		a.checkExtensionUpdates(c, false)
		ups, err := a.s.Updates(c)
		if len(ups) > 0 || err == nil {
			a.checkedAt.Store(time.Now().UnixNano())
			// Partial results are still useful when one source can't be reached.
			return ups, nil
		}
		return ups, err
	}, ui.QueryStaleTime(10*time.Minute))
}

// canCheck reports whether the source of an installed app can tell when it has an update.
func (a *App) canCheck(in backend.InstalledApp) bool {
	_, ok := a.s.Backends[in.Source].(backend.UpdateChecker)
	return ok
}

// key makes a query key that changes when the catalog is replaced.
func (a *App) key(parts ...string) string {
	return strings.Join(append([]string{strconv.Itoa(a.catalogGen.Peek())}, parts...), ":")
}

// reloadCatalog makes every catalog query fetch again. It runs on the UI thread.
func (a *App) reloadCatalog(ctx *ui.Context) {
	a.catalogGen.Set(a.catalogGen.Peek() + 1)
	ui.InvalidateQueries(ctx, func(string) bool { return true })
}

// errText shortens an error for one line of the UI.
func errText(err error) string {
	if errors.Is(err, context.Canceled) {
		return "Cancelled"
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return msg
}

// StartOn opens the app on a page by name: "updates", "installed", "settings", "extensions" or
// "appearance". Others are ignored.
func (a *App) StartOn(page string) {
	switch page {
	case pageUpdates, pageInstalled, pageSettings:
		a.goTo(view{page: page})
	case pageExtensions:
		if a.s.Extensions != nil {
			a.goTo(view{page: page})
		}
	case pageAppearance:
		if a.s.Looks != nil {
			a.goTo(view{page: page})
		}
	}
}
