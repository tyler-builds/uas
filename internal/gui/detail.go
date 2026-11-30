package gui

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/tyler-builds/jamb/access"
	"github.com/tyler-builds/jamb/icons"
	"github.com/tyler-builds/jamb/markdown"
	"github.com/tyler-builds/jamb/ui"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/recommend"
	"github.com/tyler-builds/uas/internal/client/session"
	"github.com/tyler-builds/uas/internal/client/sysapps"
)

// pending is an install waiting for the user's OK.
type pending struct {
	app     *catalog.App
	listing catalog.Listing
}

// removal is a removal waiting for the user's OK.
type removal struct {
	app  backend.InstalledApp
	name string // the name to show
}

// listingKey identifies a listing among an app's listings.
func listingKey(l catalog.Listing) string {
	if r := l.Remote; r != nil {
		return string(l.Source) + "|" + r.Scope + "/" + r.Name + "|" + l.Ref
	}
	return string(l.Source) + "|" + l.Ref
}

// detailMaxWidth is how wide an app page grows.
const detailMaxWidth = 1240

// detailPage shows one app.
func (a *App) detailPage(ctx *ui.Context, id string) ui.Element {
	return ui.Component(func(ctx *ui.Context) ui.Element {
		res := a.appQuery(ctx, id)
		page := pageBody(detailMaxWidth).Gap(space6)
		switch {
		case res.Loading:
			return scroll(page.Child(ui.Skeleton().Height(ui.Px(150))).Child(ui.Skeleton().Height(ui.Px(90))).
				Child(ui.Skeleton().Height(ui.Px(320))))
		case res.Err != nil:
			return scroll(page.Child(ui.Empty("Could not open this app").Icon(icons.TriangleAlert).
				Description(errText(res.Err))))
		}
		app := res.Data

		var available []catalog.Listing
		for _, l := range app.Listings {
			if a.s.Available(l) {
				available = append(available, l)
			}
		}
		chosen := ui.Local(ctx, "source", "")
		choice, chooseErr := a.s.Choose(app, "")
		if chosen.Peek() == "" && chooseErr == nil {
			chosen.Set(listingKey(choice.Listing))
		}
		var listing catalog.Listing
		for _, l := range available {
			if listingKey(l) == chosen.Get() {
				listing = l
			}
		}

		// An app read from a link has one listing, shown (with its trust score and release notes) even when
		// there is nothing in it to install, so the page says what the project is and why.
		shown := listing
		if app.Live() && shown.Source == "" {
			shown = app.Listings[0]
		}
		// The figures are the picked source's, or those of the user's own AppImage when that is the copy
		// installed: its version, and no publisher check, which is the source's and not that file's.
		figures := shown
		if in, ok := a.addedCopy(ctx, app, listing); ok {
			figures = catalog.Listing{Version: in.Version}
		}
		page = page.Child(a.detailHeader(ctx, app, available, chosen, listing, chooseErr))
		if app.Live() {
			page = page.Child(a.liveNotice(ctx, app.Listings[0]))
		}
		if repoOnly(app) {
			page = page.Child(repoNotice(app.Listings[0]))
		}
		page = page.Child(statsStrip(ctx, app, figures))

		main := ui.Div().Column().Gap(space6).MinWidth(ui.Px(0))
		if len(app.Screenshots) > 0 {
			// Two screenshots side by side, sized to the main column.
			w, _ := ctx.WindowSize()
			mainW := min(w-sidebarWidth-space2-2, detailMaxWidth) - 2*pagePad
			if w-sidebarWidth > 1000 {
				mainW -= 290 + space6
			}
			shotW := (mainW - space3) / 2
			shots := ui.Div().Row().Gap(space3).Align(ui.Start)
			for i, s := range app.Screenshots {
				if i == 2 {
					break
				}
				url := s.ThumbURL
				if url == "" {
					url = s.URL
				}
				shots = shots.Child(a.screenshot(url, shotW, s.Caption))
			}
			main = main.Child(shots)
		}
		if app.Description != "" {
			main = main.Child(ui.Div().Column().Gap(space1).Child(heading("About")).
				Child(markdown.View(app.Description).Key("desc:" + app.ID).Label("Description").OnLink(openURL)))
		}
		if notes := changelogSection(ctx, app, shown); notes != nil {
			main = main.Child(notes)
		}
		if shown.Trust != nil {
			main = main.Child(trustPanel(ctx, shown))
		}
		if id := a.installedFlatpak(ctx, app); id != "" {
			main = main.Child(a.permissionsPanel(ctx, id))
		}
		side := a.sidePanel(ctx, app, listing, choice, chosen.Get() == listingKey(choice.Listing))

		// The side panel sits beside the main column when there is room, and under it otherwise.
		body := ui.Div().Column().Gap(space6)
		if w, _ := ctx.WindowSize(); w-sidebarWidth > 1000 {
			body = ui.Div().Row().Gap(space6).Align(ui.Start)
			side = ui.Div().Width(ui.Px(290)).Shrink(0).Child(side)
		}
		page = page.Child(body.Child(main.Grow(1).Basis(ui.Px(0))).Child(side))
		if more := a.moreLike(ctx, app); more != nil {
			page = page.Child(more)
		}
		return scroll(page)
	}).Key("detail:" + id)
}

