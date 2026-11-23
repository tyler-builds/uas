package gui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyler-builds/jamb/dialog"
	"github.com/tyler-builds/jamb/icons"
	"github.com/tyler-builds/jamb/ui"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/session"
)

// Flatpak repositories besides Flathub (Settings → Flatpak repositories) and installing from a file
// (Installed's Install from file, and the empty search page). Flatpak's own list of remotes is the list, so
// repositories added outside uas show up too.

// reposKey is the query key of the repository list.
const reposKey = "repos"

// repoAdding is the Add repository dialog's state: what was typed, and once read, the repository.
type repoAdding struct {
	text    string
	reading bool
	err     string
	plan    *session.RepoPlan
}

// reposSection lists the repositories in Settings, with Add and Remove.
func (a *App) reposSection(ctx *ui.Context) ui.Element {
	t := ctx.Theme()
	res := ui.Query(ctx, reposKey, a.s.Repositories, ui.QueryStaleTime(30*time.Second))
	var add ui.Element = ui.Button("Add repository").Icon(icons.Plus).Secondary().Small().
		Tooltip("Add a Flatpak repository from its .flatpakrepo file or link").
		OnClick(func() { a.repoAdd.Set(&repoAdding{}) })
	icon := sourceMark(ctx, catalog.SourceFlatpakRepo, 18, sourceColor(ctx, catalog.SourceFlatpakRepo))
	var rows []ui.Element
	switch {
	case a.s.Platform.Flatpak == "":
		rows = append(rows, settingsRow(ctx, icon, "Flatpak isn't installed", "", nil))
		add = nil
	case res.Loading:
		rows = append(rows, ui.Skeleton().Height(ui.Px(52)))
	case res.Err != nil:
		rows = append(rows, settingsRow(ctx, ui.Icon(icons.TriangleAlert).Size(18).Color(t.Warning),
			"Could not list the repositories", errText(res.Err), nil))
	case len(res.Data) == 0:
		rows = append(rows, settingsRow(ctx, icon, "No other repositories",
			"Add one from the .flatpakrepo file or link a developer publishes, and its apps show up in search.", nil))
	}
	for _, r := range res.Data {
		r := r
		sub := []string{r.Name, r.URL, scopeWords(r.Scope)}
		right := ui.Div().Row().Align(ui.Center).Gap(space2).
			Child(ui.If(r.NoGPGVerify, ui.Div().Tooltip("Added without signature checks (not by uas): Flatpak "+
				"doesn't check what it downloads from it").Child(statusPill(ctx, false, "Unsigned")))).
			Child(ui.Button("Remove").Secondary().Small().OnClick(func() { a.repoRemoving.Set(&r) }))
		rows = append(rows, settingsRow(ctx, icon, r.Label(), strings.Join(sub, " · "), right))
	}
	return section(sectionHeader(ctx, "Flatpak repositories", "Besides Flathub. Their apps show up in search and "+
		"install like Flathub's; uas doesn't vet them.", add), settingsList(ctx, rows...))
}

// scopeWords says who a repository's apps install for.
func scopeWords(scope string) string {
	if scope == "user" {
		return "for you"
	}
	return "for everyone"
}

// repoAddDialog asks for a repository's .flatpakrepo, reads it, and shows what it is before adding it.
func (a *App) repoAddDialog(ctx *ui.Context) ui.Element {
	st := a.repoAdd.Get()
	if st == nil {
		return ui.Div().Display(false)
	}
	return ui.Component(func(ctx *ui.Context) ui.Element { return a.repoAddBox(ctx, st) }).Key("repo-add")
}

