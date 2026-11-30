package gui

import (
	"context"
	"image"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tyler-builds/jamb/access"
	"github.com/tyler-builds/jamb/ui"
	"github.com/tyler-builds/jamb/ui/uitest"

	archives "github.com/tyler-builds/uas/internal/appearance"
	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/appearance"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/backend/github"
	"github.com/tyler-builds/uas/internal/client/fromurl"
	"github.com/tyler-builds/uas/internal/client/platform"
	"github.com/tyler-builds/uas/internal/client/session"
	"github.com/tyler-builds/uas/internal/client/settings"
	"github.com/tyler-builds/uas/internal/client/shellext"
	"github.com/tyler-builds/uas/internal/client/state"
	"github.com/tyler-builds/uas/internal/client/sysapps"
	"github.com/tyler-builds/uas/internal/client/telemetry"
	"github.com/tyler-builds/uas/internal/client/ujust"
)

// TestShots renders full pages to PNGs for design review. It needs UAS_SHOTS (an output directory) and a real
// catalog in UAS_CATALOG, and loads icons from the network; the pages of apps from a link read them from
// GitHub. UAS_SHOTS_ONLY, if set, renders only the shots it names (comma-separated).
func TestShots(t *testing.T) {
	out, path := os.Getenv("UAS_SHOTS"), os.Getenv("UAS_CATALOG")
	if out == "" || path == "" {
		t.Skip("set UAS_SHOTS and UAS_CATALOG")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	useBundledFont(t)
	spotlightDay = func() int { return 0 } // the most popular app, so the shots don't change by the day
	// The update GNOME Shell has downloaded for Dash to Dock.
	updatesDir := t.TempDir()
	writeUpdate(t, updatesDir, "dash-to-dock@micxgx.gmail.com", "111")
	light, dark := Themes()
	fp := &fakeBackend{src: catalog.SourceFlathub, installed: []backend.InstalledApp{
		{Source: catalog.SourceFlathub, Ref: "app/org.mozilla.firefox/x86_64/stable", AppID: "org.mozilla.firefox", Name: "Firefox", Version: "159.0.1", Scope: "system"},
		{Source: catalog.SourceFlathub, Ref: "app/org.gimp.GIMP/x86_64/stable", AppID: "org.gimp.GIMP", Name: "GIMP", Version: "3.2.4", Scope: "user"},
	}, available: []backend.AvailableUpdate{{Ref: "app/org.gimp.GIMP/x86_64/stable", Scope: "user", Version: "3.2.8"},
		// A rebuild of the installed version.
		{Ref: "app/org.mozilla.firefox/x86_64/stable", Scope: "system", Version: "159.0.1"}}}
	hb := &fakeBackend{src: catalog.SourceHomebrew, installed: []backend.InstalledApp{
		{Source: catalog.SourceHomebrew, Ref: "htop", AppID: "htop", Name: "htop", Version: "3.5.3", Scope: "user"}}}
	// The real GitHub backend, with nothing installed, so install notes name the file and its size.
	ghDir := t.TempDir()
	gh := &github.Backend{State: state.Store{Path: filepath.Join(ghDir, "state.json")},
		Dirs: github.Dirs{AppImages: ghDir, Icons: ghDir, Applications: ghDir}}
	// An AppImage added from a file, which the catalog has from Flathub.
	files := &fakeBackend{src: catalog.SourceAppImage, installed: []backend.InstalledApp{
		{Source: catalog.SourceAppImage, Ref: "curseforge", AppID: "curseforge", Name: "CurseForge",
			Version: "1.325.0", Scope: "user", Origin: "curseforge.overwolf.com"}}}
	// Apps from a link are read from GitHub once for both themes.
	links := &fromurl.Resolver{Arch: "x86_64", CacheDir: filepath.Join(os.TempDir(), "uas-shot-live")}
	shots := []struct {
		name     string
		setup    func(a *App)
		h        float32
		selected string
		w        float32 // 0: 1440
	}{
		{"home", func(a *App) {}, 1038, "", 0},
		{"detail-github", func(a *App) {}, 1400, "github:adileo/squirreldisk", 0},
		{"detail-darktable", func(a *App) {}, 940, "org.darktable.Darktable", 0},
		{"detail-vscode", func(a *App) {}, 1100, "com.visualstudio.code", 0},
		// An installed Flatpak app, with its permissions.
		{"detail-installed", func(a *App) {}, 1600, "org.gimp.GIMP", 0},
		// Narrow enough that the side panel goes under the main column.
		{"detail-narrow", func(a *App) {}, 1900, "org.darktable.Darktable", 1100},
		{"search", func(a *App) { a.query.Set("editor"); a.search.Set("editor"); a.goTo(view{page: pageSearch}) }, 1100, "", 0},
		{"sources", func(a *App) { a.goTo(view{page: pageSources}) }, 1300, "", 0},
		// At the default window width, a row with several sources, a verified mark and a long developer name.
		{"search-narrow", func(a *App) { a.query.Set("discord"); a.search.Set("discord"); a.goTo(view{page: pageSearch}) },
			800, "", 1180},
		{"installed", func(a *App) { a.goTo(view{page: pageInstalled}) }, 640, "", 0},
		{"restore", func(a *App) { a.goTo(view{page: pageInstalled}); a.restore.Set(shotRestorePlan()) }, 760, "", 0},
		{"updates", func(a *App) { a.goTo(view{page: pageUpdates}) }, 760, "", 0},
		{"settings", func(a *App) { useRepos(t, a, true, true); a.goTo(view{page: pageSettings}) }, 1300, "", 0},
		// Flatpak repositories besides Flathub: adding one (the link, then what it is), and removing one that
		// an app is installed from.
		{"repo-add-link", func(a *App) {
			useRepos(t, a, false, false)
			a.goTo(view{page: pageSettings})
			a.repoAdd.Set(&repoAdding{text: "https://flatpak.ladybird.org/ladybird.flatpakrepo"})
		}, 900, "", 0},
		// A repository's own address, which isn't enough: what uas needs instead.
		{"repo-add-error", func(a *App) {
			useRepos(t, a, false, false)
			a.goTo(view{page: pageSettings})
			src := "https://flatpak.ladybird.org/repo/"
			_, err := a.s.ReadRepository(context.Background(), src)
			if err == nil {
				t.Fatal("a repository's address was read as a .flatpakrepo")
			}
			a.repoAdd.Set(&repoAdding{text: src, err: errText(err)})
		}, 900, "", 0},
		{"repo-add", func(a *App) {
			useRepos(t, a, false, false)
			a.goTo(view{page: pageSettings})
			plan, err := a.s.ReadRepository(context.Background(), ladybirdFile(t, false))
			if err != nil {
				t.Fatal(err)
			}
			a.repoAdd.Set(&repoAdding{plan: &plan})
		}, 900, "", 0},
		{"repo-remove-in-use", func(a *App) {
			useRepos(t, a, true, true)
			a.goTo(view{page: pageSettings})
			a.repoRemoving.Set(&flatpak.Remote{Name: "ladybird", Title: "Ladybird",
				URL: "https://flatpak.ladybird.org/repo/", Scope: "user"})
		}, 900, "", 0},
		// An app only a repository the user added has: in search, its page, and installed; and an app the
		// catalog has that a repository has too, with both in the source picker.
		{"search-repo", func(a *App) {
			useRepos(t, a, true, false)
			a.query.Set("ladybird")
			a.search.Set("ladybird")
			a.goTo(view{page: pageSearch})
		}, 520, "", 0},
		{"detail-repo", func(a *App) { useRepos(t, a, true, false) }, 1000, "flatpak-repo:org.ladybird.Ladybird", 0},
		{"detail-repo-installed", func(a *App) { useRepos(t, a, true, true) }, 1000,
			"flatpak-repo:org.ladybird.Ladybird", 0},
		{"detail-repo-both", func(a *App) { useRepos(t, a, true, false) }, 940, "org.darktable.Darktable", 0},
		{"installed-repo", func(a *App) { useRepos(t, a, true, true); a.goTo(view{page: pageInstalled}) }, 640, "", 0},
		// Installing from a file: the empty search page's way in, a .flatpakref, and a bundle.
		{"search-empty", func(a *App) { a.goTo(view{page: pageSearch}) }, 600, "", 0},
		{"install-file-ref", func(a *App) {
			useRepos(t, a, false, false)
			a.goTo(view{page: pageInstalled})
			a.filePlan.Set(mustPlanFile(t, a, ladybirdFile(t, true)))
		}, 760, "", 0},
		{"install-file-bundle", func(a *App) {
			useRepos(t, a, false, false)
			a.goTo(view{page: pageInstalled})
			a.filePlan.Set(mustPlanFile(t, a, bundleFile(t)))
		}, 760, "", 0},
		// Migrate, after its scan.
		{"migrate", func(a *App) { a.goTo(view{page: pageSettings}); a.migrate.Set(newMigratePlan(shotMigrations(), nil)) },
			900, "", 0},
		// The system's own ujust commands, when this machine has them.
		{"tools", func(a *App) { a.goTo(view{page: pageTools}) }, 1100, "", 0},
		// An app that came with the system image.
		{"detail-system", func(a *App) {}, 900, "com.valvesoftware.Steam", 0},
		// An app installed as an AppImage the user added, which none of its sources describes.
		{"detail-added", func(a *App) {}, 900, "com.overwolf.curseforge", 0},
		// The notes of an update, opened from the app page.
		{"whats-new", func(a *App) { a.whatsNew.Set(shotWhatsNew(a, "org.gimp.GIMP")) }, 900, "org.gimp.GIMP", 0},
		// GNOME Shell extensions: the ones on the system, the catalog's, a search, and one's page.
		{"extensions", func(a *App) { a.goTo(view{page: pageExtensions}) }, 700, "", 0},
		{"extensions-browse", func(a *App) { a.goTo(view{page: pageExtensions}); a.extTab.Set(extBrowse) }, 900, "", 0},
		{"extensions-search", func(a *App) {
			a.goTo(view{page: pageExtensions})
			a.extTab.Set(extBrowse)
			a.listFilter.Set("clipboard")
		}, 900, "", 0},
		{"detail-extension", func(a *App) {
			a.goTo(view{page: pageExtensions})
			a.openExtension(catalog.ExtensionAppID("blur-my-shell@aunetx"))
		}, 1000, "", 0},
		// An app search that extensions match too.
		{"search-extensions", func(a *App) { a.query.Set("blur"); a.search.Set("blur"); a.goTo(view{page: pageSearch}) },
			700, "", 0},
		{"detail-extension-new", func(a *App) {
			a.goTo(view{page: pageExtensions})
			a.openExtension(catalog.ExtensionAppID("Vitals@CoreCoding.com"))
		}, 1000, "", 0},
		// Install from URL: an app the catalog doesn't have, read from its GitHub repo, and a link in search.
		{"detail-link", func(a *App) {
			// Read before the shot: the first read looks inside the AppImage, which takes a few seconds.
			if _, err := links.Listing(context.Background(), fromurl.Link{Source: catalog.SourceGitHub,
				Repo: "nikkNizz/Drawish"}, true); err != nil {
				t.Error(err)
			}
		}, 940, "github:nikkNizz/Drawish", 0},
		{"search-link", func(a *App) {
			q := "https://github.com/nikkNizz/Drawish"
			a.query.Set(q)
			a.search.Set(q)
			a.goTo(view{page: pageSearch})
		}, 520, "", 0},
		// Fonts and themes, with nothing installed. A catalog from before them shows why there are none.
		{"appearance-fonts", func(a *App) { a.goTo(view{page: pageAppearance}) }, 1000, "", 0},
		{"appearance-icons", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookIcons) }, 1000, "", 0},
		{"appearance-cursors", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookCursors) }, 1000,
			"", 0},
		// The icon themes' grid, which scrolls under its header, in a narrow window and in one past its widest.
		{"appearance-icons-narrow", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookIcons) }, 800,
			"", 900},
		{"appearance-icons-wide", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookIcons) }, 900,
			"", 1800},
		// GTK themes: the catalog's, one's page, and one uas installed and uses, with its GTK 4 files.
		{"appearance-gtk", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookGTK) }, 1000, "", 0},
		{"look-gtk", func(a *App) {
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookGTK)
			a.openLook(catalog.AppearanceAppID(catalog.SourcePling, "1357889")) // Orchis
		}, 1200, "", 0},
		{"appearance-installed-gtk", func(a *App) {
			shotPresets(t, a)
			shotGTK(t, a)
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookInstalled)
		}, 1500, "", 0},
		{"look-icons", func(a *App) {
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookIcons)
			a.openLook(catalog.AppearanceAppID(catalog.SourcePling, "1166289")) // Papirus
		}, 1200, "", 0},
		// Presets: none yet; a few, one in use (the tab opens on them once there are any); what an apply did;
		// Save current look; a preset's page; the apply dialog when it downloads first; and Delete.
		{"appearance-presets-empty", func(a *App) { a.goTo(view{page: pageAppearance}); a.lookTab.Set(lookPresets) },
			700, "", 0},
		{"appearance-presets", func(a *App) { shotPresets(t, a); a.goTo(view{page: pageAppearance}) }, 900, "", 0},
		{"appearance-presets-applied", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.presetApplied.Set(&presetApplied{name: "Evening", skipped: []string{"Cursor"}})
		}, 900, "", 0},
		{"preset-save", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.openSave()
			a.presetName.Set("Late night")
		}, 900, "", 0},
		{"preset-page", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.openPreset("Papirus night")
		}, 1000, "", 0},
		// Wallpapers: the system's, to choose from for a preset; and the wallpaper uas set, as one row of
		// "Changed by uas".
		{"preset-wallpapers", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.openPreset("Papirus night")
			a.wallChooser.Set(&wallSlot{preset: "Papirus night"})
		}, 900, "", 0},
		{"appearance-installed-wallpaper", func(a *App) {
			shotPresets(t, a)
			if err := a.s.Looks.UseWallpaper(context.Background(), appearance.Wallpaper{
				Light: "/usr/share/backgrounds/gnome/fold-l.jxl", Dark: "/usr/share/backgrounds/gnome/fold-d.jxl",
				Fit: appearance.FitZoom}); err != nil {
				t.Error(err)
			}
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookInstalled)
		}, 700, "", 0},
		{"preset-apply", func(a *App) {
			p := shotPresets(t, a)["Papirus night"]
			a.goTo(view{page: pageAppearance})
			plan, err := a.s.PlanPreset(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			a.presetApplying.Set(&presetApply{p: p, plan: plan})
		}, 900, "", 0},
		{"preset-delete", func(a *App) {
			p := shotPresets(t, a)["Day"]
			a.goTo(view{page: pageAppearance})
			a.presetDeleting.Set(&p)
		}, 900, "", 0},
		{"look-font", func(a *App) {
			a.goTo(view{page: pageAppearance})
			a.openLook(catalog.AppearanceAppID(catalog.SourceGoogleFonts, "inter"))
		}, 1000, "", 0},
		// GNOME Shell themes: the ones on the system with User Themes on, and off; the question before turning
		// it on; and an installed GTK theme's page with its Shell theme.
		{"appearance-shell", func(a *App) {
			shotShellThemes(t, a, true)
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookShell)
		}, 800, "", 0},
		{"appearance-shell-off", func(a *App) {
			shotShellThemes(t, a, false)
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookShell)
		}, 800, "", 0},
		{"user-themes-dialog", func(a *App) {
			shotShellThemes(t, a, false)
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookShell)
			name := "Nordic"
			a.userThemesAsk.Set(&name)
		}, 800, "", 0},
		{"look-gtk-installed", func(a *App) {
			shotPresets(t, a)
			shotShellThemes(t, a, true)
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookGTK)
			a.openLook(catalog.AppearanceAppID(catalog.SourcePling, "1357889")) // Orchis
		}, 1200, "", 0},
		// Add to preset: the menu on a font's page, and what picking a preset says.
		{"add-to-preset-menu", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.openLook(catalog.AppearanceAppID(catalog.SourceGoogleFonts, "inter"))
		}, 1000, "", 0},
		{"added-to-preset", func(a *App) {
			shotPresets(t, a)
			a.goTo(view{page: pageAppearance})
			a.openLook(catalog.AppearanceAppID(catalog.SourceGoogleFonts, "inter"))
		}, 1000, "", 0},
		// Evening was applied, then the accent changed: its card says Changed, with Update.
		{"appearance-presets-changed", func(a *App) {
			ev := shotPresets(t, a)["Evening"]
			if err := a.s.Looks.RememberPreset(context.Background(), a.s.Presets, ev); err != nil {
				t.Fatal(err)
			}
			gs := a.s.Looks.Runner.(*fakeGNOME)
			gs.mu.Lock()
			gs.values[appearance.KeyAccentColor] = "orange"
			gs.mu.Unlock()
			a.goTo(view{page: pageAppearance})
			a.lookTab.Set(lookPresets)
		}, 900, "", 0},
	}
	// What is done on screen before a shot is taken: opening a menu, picking from it.
	acts := map[string]func(u *uitest.UI){
		"detail-repo-both":   func(u *uitest.UI) { u.ByRole(access.RoleComboBox, "Install from").Click() },
		"add-to-preset-menu": func(u *uitest.UI) { u.ByRole(access.RoleButton, "Add to preset").Click() },
		"added-to-preset": func(u *uitest.UI) {
			u.ByRole(access.RoleButton, "Add to preset").Click()
			u.Settle()
			u.ByRole(access.RoleMenuItemCheck, "Evening").Click()
		},
	}
	only := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("UAS_SHOTS_ONLY"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			only[n] = true
		}
	}
	for _, theme := range []struct {
		name string
		t    *ui.Theme
	}{{"dark", dark}, {"light", light}} {
		for _, sh := range shots {
			if len(only) > 0 && !only[sh.name] {
				continue
			}
			s := &session.Session{Links: links, Settings: settings.Default(), Telemetry: telemetry.Nop{}, CatalogPath: path,
				Looks: shotLooks(t), Presets: appearance.NewPresets(t.TempDir(), t.TempDir()),
				Platform: platform.Info{PrettyName: "Bazzite", Arch: "x86_64", Atomic: true, LibFUSE2: true}, Tools: ujust.Detect(),
				SysApps: map[string]sysapps.App{"com.valvesoftware.Steam": {ID: "com.valvesoftware.Steam", Name: "Steam",
					Version: "1.0.0.87", Desktop: "/usr/share/applications/steam.desktop"}},
				Extensions: &shellext.Manager{Bus: shotShell(), UpdatesDir: updatesDir},
				Backends: map[catalog.SourceID]backend.Backend{catalog.SourceFlathub: fp,
					catalog.SourceHomebrew: hb, catalog.SourceGitHub: gh, catalog.SourceAppImage: files}}
			s.Looks.Shell = s.Extensions
			a := New(s)
			a.icons.dir = filepath.Join(os.TempDir(), "uas-shot-images")
			a.startup.Do(func() {})
			sh.setup(a)
			if sh.selected != "" {
				a.openApp(sh.selected)
			}
			w := sh.w
			if w == 0 {
				w = 1440
			}
			// The window's buttons as GNOME draws them, which is where uas runs.
			u := uitest.New(t, a.Root, uitest.Size(w, sh.h), uitest.Theme(theme.t),
				uitest.Settings(ui.SystemSettings{RoundCaptionButtons: true}))
			for i := 0; i < 40; i++ {
				u.Advance(100 * time.Millisecond)
				time.Sleep(60 * time.Millisecond)
			}
			u.Settle()
			if act, ok := acts[sh.name]; ok {
				act(u)
				for i := 0; i < 6; i++ {
					u.Advance(100 * time.Millisecond)
					time.Sleep(60 * time.Millisecond)
				}
				u.Settle()
			}
			f, err := os.Create(filepath.Join(out, theme.name+"-"+sh.name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			png.Encode(f, roundCorners(u.Screenshot(), windowRadius))
			f.Close()
			u.Close()
		}
	}
}

// windowRadius is the radius of the window's corners, as jamb rounds a frameless window with app.CornersRound
// (its Linux platform draws them; uitest renders only the content).
const windowRadius = 12

// roundCorners clears the corners of img outside a circle of radius r, antialiased, so a shot shows the
// window's rounded corners.
func roundCorners(img image.Image, r float64) *image.NRGBA {
	b := img.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	w, h := out.Bounds().Dx(), out.Bounds().Dy()
	const n = 4 // samples per axis per pixel
	for y := 0; y < int(math.Ceil(r)); y++ {
		for x := 0; x < int(math.Ceil(r)); x++ {
			in := 0
			for sy := 0; sy < n; sy++ {
				for sx := 0; sx < n; sx++ {
					dx, dy := r-(float64(x)+(float64(sx)+0.5)/n), r-(float64(y)+(float64(sy)+0.5)/n)
					if dx*dx+dy*dy <= r*r {
						in++
					}
				}
			}
			for _, p := range [][2]int{{x, y}, {w - 1 - x, y}, {x, h - 1 - y}, {w - 1 - x, h - 1 - y}} {
				c := out.NRGBAAt(p[0], p[1])
				c.A = uint8(int(c.A) * in / (n * n))
				out.SetNRGBA(p[0], p[1], c)
			}
		}
	}
	return out
}

// useBundledFont makes fontconfig answer "sans-serif" with the bundled Inter, so the shots show the font the
// app registers (uitest can't register fonts itself). It must run before the first text is laid out.
func useBundledFont(t *testing.T) {
	dir, err := filepath.Abs("fonts")
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(t.TempDir(), "fonts.conf")
	xml := `<?xml version="1.0"?><!DOCTYPE fontconfig SYSTEM "fonts.dtd"><fontconfig>
<include ignore_missing="yes">/etc/fonts/fonts.conf</include><dir>` + dir + `</dir>
<alias binding="strong"><family>sans-serif</family><prefer><family>Inter</family></prefer></alias>
</fontconfig>`
	if err := os.WriteFile(conf, []byte(xml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FONTCONFIG_FILE", conf)
}

// shotShell is a GNOME 51 with a few well-known extensions: two the user added and three that came with the
// system, one of each state.
func shotShell() *fakeShell {
	ext := func(uuid, name, desc string, system, on bool, more map[string]any) map[string]any {
		kind, state := 2.0, 6.0
		if system {
			kind = 1.0
		}
		if on {
			state = 1.0
		}
		e := map[string]any{"uuid": uuid, "name": name, "description": desc, "type": kind, "state": state,
			"enabled": on, "hasPrefs": true, "canChange": true}
		for k, v := range more {
			e[k] = v
		}
		return e
	}
	return &fakeShell{version: "51.1", answer: "successful", extensions: map[string]map[string]any{
		"dash-to-dock@micxgx.gmail.com": ext("dash-to-dock@micxgx.gmail.com", "Dash to Dock",
			"A dock for the Gnome Shell.", false, true, map[string]any{"version": 110.0, "hasUpdate": true}),
		"clipboard-indicator@tudmotu.com": ext("clipboard-indicator@tudmotu.com", "Clipboard Indicator",
			"The most popular clipboard manager for GNOME.", false, true,
			map[string]any{"version": 72.0, "state": 3.0, "error": "SyntaxError: unexpected token"}),
		"blur-my-shell@aunetx": ext("blur-my-shell@aunetx", "Blur my Shell",
			"Adds a blur look to different parts of the GNOME Shell.", true, true, map[string]any{"version": 76.0}),
		"caffeine@patapon.info": ext("caffeine@patapon.info", "Caffeine",
			"Disable the screensaver and auto suspend.", true, false, map[string]any{"version": 61.0}),
		"gsconnect@andyholmes.github.io": ext("gsconnect@andyholmes.github.io", "GSConnect",
			"KDE Connect for GNOME: share files, notifications and more with your phone.", true, true,
			map[string]any{"version": 73.0}),
	}}
}

// shotRestorePlan is a restore with one app of each kind.
func shotRestorePlan() *restorePlan {
	app := func(src catalog.SourceID, name string) session.ExportedApp {
		return session.ExportedApp{Source: src, Name: name}
	}
	return &restorePlan{ex: session.Export{System: "Bazzite", FlatpakOverrides: map[string]string{"org.gimp.GIMP": ""}},
		items: []session.RestoreItem{
			{App: app(catalog.SourceFlathub, "GIMP"), Action: session.RestoreInstalled},
			{App: app(catalog.SourceFlathub, "Krita"), Action: session.RestoreInstall,
				Listing: catalog.Listing{Source: catalog.SourceFlathub}},
			{App: app(catalog.SourceHomebrew, "htop"), Action: session.RestoreInstall,
				Listing: catalog.Listing{Source: catalog.SourceHomebrew}},
			{App: app(catalog.SourceFedora, "Okular"), Action: session.RestoreInstall,
				Listing: catalog.Listing{Source: catalog.SourceFlathub}, Note: "from Flathub instead of Fedora"},
			{App: app(catalog.SourceAppImage, "CurseForge"), Action: session.RestoreManual,
				Note: "added from a file; add the AppImage again"},
		},
		exts: []session.ExtensionRestore{
			{Ext: session.ExportedExtension{Name: "Vitals", Enabled: true}, Action: session.RestoreInstall},
			{Ext: session.ExportedExtension{Name: "Caffeine", Enabled: true, System: true}, Action: session.RestoreEnable},
			{Ext: session.ExportedExtension{Name: "Dash to Dock", Enabled: true}, Action: session.RestoreInstalled},
		}}
}

// shotWhatsNew is the "What's new" dialog of the fake GIMP update (3.2.4 to 3.2.8), as on the Updates page.
func shotWhatsNew(a *App, id string) *whatsNew {
	db, err := a.catalog(context.Background())
	if err != nil {
		return nil
	}
	app, err := db.Resolve(context.Background(), id)
	if err != nil {
		return nil
	}
	w := updateNotes(app, backend.InstalledApp{Source: catalog.SourceFlathub, Ref: "app/" + id + "/x86_64/stable",
		AppID: id, Version: "3.2.4"}, "3.2.8")
	if w != nil {
		w.update = func() {}
	}
	return w
}

// shotLooks installs fonts and themes into a temporary folder, with GNOME's settings faked.
func shotLooks(t *testing.T) *appearance.Installer {
	dir := t.TempDir()
	gs := newFakeGNOME()
	cache := filepath.Join(os.TempDir(), "uas-shot-fonts") // font previews, kept between runs
	return &appearance.Installer{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config"), Cache: cache,
		State:  state.Store{Path: filepath.Join(dir, "state.json")},
		Client: &http.Client{Timeout: time.Minute}, Runner: gs, Desktop: &appearance.GNOME{Runner: gs},
		PlingAPI: appearance.PlingAPI, Limits: archives.DefaultLimits}
}

// shotPresets saves four presets, with the system's icon themes (and the user's own, read only) to draw
// them with, and makes the fake desktop's look Evening's. One needs downloads: an icon theme, a cursor theme
// and a Nerd Font from the catalog. Their wallpapers are the system's (Fedora's, Bazzite's and GNOME's, as
// this system has them) and a picture of the user's, which is copied into the temporary store.
func shotPresets(t *testing.T, a *App) map[string]appearance.Preset {
	sys := []string{"/usr/share"}
	if home, err := os.UserHomeDir(); err == nil {
		sys = append(sys, filepath.Join(home, ".local", "share"))
	}
	a.s.Looks.SystemData = sys
	part := func(v string) appearance.Part { return appearance.Part{Value: v} }
	from := func(v, id string, variant bool) appearance.Part {
		p := appearance.Part{Value: v, From: &appearance.Origin{ID: id}}
		if variant {
			p.From.Variant = v
		}
		return p
	}
	wall := func(light, dark string) appearance.Part {
		return appearance.Part{Light: light, Dark: dark, Fit: appearance.FitZoom}
	}
	mine, err := a.s.Looks.AddWallpaper(shotPicture(t))
	if err != nil {
		t.Fatal(err)
	}
	presets := []appearance.Preset{
		{Name: "Day", Parts: map[string]appearance.Part{appearance.PartScheme: part(appearance.SchemeLight),
			appearance.PartAccent: part("blue"), appearance.PartIcons: part("Adwaita"),
			appearance.PartInterface: part("Adwaita Sans 11"), appearance.PartMonospace: part("Adwaita Mono 11"),
			appearance.PartWallpaper: wall("/usr/share/backgrounds/gnome/adwaita-l.jxl",
				"/usr/share/backgrounds/gnome/adwaita-d.jxl")}},
		{Name: "Evening", Parts: map[string]appearance.Part{appearance.PartScheme: part(appearance.SchemeDark),
			appearance.PartAccent: part("teal"), appearance.PartGTK: part("adw-gtk3-dark"),
			appearance.PartIcons:  part("kora"),
			appearance.PartCursor: part("Adwaita"), appearance.PartInterface: part("Inter 11"),
			appearance.PartMonospace: part("Fira Code 10"),
			appearance.PartWallpaper: wall("/usr/share/backgrounds/fedora-workstation/montclair_light.webp",
				"/usr/share/backgrounds/fedora-workstation/montclair_dark.webp")}},
		{Name: "Breeze", Parts: map[string]appearance.Part{appearance.PartAccent: part("orange"),
			appearance.PartIcons: part("breeze-dark"), appearance.PartInterface: part("Noto Sans 10"),
			appearance.PartWallpaper: wall(mine, "")}},
		{Name: "Papirus night", Parts: map[string]appearance.Part{appearance.PartScheme: part(appearance.SchemeDark),
			appearance.PartAccent:    part("purple"),
			appearance.PartGTK:       from("Orchis-Green-Dark", "pling:1357889", true),
			appearance.PartIcons:     from("Papirus-Dark", "pling:1166289", true),
			appearance.PartCursor:    from("Bibata-Modern-Ice", "pling:1197198", true),
			appearance.PartMonospace: from("JetBrainsMono Nerd Font 11", "nerd-fonts:JetBrainsMono", false),
			appearance.PartDocument:  part("Bookerly 12"),
			appearance.PartWallpaper: wall("/usr/share/backgrounds/gnome/blobs-l.svg",
				"/usr/share/backgrounds/gnome/blobs-d.svg")}},
	}
	out := map[string]appearance.Preset{}
	for _, p := range presets {
		saved, err := a.s.Presets.Save(p, false)
		if err != nil {
			t.Fatal(err)
		}
		out[p.Name] = saved
	}
	gs := a.s.Looks.Runner.(*fakeGNOME)
	gs.mu.Lock()
	for name, part := range out["Evening"].Parts {
		key, _ := appearance.PartKey(name)
		gs.values[key] = part.Value
	}
	ev := out["Evening"].Parts[appearance.PartWallpaper]
	gs.values["bg picture-uri"] = appearance.PathURI(ev.Light)
	gs.values["bg picture-uri-dark"] = appearance.PathURI(ev.Dark)
	gs.values["bg picture-options"] = ev.Fit
	gs.mu.Unlock()
	return out
}

// shotGTK installs Orchis from the catalog (from Pling) into the temporary folders, with a gtk.css of the
// user's in the temporary ~/.config/gtk-4.0, and uses its dark variant, as Install and use does.
func shotGTK(t *testing.T, a *App) {
	ctx := context.Background()
	db, err := a.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	app, err := db.App(ctx, catalog.AppearanceAppID(catalog.SourcePling, "1357889"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(a.s.Looks.GTK4Dir(), 0o755)
	os.WriteFile(filepath.Join(a.s.Looks.GTK4Dir(), "gtk.css"), []byte("/* mine */\n"), 0o644)
	if _, err := a.s.InstallLook(ctx, app.Listings[0], "Orchis-Green-Dark", appearance.KeyGTKTheme, nil); err != nil {
		t.Fatal(err)
	}
}

// shotShellThemes puts GNOME Shell themes on the temporary system (one of the user's in ~/.themes, two of the
// system's) and installs Orchis, whose GTK themes carry Shell themes, from the catalog; GNOME Shell has User
// Themes, which came with the system, on or off.
func shotShellThemes(t *testing.T, a *App, on bool) {
	dir := t.TempDir()
	a.s.Looks.Home = filepath.Join(dir, "home")
	sys := filepath.Join(dir, "share")
	a.s.Looks.SystemData = append(a.s.Looks.SystemData, sys)
	for _, d := range []string{filepath.Join(a.s.Looks.Home, ".themes", "Nordic"), filepath.Join(sys, "themes", "Yaru"),
		filepath.Join(sys, "themes", "WhiteSur-Dark")} {
		os.MkdirAll(filepath.Join(d, "gnome-shell"), 0o755)
		os.WriteFile(filepath.Join(d, "gnome-shell", "gnome-shell.css"), []byte("stage {}"), 0o644)
	}
	shotGTK(t, a)
	shell := a.s.Extensions.Bus.(*fakeShell)
	shell.mu.Lock()
	state := 1.0
	if !on {
		state = 2.0
	}
	shell.extensions[appearance.UserThemesUUID] = map[string]any{"uuid": appearance.UserThemesUUID,
		"name": "User Themes", "description": "Load shell themes from user directory.", "type": 1.0,
		"state": state, "enabled": on, "canChange": true, "version": 51.0}
	shell.mu.Unlock()
}

// shotPicture is a picture of the user's: a soft gradient, as a photo would be in a preset's preview.
func shotPicture(t *testing.T) string {
	const w, h = 1920, 1080
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			fx, fy := float64(x)/w, float64(y)/h
			img.Pix[y*img.Stride+x*4] = uint8(40 + 180*fx*(1-fy))
			img.Pix[y*img.Stride+x*4+1] = uint8(70 + 90*fy)
			img.Pix[y*img.Stride+x*4+2] = uint8(140 + 100*(1-fx))
			img.Pix[y*img.Stride+x*4+3] = 255
		}
	}
	path := filepath.Join(t.TempDir(), "Lake at dusk.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return path
}