// appQuery reads the app with an ID, for its page and the top bar's crumbs, which share it. An app the catalog
// doesn't have is read from its repo when the ID names one (Install from URL).
func (a *App) appQuery(ctx *ui.Context, id string) ui.QueryResult[*catalog.App] {
	return ui.Query(ctx, a.key("app", id), func(c context.Context) (*catalog.App, error) {
		db, err := a.catalog(c)
		if err != nil {
			return nil, err
		}
		return a.s.ResolveApp(c, db, id)
	})
}

// installedFlatpak returns the Flatpak app ID of the app's installed Flatpak copy (from Flathub or a
// repository the user added), or "".
func (a *App) installedFlatpak(ctx *ui.Context, app *catalog.App) string {
	installed := ui.Query(ctx, "installed", a.s.Installed, ui.QueryStaleTime(30*time.Second))
	for _, in := range installed.Data {
		if in.Source != catalog.SourceFlathub && in.Source != catalog.SourceFlatpakRepo {
			continue
		}
		for _, l := range app.Listings {
			if in.Matches(l) {
				return in.AppID
			}
		}
	}
	return ""
}

// detailHeader is the icon, name, summary and tags, with Install and the source picker on the right.
func (a *App) detailHeader(ctx *ui.Context, app *catalog.App, available []catalog.Listing,
	chosen *ui.Signal[string], listing catalog.Listing, chooseErr error) ui.Element {
	t := ctx.Theme()
	tags := ui.Div().Row().Wrap().Gap(space2)
	for i, c := range app.Categories {
		if i == 3 {
			break
		}
		tags = tags.Child(chip(ctx, categoryName(c)))
	}
	if app.Developer != "" {
		tags = tags.Child(chip(ctx, app.Developer))
	}
	var install ui.Element
	if len(available) == 0 {
		msg := "None of this app's sources can be installed on this system."
		switch {
		case app.Live():
			msg = "Nothing in its latest release can be installed here; see below."
		case chooseErr != nil:
			msg = chooseErr.Error()
		}
		install = ui.Div().Width(ui.Px(220)).Child(ui.Alert("Not available here").Warning().Description(msg))
	} else {
		install = a.installArea(ctx, app, available, chosen, listing)
	}
	return ui.Div().Row().Gap(space5).Align(ui.Center).
		Child(ui.Div().Size(ui.Px(88), ui.Px(88)).Radius(20).Background(t.Surface).Border(1, t.Border).Center().
			Shrink(0).Child(a.appIcon(ctx, app.IconURL, 60, app.Name))).
		Child(ui.Div().Column().Gap(space1).Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
			Child(ui.Text(app.Name).FontSize(24).Semibold()).
			Child(ui.Text(app.Summary).FontSize(14).TextColor(t.TextMuted)).
			Child(ui.Div().MarginTop(space2).Child(tags))).
		Child(install)
}

// installArea is the big Install button, or the installed state, over the source picker.
func (a *App) installArea(ctx *ui.Context, app *catalog.App, available []catalog.Listing, chosen *ui.Signal[string],
	listing catalog.Listing) ui.Element {
	installed := ui.Query(ctx, "installed", a.s.Installed, ui.QueryStaleTime(30*time.Second))
	var copy *backend.InstalledApp
	for _, in := range installed.Data {
		if in.Matches(listing) {
			in := in
			copy = &in
		}
	}
	// An AppImage the user added from a file is a copy too, though no listing describes it. It counts when
	// the picked source's copy isn't installed, and then the source picker has nothing to pick for it.
	added := false
	if in, ok := a.addedCopy(ctx, app, listing); ok {
		copy, added = &in, true
	}
	job, busy := a.running(app.ID)
	big := ui.ButtonStyle{Root: ui.Style{Height: ui.Px(34), FontSize: 14, Radius: radiusS}}
	// A copy that came with the system counts when no source's copy is installed.
	sys, hasSys := a.s.SystemApp(app)
	for _, in := range installed.Data {
		for _, l := range app.Listings {
			if in.Matches(l) {
				hasSys = false
			}
		}
	}

	var action ui.Element
	switch {
	case installed.Loading:
		// Disabled as well as Loading: a loading button exposes no busy state to assistive technology.
		action = ui.Button("Install").Primary().Large().Width(ui.Full).Styles(big).Loading(true)
	case copy != nil:
		action = a.installedAction(ctx, *copy, app, busy, big)
	case hasSys:
		action = a.systemAction(ctx, sys, app, listing, busy, big)
	default:
		action = ui.Button("Install").Icon(icons.Download).Primary().Large().Width(ui.Full).Styles(big).
			Loading(busy).OnClick(func() { a.requestInstall(ctx, app, listing) })
	}

	opts := make([]ui.Option[string], 0, len(available))
	for _, l := range available {
		opts = append(opts, ui.Option[string]{Value: listingKey(l), Label: listingLabel(l)})
	}
	// The source's logo before its label, in the closed picker and in its list.
	withMark := func(opt ui.Option[string], _ ui.PartState) ui.Element {
		for _, l := range available {
			if listingKey(l) == opt.Value {
				return ui.Div().Row().Align(ui.Center).Gap(space2).
					Child(sourceMark(ctx, l.Source, 16, sourceColor(ctx, l.Source))).
					Child(ui.Text(listingLabel(l)).FontSize(13).Truncate())
			}
		}
		return ui.Text(opt.Label)
	}
	picker := ui.Select(chosen, opts...).Label("Install from").Small().Width(ui.Full).
		RenderValue(withMark).RenderOption(withMark)
	col := ui.Div().Column().Gap(space2).Width(ui.Px(230)).Shrink(0).Child(action).Child(ui.If(!added, picker))
	if busy {
		col = col.Child(ui.Div().Row().Gap(space2).Align(ui.Center).
			Child(ui.ProgressRing().Size(ui.RingSmall).Label(job.title)).
			Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).Child(caption(ctx, job.status).Truncate())))
	}
	return col
}