func (a *App) repoAddBox(ctx *ui.Context, st *repoAdding) ui.Element {
	t := ctx.Theme()
	text := ui.Local(ctx, "text", st.text)
	closeIt := func() { a.repoAdd.Set(nil) }
	read := func(src string) {
		if strings.TrimSpace(src) == "" {
			return
		}
		a.repoAdd.Set(&repoAdding{text: src, reading: true})
		go func() {
			plan, err := a.s.ReadRepository(context.Background(), src)
			ctx.Post(func() {
				if a.repoAdd.Peek() == nil {
					return // closed meanwhile
				}
				if err != nil {
					a.repoAdd.Set(&repoAdding{text: src, err: errText(err)})
					return
				}
				a.repoAdd.Set(&repoAdding{text: src, plan: &plan})
			})
		}()
	}
	if p := st.plan; p != nil {
		if p.Existing != "" {
			return ui.AlertDialog("Already added", fmt.Sprintf("This system has %s (%s) already, as %q.",
				p.Label(), p.File.URL, p.Existing)).Confirm("OK", closeIt)
		}
		body := ui.Div().Column().Gap(space3).Child(repoFacts(ctx, *p))
		if p.ForApp != "" {
			body = body.Child(muted(ctx, "The file is for "+p.ForApp+"; this adds the repository it comes from. "+
				"To install the app too, use Install from file on the Installed page."))
		}
		return ui.AlertDialog("Add "+p.Label()+"?", "uas didn't vet this repository. Flatpak checks everything "+
			"from it against the signing key in its file. Add it only if you trust who runs it.").
			Intent(ui.AlertDialogWarning).Body(body).
			Confirm("Add repository", func() {
				closeIt()
				plan := *p
				a.startJobWith(ctx, "repo:"+plan.Name, "Adding "+plan.Label(), false,
					plan.Label()+" added. Its apps show up in search.",
					func(c context.Context, prog func(backend.Progress), _ *jobResult) error {
						err := a.s.AddRepository(c, plan, prog)
						ctx.Post(func() { a.reloadCatalog(ctx) })
						return err
					})
			}).
			Cancel("", closeIt)
	}
	body := ui.Div().Column().Gap(space3).
		Child(ui.Div().Row().Align(ui.End).Gap(space2).
			Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).
				Child(ui.TextInput(text).Label("Link or file").Placeholder("https://example.org/app.flatpakrepo").
					Icon(icons.Link).OnSubmit(func(v string) { read(v) }))).
			Child(ui.Button("Choose file…").Icon(icons.FolderOpen).Secondary().OnClick(func() {
				ctx.Window().OpenFiles(dialog.FileOptions{Title: "Choose a .flatpakrepo file",
					Filters: []dialog.Filter{{Name: "Flatpak repositories", Patterns: []string{"*.flatpakrepo",
						"*.flatpakref"}}, {Name: "All files", Patterns: []string{"*"}}}},
					func(r dialog.FileResult) {
						if r.Err == nil && !r.Canceled && len(r.Paths) > 0 {
							read(r.Paths[0])
						}
					})
			}))).
		Child(ui.If(st.err != "", caption(ctx, st.err).TextColor(t.Danger)))
	return ui.AlertDialog("Add a Flatpak repository",
		"Paste the link to the repository's .flatpakrepo file, or choose the file. It holds the key Flatpak "+
			"checks the repository's apps with; a plain repository address isn't enough.").
		Icon(icons.Server).Body(body).
		Confirm("Next", func() { read(text.Peek()) }).ConfirmLoading(st.reading).
		Cancel("", closeIt)
}

// repoFacts lists a repository's name, address and where it goes, as label and value rows.
func repoFacts(ctx *ui.Context, p session.RepoPlan) ui.Element {
	rows := [][2]string{
		{"Repository", p.Label()},
		{"Address", p.File.URL},
		{"Name", map[bool]string{true: "", false: p.Name}[p.Label() == p.Name]},
		{"Installs", scopeWords(p.Scope)},
		{"About", p.File.Comment},
		{"Homepage", p.File.Homepage},
	}
	return factRows(ctx, rows)
}