// stat is one figure of a stats strip.
type stat struct {
	icon         *icons.Icon
	value, label string
	color        ui.Color
	tip          string
}

// addedCopy returns the AppImage the user added from a file that is this app, when the picked source's own
// copy isn't installed: the copy the page then manages (see session.AddedCopy).
func (a *App) addedCopy(ctx *ui.Context, app *catalog.App, listing catalog.Listing) (backend.InstalledApp, bool) {
	installed := ui.Query(ctx, "installed", a.s.Installed, ui.QueryStaleTime(30*time.Second))
	for _, in := range installed.Data {
		if in.Matches(listing) {
			return backend.InstalledApp{}, false
		}
	}
	return session.AddedCopy(installed.Data, app)
}

// statsStrip is the row of key figures under the header, split by dividers.
func statsStrip(ctx *ui.Context, app *catalog.App, listing catalog.Listing) ui.Element {
	t := ctx.Theme()
	var stats []stat
	switch {
	case app.Popularity > 0:
		stats = append(stats, stat{icons.Download, compact(app.Popularity), "Installs a year", t.TextMuted,
			"Flathub's installs last month times 12, or Homebrew's installs on request in the past year"})
	case app.Stars > 0:
		stats = append(stats, stat{icons.Star, compact(app.Stars), "GitHub stars", t.TextMuted, ""})
	}
	if !app.Updated.IsZero() {
		stats = append(stats, stat{icons.Clock, app.Updated.Local().Format("Jan 2, 2006"), "Latest release", t.TextMuted, ""})
	}
	if listing.Version != "" {
		stats = append(stats, stat{icons.Tag, shortVersion(listing.Version), "Version", t.TextMuted, listing.Version})
	}
	switch {
	case listing.Verified:
		stats = append(stats, stat{icons.ShieldCheck, "Verified", "Publisher", t.Success, verifiedTip})
	case listing.Trust != nil:
		c := t.Success
		if listing.Trust.Score < 50 {
			c = t.Danger
		} else if listing.Trust.Score < 70 {
			c = t.Warning
		}
		stats = append(stats, stat{icons.ShieldCheck, fmt.Sprintf("%d / 100", listing.Trust.Score), "Trust score", c,
			"How well kept the project is; see the breakdown below"})
	case listing.Source == catalog.SourceFlatpakRepo:
		// No score to show, and none made up: the repository is the user's choice, not one uas looked at.
		stats = append(stats, stat{icons.ShieldAlert, "Not vetted", "Trust score", t.Warning,
			"uas has no trust score for a repository you added, and no install counts"})
	}
	if len(app.Categories) > 0 {
		// The source is in the side panel and the picker; the category rounds out the strip.
		if c := mainCategory(app.Categories); c != "" && len(stats) < 4 {
			stats = append(stats, stat{icons.LayoutGrid, c, "Category", t.TextMuted, ""})
		}
	}
	return statRow(ctx, stats)
}

// statRow lays out a stats strip.
func statRow(ctx *ui.Context, stats []stat) ui.Element {
	t := ctx.Theme()
	row := ui.Div().Row().Align(ui.Stretch).BorderEdges(ui.Edges{Top: 1, Bottom: 1}, t.Border)
	for i, s := range stats {
		cell := ui.Div().Column().Gap(space1).Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
			PaddingX(space4).PaddingY(space4).
			Child(ui.Div().Row().Align(ui.Center).Gap(6).
				Child(ui.Icon(s.icon).Size(13).Color(s.color)).
				Child(caption(ctx, s.label))).
			Child(ui.Text(s.value).FontSize(15).Semibold())
		if i > 0 {
			cell = cell.BorderEdges(ui.Edges{Left: 1}, t.Border)
		}
		if s.tip != "" {
			cell = cell.Tooltip(s.tip)
		}
		row = row.Child(cell)
	}
	return row
}

// shortVersion trims distro release suffixes, so "5.6.1-3.fc45" shows as "5.6.1".
func shortVersion(v string) string {
	if i := strings.IndexByte(v, '-'); i > 0 && strings.ContainsAny(v[:i], ".") {
		return v[:i]
	}
	return v
}

// sidePanel lists the source, license and developer, the install notes, and Report an Issue.
func (a *App) sidePanel(ctx *ui.Context, app *catalog.App, listing catalog.Listing, choice recommend.Choice,
	recommended bool) ui.Element {
	t := ctx.Theme()
	// Properties are rows of a muted label and a value, as in an issue tracker's side panel.
	props := ui.Div().Column().Gap(space1)
	field := func(label string, value ui.Element) {
		props = props.Child(ui.Div().Row().Align(ui.Center).Gap(space3).MinHeight(ui.Px(30)).
			Child(ui.Div().Width(ui.Px(80)).Shrink(0).Child(muted(ctx, label))).
			Child(ui.Div().Row().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).Child(value)))
	}
	value := func(s string) *ui.TextElement { return ui.Text(s).FontSize(13).Medium().Truncate() }
	// With the user's own AppImage installed, the panel is about that copy, not a source they didn't use.
	added, isAdded := a.addedCopy(ctx, app, listing)
	if isAdded {
		field("Source", ui.Div().Row().Align(ui.Center).Gap(6).Tooltip(sourceTips[catalog.SourceAppImage]).
			Child(sourceMark(ctx, catalog.SourceAppImage, 14, sourceColor(ctx, catalog.SourceAppImage))).
			Child(value("Your AppImage")))
	} else if listing.Source != "" {
		src := ui.Div().Row().Align(ui.Center).Gap(6).
			Child(sourceMark(ctx, listing.Source, 14, sourceColor(ctx, listing.Source))).
			Child(value(listing.SourceName()))
		if r := listing.Remote; r != nil {
			src = src.Tooltip(r.URL + " (" + r.Name + ", " + scopeWords(r.Scope) + ")")
		}
		if a.liveReady(ctx, app, listing) {
			src = src.Child(ui.Div().Shrink(0).Role(access.RoleImage).Label(liveLabel).Tooltip(liveTip).
				Child(ui.Icon(icons.Zap).Size(14).Color(t.Success)))
		}
		field("Source", src)
	}
	if app.License != "" {
		field("License", ui.Div().Tooltip(app.License).Child(value(licenseName(app.License))))
	}
	if app.Developer != "" {
		dev := ui.Element(value(app.Developer))
		if web := app.Homepage; strings.HasPrefix(web, "http") {
			dev = ui.Div().Row().Align(ui.Center).Gap(5).MinWidth(ui.Px(0)).Cursor(ui.CursorPointer).
				Tooltip(web).OnClick(func() { openURL(web) }).
				Child(value(app.Developer)).
				Child(ui.Icon(icons.ArrowUpRight).Size(13).Color(t.TextSubtle))
		}
		field("Developer", dev)
	}
	panel := ui.Div().Column().Gap(space3).Child(props)

	// The notes, the "Why" toggle and the links share one row style: an icon in a fixed column, then text.
	notes := ui.Div().Column().Gap(space1)
	if isAdded {
		how := "It doesn't say where its updates come from, so uas can't update it."
		if added.Origin != "" {
			how = "uas updates it from " + added.Origin + "."
		}
		notes = notes.Child(infoRow(ctx, icons.FileBox, t.TextSubtle, "You added this app as an AppImage file. "+how))
		if listing.Source != "" {
			notes = notes.Child(infoRow(ctx, icons.Info, t.TextSubtle, "It is also on "+listing.Source.Name()+
				". To switch, remove the AppImage, then install it from there."))
		}
	} else if choice.Reason != "" {
		if recommended {
			notes = notes.Child(infoRow(ctx, icons.Sparkles, brandColor(t), "Recommended: "+choice.Reason+"."))
		} else {
			notes = notes.Child(infoRow(ctx, icons.Sparkles, brandColor(t), "uas recommends "+
				listingLabel(choice.Listing)+": "+choice.Reason+"."))
		}
	}
	if !isAdded && listing.Source != "" {
		for _, n := range a.s.InstallNotes(listing) {
			notes = notes.Child(infoRow(ctx, icons.Info, t.TextSubtle, n))
		}
		notes = notes.Child(a.whyPanel(ctx, app, listing))
	}
	// With no source to install from there are no notes, and no second divider.
	if isAdded || choice.Reason != "" || listing.Source != "" {
		panel = panel.Child(ui.Div().Height(ui.Px(1)).Background(t.Border)).Child(notes)
	}

	bugs := ""
	for _, l := range app.Listings {
		if strings.HasPrefix(l.BugTracker, "http") {
			bugs = l.BugTracker
			break
		}
	}
	link := func(icon *icons.Icon, label, url string) ui.Element {
		return actionRow(ctx, icon, label, icons.ArrowUpRight).Role(access.RoleLink).Tooltip(url).
			OnClick(func() { openURL(url) })
	}
	links := ui.Div().Column().Gap(space1)
	if bugs != "" {
		links = links.Child(link(icons.Flag, "Report an issue", bugs))
	}
	if strings.HasPrefix(app.VCSURL, "http") {
		links = links.Child(link(icons.Code, "Source code", app.VCSURL))
	}
	return panel.Child(ui.Div().Height(ui.Px(1)).Background(t.Border)).Child(links)
}

// mainCategory is the first of an app's categories that the sidebar has, or its first category.
func mainCategory(cats []string) string {
	for _, c := range cats {
		for _, n := range navCategories {
			if n.key == c {
				return n.label
			}
		}
	}
	if len(cats) > 0 {
		return cats[0]
	}
	return ""
}

// licenseName makes an SPDX expression readable: "LicenseRef-proprietary=https://..." is "Proprietary".
func licenseName(l string) string {
	switch {
	case strings.HasPrefix(l, "LicenseRef-proprietary"):
		return "Proprietary"
	case strings.HasPrefix(l, "LicenseRef-"):
		return "Custom license"
	}
	return l
}

// categoryName is the sidebar's word for an AppStream category, or the category itself.
func categoryName(c string) string {
	for _, n := range navCategories {
		if n.key == c {
			return n.label
		}
	}
	return c
}

// statusChip is a small colored label, such as a trust verdict.
func statusChip(ctx *ui.Context, label string, c ui.Color) ui.Element {
	return ui.Div().Row().Align(ui.Center).Gap(6).PaddingX(10).Height(ui.Px(24)).Radius(12).Shrink(0).
		Background(c.Alpha(0.14)).
		Child(ui.Div().Size(ui.Px(6), ui.Px(6)).Radius(3).Background(c)).
		Child(ui.Text(label).FontSize(12).Semibold().TextColor(c))
}