// factRows lays out label and value rows, leaving out empty values.
func factRows(ctx *ui.Context, rows [][2]string) ui.Element {
	grid := ui.Div().Column().Gap(space1)
	for _, r := range rows {
		if r[1] == "" {
			continue
		}
		grid = grid.Child(ui.Div().Row().Gap(space3).Align(ui.Start).
			Child(ui.Div().Width(ui.Px(84)).Shrink(0).Child(caption(ctx, r[0]))).
			Child(ui.Div().Grow(1).Basis(ui.Px(0)).MinWidth(ui.Px(0)).Child(ui.Text(r[1]).FontSize(13).Medium())))
	}
	return grid
}

// repoRemoveDialog asks before removing a repository, and says what is still installed from it when that
// stops it.
func (a *App) repoRemoveDialog(ctx *ui.Context) ui.Element {
	r := a.repoRemoving.Get()
	if r == nil {
		return ui.Div().Display(false)
	}
	return ui.Component(func(ctx *ui.Context) ui.Element { return a.repoRemoveBox(ctx, *r) }).
		Key("repo-remove:" + r.Scope + "/" + r.Name)
}

func (a *App) repoRemoveBox(ctx *ui.Context, r flatpak.Remote) ui.Element {
	closeIt := func() { a.repoRemoving.Set(nil) }
	use := ui.Query(ctx, "repo-in-use:"+r.Scope+"/"+r.Name, func(c context.Context) ([]flatpak.InstalledRef, error) {
		return a.s.RepoInUse(c, r.Name, r.Scope)
	})
	if len(use.Data) > 0 {
		var names []string
		for _, in := range use.Data {
			n := in.Name
			if n == "" || n == "-" {
				n = in.Ref
			}
			names = append(names, n)
		}
		return ui.AlertDialog("Remove "+r.Label()+"?", "Not yet: "+strings.Join(names, ", ")+
			map[bool]string{true: " is", false: " are"}[len(names) == 1]+" installed from it, and would be "+
			"left without updates. Remove "+map[bool]string{true: "it", false: "them"}[len(names) == 1]+
			" first, then the repository.").
			Intent(ui.AlertDialogWarning).Confirm("OK", closeIt)
	}
	msg := "Its apps no longer show up in uas. Nothing is installed from it."
	if use.Err != nil {
		msg = "uas couldn't check what is installed from it (" + errText(use.Err) + "); Flatpak refuses if anything is."
	}
	return ui.AlertDialog("Remove "+r.Label()+"?", msg+" "+r.URL).Intent(ui.AlertDialogDestructive).
		Confirm("Remove", func() {
			closeIt()
			a.startJobWith(ctx, "repo:"+r.Name, "Removing "+r.Label(), false, r.Label()+" removed",
				func(c context.Context, _ func(backend.Progress), _ *jobResult) error {
					err := a.s.RemoveRepository(c, r.Name, r.Scope)
					ctx.Post(func() { a.reloadCatalog(ctx) })
					return err
				})
		}).
		ConfirmLoading(use.Loading).
		Cancel("", closeIt)
}

// installFileButton picks a downloaded file to install: an AppImage, a Flatpak bundle, a .flatpakref or a
// .flatpakrepo. An AppImage is added at once, as before; the Flatpak files show what they do first.
func (a *App) installFileButton(ctx *ui.Context, small bool) ui.Element {
	_, busy := a.running("add-appimage")
	_, reading := a.running("read-file")
	b := ui.Button("Install from file").Icon(icons.FilePlus).Secondary().Loading(busy || reading).
		Tooltip("Install an AppImage, a Flatpak bundle (.flatpak), or an app or repository from a .flatpakref or " +
			".flatpakrepo file you downloaded").
		OnClick(func() {
			ctx.Window().OpenFiles(dialog.FileOptions{Title: "Install from a file",
				Filters: []dialog.Filter{
					{Name: "Apps and Flatpak files", Patterns: []string{"*.AppImage", "*.appimage", "*.flatpak",
						"*.flatpakref", "*.flatpakrepo"}},
					{Name: "AppImages", Patterns: []string{"*.AppImage", "*.appimage"}},
					{Name: "Flatpak files", Patterns: []string{"*.flatpak", "*.flatpakref", "*.flatpakrepo"}},
					{Name: "All files", Patterns: []string{"*"}}}},
				func(r dialog.FileResult) {
					if r.Err != nil {
						ctx.Toast(ui.ToastError, errText(r.Err)).Title("Could not open the file picker")
						return
					}
					if r.Canceled || len(r.Paths) == 0 {
						return
					}
					a.readFile(ctx, r.Paths[0])
				})
		})
	if small {
		b = b.Small()
	}
	return b
}