// installedAction is the big button of an installed app: Update when there is one, else Open when uas finds
// its launcher, else the installed state. Under it is a line with the installed version and Remove.
func (a *App) installedAction(ctx *ui.Context, in backend.InstalledApp, app *catalog.App, busy bool,
	big ui.ButtonStyle) ui.Element {
	t := ctx.Theme()
	ups := a.updates(ctx)
	version, hasUpdate := ups.Data[in.Key()]
	hasUpdate = hasUpdate && a.canCheck(in)

	var main, notes ui.Element
	if hasUpdate {
		label, tip := updateLabel(in.Version, version)
		update := func() {
			a.startJob(ctx, app.ID, "Updating "+app.Name, a.s.NeedsRestart(in.Source), app.Name+" is up to date",
				func(c context.Context, p func(backend.Progress)) error { return a.s.Update(c, in, p) })
		}
		main = ui.Button(label).Icon(icons.Download).Primary().Large().Width(ui.Full).Styles(big).
			Tooltip(tip).Loading(busy).OnClick(update)
		if w := updateNotes(app, in, version); w != nil {
			if !busy {
				w.update = update
			}
			notes = ui.Button("What's new").Ghost().Small().Disabled(busy).Tooltip("What changed since your version").
				OnClick(func() { a.whatsNew.Set(w) })
		}
	} else if path := a.launcher(ctx, in, app.ID); path != "" {
		// Installed with nothing to update: the button opens the app.
		main = ui.Button("Open").Icon(icons.ExternalLink).Primary().Large().Width(ui.Full).Styles(big).
			Disabled(busy).OnClick(func() {
			if err := a.s.Launch(path); err != nil {
				ctx.Toast(ui.ToastError, errText(err)).Title("Could not open " + app.Name)
			}
		})
	} else {
		// Nothing to open, as for a command-line tool or a package that waits for a restart.
		label := "Installed"
		if in.Pending {
			label += " (after restart)"
		}
		main = ui.Div().Row().Align(ui.Center).Justify(ui.Center).Gap(space2).Height(ui.Px(36)).Radius(radiusS).
			Background(t.AccentSoft).
			Child(ui.Icon(icons.CircleCheck).Size(16).Color(t.Success)).
			Child(ui.Text(label).FontSize(14).Medium())
	}

	status := ""
	if in.Version != "" && notes == nil {
		// With an update's notes to open, the installed version is in them instead, to leave room.
		status = "Version " + in.Version
	}
	if in.Source == catalog.SourceAppImage {
		// Not one of the sources the page lists: say what the installed copy is.
		status = strings.TrimSpace("Your AppImage · " + in.Version)
		if in.Version == "" || notes != nil {
			status = "Your AppImage"
		}
	}
	line := ui.Div().Row().Align(ui.Center).Gap(space2).
		Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
			Child(caption(ctx, status).Truncate())).
		Child(notes).
		Child(ui.Button("Remove").Ghost().Small().Disabled(busy).
			OnClick(func() { a.removing.Set(&removal{app: in, name: app.Name}) }))
	return ui.Div().Column().Gap(space1).Child(main).Child(line)
}

// systemAction is the install area of an app that came with the system: Open, where it came from, and a way
// to install a source's copy too (Steam's Flatpak, say, beside the system's).
func (a *App) systemAction(ctx *ui.Context, sys sysapps.App, app *catalog.App, l catalog.Listing, busy bool,
	big ui.ButtonStyle) ui.Element {
	tip := "Open " + app.Name
	if sys.Version != "" {
		tip += " " + sys.Version
	}
	open := ui.Button("Open").Icon(icons.ExternalLink).Primary().Large().Width(ui.Full).Styles(big).
		Tooltip(tip).Disabled(busy).OnClick(func() {
		if err := a.s.Launch(sys.Desktop); err != nil {
			ctx.Toast(ui.ToastError, errText(err)).Title("Could not open " + app.Name)
		}
	})
	status := a.s.SystemAppLabel()
	line := ui.Div().Row().Align(ui.Center).Gap(space2).
		Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).Child(caption(ctx, status).Truncate()))
	if l.Source != "" {
		line = line.Child(ui.Button("Install too").Ghost().Small().Disabled(busy).
			Tooltip("Install " + app.Name + " from " + l.Source.Name() + " as well; you'd have two copies").
			OnClick(func() { a.requestInstall(ctx, app, l) }))
	}
	return ui.Div().Column().Gap(space1).Child(open).Child(line)
}

// launcher finds an installed app's launcher, kept for a minute since it reads the disk.
func (a *App) launcher(ctx *ui.Context, in backend.InstalledApp, appID string) string {
	res := ui.Query(ctx, "launcher:"+in.Key()+"|"+in.Desktop, func(context.Context) (string, error) {
		return a.s.Launcher(in, appID), nil
	}, ui.QueryStaleTime(time.Minute))
	return res.Data
}

// infoRow is a line of the side panel: an icon in a fixed column, then text that wraps.
func infoRow(ctx *ui.Context, icon *icons.Icon, color ui.Color, text string) ui.Element {
	t := ctx.Theme()
	return ui.Div().Row().Gap(space2).Align(ui.Start).PaddingY(space1).
		Child(ui.Div().Width(ui.Px(16)).Height(ui.Px(18)).Center().Shrink(0).Child(ui.Icon(icon).Size(14).Color(color))).
		Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
			Child(ui.Text(text).FontSize(13).TextColor(t.TextMuted)))
}

// actionRow is a clickable line of the side panel in the infoRow style, with a mark at the end.
func actionRow(ctx *ui.Context, icon *icons.Icon, label string, end *icons.Icon) *ui.DivElement {
	t := ctx.Theme()
	return ui.Div().Row().Gap(space2).Align(ui.Center).PaddingY(space1).Cursor(ui.CursorPointer).
		Label(label).TabIndex(0).
		Child(ui.Div().Width(ui.Px(16)).Height(ui.Px(18)).Center().Shrink(0).
			Child(ui.Icon(icon).Size(14).Color(t.TextSubtle))).
		Child(ui.Text(label).FontSize(13).TextColor(t.TextMuted)).
		Child(ui.Icon(end).Size(13).Color(t.TextSubtle))
}

// whyPanel explains what installing from the picked source means and how the app's other sources compare.
// It opens from a "Why this source?" link, so the box stays short.
func (a *App) whyPanel(ctx *ui.Context, app *catalog.App, listing catalog.Listing) ui.Element {
	return ui.Component(func(ctx *ui.Context) ui.Element {
		t := ctx.Theme()
		open := ui.Local(ctx, "open", false)
		toggle := func(icon *icons.Icon) ui.Element {
			return actionRow(ctx, icons.CircleQuestionMark, "Why "+listing.SourceName()+"?", icon).
				Role(access.RoleButton).OnClick(func() { open.Set(!open.Peek()) })
		}
		if !open.Get() {
			return toggle(icons.ChevronDown)
		}
		bullet := func(s string) ui.Element {
			return ui.Div().Row().Gap(8).Align(ui.Start).
				Child(ui.Text("•").FontSize(13).TextColor(t.TextMuted)).
				Child(ui.Text(s).FontSize(13).Grow(1).Basis(ui.Px(0)))
		}
		panel := ui.Div().Column().Gap(6).
			Child(toggle(icons.ChevronUp)).
			Child(ui.Text("Installing from " + listingLabel(listing) + ":").FontSize(13).Semibold())
		for _, tr := range recommend.Traits(listing, a.s.System()) {
			panel = panel.Child(bullet(tr))
		}
		if alts := recommend.Alternatives(app, a.s.System(), listing); len(alts) > 0 {
			panel = panel.Child(ui.Text("Other sources:").FontSize(13).Semibold().MarginTop(6))
			for _, alt := range alts {
				panel = panel.Child(bullet(listingLabel(alt.Listing) + ": not picked because " + alt.Because + "."))
			}
		}
		return panel
	}).Key("why:" + listingKey(listing))
}

// listingLabel names a listing in the source picker.
func listingLabel(l catalog.Listing) string {
	parts := []string{l.SourceName()}
	switch l.Source {
	case catalog.SourceFedora, catalog.SourceDebian, catalog.SourceUbuntu:
		// "fedora-45" is "Fedora 45", "ubuntu-24.04" "Ubuntu 24.04".
		if _, ver, ok := strings.Cut(l.Distro, "-"); ok {
			parts[0] = l.Source.Name() + " " + ver
		}
	case catalog.SourceCOPR:
		parts = append(parts, l.Project)
	}
	if l.Version != "" {
		parts = append(parts, l.Version)
	}
	s := strings.Join(parts, " · ")
	switch {
	case l.Verified:
		s += " (verified)"
	case l.Trust != nil:
		s += fmt.Sprintf(" (trust %d)", l.Trust.Score)
	}
	return s
}

// requestInstall installs at once from reviewed sources, and asks first for the others.
func (a *App) requestInstall(ctx *ui.Context, app *catalog.App, l catalog.Listing) {
	switch l.Source {
	case catalog.SourceGitHub, catalog.SourceCodeberg, catalog.SourceCOPR, catalog.SourceFedora,
		catalog.SourceFlatpakRepo:
		a.confirm.Set(&pending{app: app, listing: l})
	default:
		a.install(ctx, app, l)
	}
}

func (a *App) install(ctx *ui.Context, app *catalog.App, l catalog.Listing) {
	restart := a.s.NeedsRestart(l.Source)
	a.startJob(ctx, app.ID, "Installing "+app.Name, restart, app.Name+" is installed",
		func(c context.Context, p func(backend.Progress)) error { return a.s.Install(c, l, p) })
}

// liveKeyPrefix starts the query keys of live checks (see liveQuery), and liveQuietKeyPrefix those of
// whether a check can run without asking for a password (see liveReady).
const (
	liveKeyPrefix      = "live:"
	liveQuietKeyPrefix = "live-quiet:"
)

// The live install mark's name and tooltip.
const (
	liveLabel = "Installs without a restart"
	liveTip   = "Installs without a restart. It's added to the running system now, and stays after a restart."
)

// liveQuery checks whether installing l can skip the restart (see session.CheckLive). The app page and the
// install dialog share the answer, so Install doesn't run the dry run again; it stays fresh for a few
// minutes, and jobs that change the system invalidate it. Leaving the page cancels a check in flight.
func (a *App) liveQuery(ctx *ui.Context, l catalog.Listing, enabled bool) ui.QueryResult[backend.Live] {
	return ui.Query(ctx, liveKeyPrefix+listingKey(l), func(c context.Context) (backend.Live, error) {
		return a.s.CheckLive(c, l), nil
	}, ui.QueryStaleTime(3*time.Minute), ui.QueryEnabled(enabled))
}