// readFile reads a file to install and shows what installing it does; an AppImage is added at once.
func (a *App) readFile(ctx *ui.Context, path string) {
	a.setJob("read-file", job{title: "Reading " + filepath.Base(path)})
	go func() {
		plan, err := a.s.PlanFile(context.Background(), path)
		ctx.Post(func() {
			a.setJob("read-file", job{done: true})
			switch {
			case err != nil:
				ctx.Toast(ui.ToastError, errText(err)).Title("Can't install " + filepath.Base(path))
			case plan.Kind == session.FileAppImage:
				a.addAppImage(ctx, path)
			default:
				a.filePlan.Set(&plan)
			}
		})
	}()
}

// fileDialog shows what installing a Flatpak file does, and does it once the user agrees.
func (a *App) fileDialog(ctx *ui.Context) ui.Element {
	p := a.filePlan.Get()
	if p == nil {
		return ui.Div().Display(false)
	}
	closeIt := func() { a.filePlan.Set(nil) }
	switch {
	case p.Kind == session.FileRepo && p.Repo.Existing != "":
		return ui.AlertDialog("Already added", p.Notes[0]).Confirm("OK", closeIt)
	case p.Installed:
		return ui.AlertDialog(p.Name+" is already installed", "Its updates come through the Updates page.").
			Confirm("OK", closeIt)
	}
	t := ctx.Theme()
	var facts [][2]string
	if p.AppID != "" {
		facts = append(facts, [2]string{"App", p.Name + " (" + p.AppID + ")"})
	}
	if p.Kind == session.FileBundle {
		facts = append(facts, [2]string{"File", filepath.Base(p.Source)})
	}
	if r := p.Repo; r != nil {
		facts = append(facts, [2]string{"Repository", r.Label()}, [2]string{"Address", r.File.URL})
		if r.Existing == "" && r.Label() != r.Name {
			facts = append(facts, [2]string{"Name", r.Name})
		}
	}
	body := ui.Div().Column().Gap(space4).Child(factRows(ctx, facts))
	notes := ui.Div().Column().Gap(space1)
	for _, n := range p.Notes {
		notes = notes.Child(infoRow(ctx, icons.Info, t.TextSubtle, n))
	}
	body = body.Child(notes)
	confirmLabel, message := "Install", "Install it only if you trust where the file came from."
	switch {
	case p.Kind == session.FileRepo:
		confirmLabel, message = "Add repository", "uas didn't vet this repository. Add it only if you trust who runs it."
	case p.Repo != nil && p.Repo.Existing == "":
		confirmLabel, message = "Add and install", "This adds a repository uas didn't vet. Go on only if you "+
			"trust who runs it."
	}
	plan := *p
	return ui.AlertDialog(plan.Title()+"?", message).Intent(ui.AlertDialogWarning).Icon(icons.FilePlus).
		Body(body).
		Confirm(confirmLabel, func() {
			closeIt()
			done := plan.Name + " is installed"
			if plan.Kind == session.FileRepo {
				done = plan.Repo.Label() + " added. Its apps show up in search."
			}
			a.startJobWith(ctx, "file:"+plan.Source, plan.Title(), false, done,
				func(c context.Context, prog func(backend.Progress), _ *jobResult) error {
					_, err := a.s.InstallFile(c, plan, prog)
					ctx.Post(func() { a.reloadCatalog(ctx) })
					return err
				})
		}).
		Cancel("", closeIt)
}