// liveReady reports whether the app page should mark l as installing without a restart. It checks in the
// background, only for a source that can (layered Fedora packages) and an app that isn't installed, and
// says no while the check runs and when it says no or can't tell. The user hasn't asked to install, so the
// check must not ask for a password: it runs only right after polkit has said, without asking, that it
// may (see session.CheckWithoutPrompt).
func (a *App) liveReady(ctx *ui.Context, app *catalog.App, l catalog.Listing) bool {
	if !a.s.CanInstallLive(l) {
		return false
	}
	installed := ui.Query(ctx, "installed", a.s.Installed, ui.QueryStaleTime(30*time.Second))
	have := installed.Loading
	for _, in := range installed.Data {
		if in.Matches(l) {
			have = true
		}
	}
	if _, ok := a.addedCopy(ctx, app, l); ok {
		have = true
	}
	if _, ok := a.s.SystemApp(app); ok {
		have = true
	}
	// Not while the app's own job runs or the installed list refreshes after one: the app may be installed
	// by now, and the check would be a wasted dry run.
	_, busy := a.running(app.ID)
	// Asked again each time the page opens (stale at once), and trusted only once that answer is in.
	quiet := ui.Query(ctx, liveQuietKeyPrefix+string(l.Source), func(c context.Context) (bool, error) {
		return a.s.CheckWithoutPrompt(c, l), nil
	}, ui.QueryEnabled(!have))
	allowed := quiet.Data && !quiet.Fetching
	res := a.liveQuery(ctx, l, allowed && !have && !busy && !installed.Fetching)
	return allowed && !have && !res.Fetching && res.Data.OK
}

// installLive installs into the running system too, so the app works without a restart.
func (a *App) installLive(ctx *ui.Context, app *catalog.App, l catalog.Listing) {
	a.startJob(ctx, app.ID, "Installing "+app.Name, false, app.Name+" is installed and ready to use",
		func(c context.Context, p func(backend.Progress)) error { return a.s.InstallLive(c, l, p) })
}

// confirmDialog asks before installing from a source that is unreviewed or changes the system image.
func (a *App) confirmDialog(ctx *ui.Context) ui.Element {
	p := a.confirm.Get()
	if p == nil {
		return ui.Div().Display(false)
	}
	// A component of its own, so the live check and the choice start over for each install. The install
	// runs on the app's context, which outlives the dialog.
	appCtx := ctx
	return ui.Component(func(ctx *ui.Context) ui.Element { return a.confirmBox(ctx, appCtx, p) }).
		Key("confirm:" + listingKey(p.listing))
}

func (a *App) confirmBox(ctx, appCtx *ui.Context, p *pending) ui.Element {
	t := ctx.Theme()
	l := p.listing
	title := fmt.Sprintf("Install %s from %s?", p.app.Name, listingLabel(l))
	body := ui.Div().Column().Gap(8)
	for _, n := range a.s.InstallNotes(l) {
		body = body.Child(ui.Text(n).FontSize(13))
	}
	// A layered package that only adds packages can go into the running system too: check, and offer it.
	checking, live := false, false
	nowOrLater := ui.Local(ctx, "live", true)
	if a.s.CanInstallLive(l) {
		res := a.liveQuery(ctx, l, true)
		checking = res.Loading || res.Fetching
		live = !checking && res.Data.OK
		switch {
		case checking:
			body = body.Child(ui.Div().Row().Gap(space2).Align(ui.Center).
				Child(ui.ProgressRing().Size(ui.RingSmall).Label("Checking")).
				Child(ui.Text("Checking whether it can work without a restart…").FontSize(13).
					TextColor(t.TextMuted)))
		case live:
			body = body.Child(ui.RadioGroup(nowOrLater,
				ui.Option[bool]{Value: true, Label: "Install now (no restart needed)"},
				ui.Option[bool]{Value: false, Label: "Install at the next restart"}).
				Label("When it takes effect"))
		default:
			body = body.Child(ui.Text("It takes effect after a restart: " + res.Data.Why + ".").FontSize(13))
		}
	}
	if l.Trust != nil {
		body = body.Child(trustPanel(ctx, l))
	}
	intent := ui.AlertDialogConfirm
	if l.Live || l.Source == catalog.SourceFlatpakRepo || (l.Trust != nil && (l.Trust.Score < 60 || len(l.Trust.Flags) > 0)) {
		intent = ui.AlertDialogWarning
	}
	message := "This source is not reviewed by a distribution."
	switch {
	case l.Live:
		message = "Install it only if you trust its developer."
	case l.Source == catalog.SourceFlatpakRepo:
		message = "uas didn't vet this repository. Install it only if you trust who runs it."
	case a.s.NeedsRestart(l.Source) && l.Source == catalog.SourceFedora:
		message = "This adds the package to your system image."
	case l.Source.Distribution():
		message = "This installs the package for every user of this computer."
	}
	return ui.AlertDialog(title, message).Intent(intent).Body(body).
		Confirm("Install", func() {
			a.confirm.Set(nil)
			if live && nowOrLater.Peek() {
				a.installLive(appCtx, p.app, l)
			} else {
				a.install(appCtx, p.app, l)
			}
		}).
		ConfirmLoading(checking).
		Cancel("", func() { a.confirm.Set(nil) })
}

// removeDialog asks before removing an app.
func (a *App) removeDialog(ctx *ui.Context) ui.Element {
	r := a.removing.Get()
	if r == nil {
		return ui.Div().Display(false)
	}
	msg := "Its settings in your home folder are kept."
	if a.s.NeedsRestart(r.app.Source) {
		msg = "It is removed from your system image at the next restart."
	}
	return ui.AlertDialog("Remove "+r.name+"?", msg).Intent(ui.AlertDialogDestructive).
		Confirm("Remove", func() {
			a.removing.Set(nil)
			in := r.app
			id := in.AppID
			if v := a.history.Peek()[len(a.history.Peek())-1]; v.page == pageApp {
				id = v.arg // the job shows on the app page it was started from
			}
			a.startJob(ctx, id, "Removing "+r.name, a.s.NeedsRestart(in.Source), r.name+" is removed",
				func(c context.Context, p func(backend.Progress)) error { return a.s.Remove(c, in, p) })
		}).
		Cancel("", func() { a.removing.Set(nil) })
}

// trustPanel shows a trust score, its signals and its warnings.
func trustPanel(ctx *ui.Context, l catalog.Listing) ui.Element {
	t := ctx.Theme()
	tr := l.Trust
	color, verdict := t.Success, "Well kept"
	switch {
	case tr.Score < 50:
		color, verdict = t.Danger, "Little evidence"
	case tr.Score < 70:
		color, verdict = t.Warning, "Some evidence"
	}
	what := "How well kept this GitHub project is. It doesn't review the code."
	switch l.Source {
	case catalog.SourceCOPR:
		what = "How well kept this COPR project is, from its build history. Fedora doesn't review it."
	case catalog.SourcePling:
		what = "How much evidence there is that this Pling item is used and kept up. Nobody reviews what is " +
			"uploaded to Pling, so it scores lower than a GitHub project could."
	}
	score := ui.Div().Column().Align(ui.Center).Justify(ui.Center).Size(ui.Px(84), ui.Px(84)).Radius(42).
		Border(3, color).Background(color.Alpha(0.10)).Shrink(0).
		Child(ui.Text(fmt.Sprint(tr.Score)).FontSize(26).Bold().TextColor(color)).
		Child(caption(ctx, "of 100"))
	panel := ui.Card().Gap(space4).Padding(space6).
		Child(ui.Div().Row().Gap(space5).Align(ui.Center).
			Child(score).
			Child(ui.Div().Column().Gap(space1).Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
				Child(ui.Div().Row().Gap(space2).Align(ui.Center).
					Child(heading("Trust score")).
					Child(statusChip(ctx, verdict, color))).
				Child(muted(ctx, what))))
	grid := ui.Div().Grid(ui.Px(220), ui.Fr(1), ui.Px(52)).Gap(space4).Align(ui.Center)
	for _, sg := range tr.Signals {
		frac := float64(sg.Points) / float64(max(sg.Max, 1))
		grid = grid.
			Child(ui.Div().Column().Gap(2).
				Child(ui.Text(sg.Name).FontSize(13).Semibold()).
				Child(caption(ctx, sg.Detail))).
			Child(ui.ProgressBar(frac).HideValue().Color(color).Label(sg.Name)).
			Child(ui.Text(fmt.Sprintf("%d/%d", sg.Points, sg.Max)).FontSize(13).Semibold().Align(ui.End))
	}
	panel = panel.Child(grid)
	for _, f := range tr.Flags {
		panel = panel.Child(ui.Alert(f).Warning())
	}
	return panel
}

// moreLike is a row of popular apps in the app's main category, or nil when it has none.
func (a *App) moreLike(ctx *ui.Context, app *catalog.App) ui.Element {
	key := ""
	for _, c := range app.Categories {
		for _, n := range navCategories {
			if n.key == c && key == "" {
				key = c
			}
		}
	}
	if key == "" {
		return nil
	}
	cols := gridColumns(ctx, detailMaxWidth, 260, 4)
	res := a.browse(ctx, catalog.BrowseQuery{AppsOnly: true, Category: key, Order: catalog.OrderPopular, Limit: cols + 1})
	grid := ui.Div().Grid(repeatFr(cols)...).Gap(space3)
	n := 0
	for _, r := range res.Data {
		if r.ID == app.ID || n == cols {
			continue
		}
		grid = grid.Child(a.appCard(ctx, r))
		n++
	}
	if n == 0 {
		return nil
	}
	return ui.Div().Column().Gap(space3).MarginTop(space4).
		Child(sectionHeader(ctx, "More in "+categoryLabel(key), "", linkButton(ctx, "See all", icons.ArrowRight, func() {
			a.browseOrder.Set(catalog.OrderPopular)
			a.open(view{page: pageCategory, arg: key})
		}))).
		Child(grid)
}

// details lists the app's license and links.
// openURL opens a web link in the default browser.
func openURL(url string) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return
	}
	cmd := exec.Command("xdg-open", url)
	if err := cmd.Start(); err == nil {
		go cmd.Wait()
	}
}

// repoOnly reports whether the app comes only from Flatpak repositories the user added: the catalog doesn't
// have it.
func repoOnly(app *catalog.App) bool {
	return strings.HasPrefix(app.ID, string(catalog.SourceFlatpakRepo)+":")
}

// repoNotice says, on the page of an app only the user's repositories have, where it comes from and that
// uas has nothing to say about how far to trust it.
func repoNotice(l catalog.Listing) ui.Element {
	where := "a Flatpak repository on this system"
	if r := l.Remote; r != nil {
		where = r.Label() + " (" + r.URL + "), a Flatpak repository on this system"
	}
	return ui.Alert("Not in uas's catalog").Warning().Description("This app is from " + where + ". uas didn't " +
		"vet the repository, so there is no trust score or install count. Flatpak checks the app against the " +
		"repository's signing key, and it runs in a sandbox.")
}
