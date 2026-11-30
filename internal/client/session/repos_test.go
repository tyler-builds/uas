package session

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/platform"
	"github.com/tyler-builds/uas/internal/client/settings"
	"github.com/tyler-builds/uas/internal/client/telemetry"
)

// flatpakRunner answers flatpak commands from a table keyed by the joined arguments, and records them.
type flatpakRunner struct {
	mu      sync.Mutex
	calls   []string
	outputs map[string]string
	files   map[string]string // the files passed to remote-add, by remote name
}

func (f *flatpakRunner) Run(_ context.Context, _ string, args []string, _ func(string)) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.Join(args, " ")
	f.calls = append(f.calls, key)
	if args[0] == "remote-add" && len(args) > 3 && args[2] == "--from" {
		b, _ := os.ReadFile(args[len(args)-1])
		if f.files == nil {
			f.files = map[string]string{}
		}
		f.files[args[len(args)-2]] = string(b)
	}
	return f.outputs[key], nil
}

func (f *flatpakRunner) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

const repoAppStream = `<components version="0.8" origin="flatpak">
  <component type="desktop-application">
    <id>org.ladybird.Ladybird</id><name>Ladybird</name><summary>Truly independent web browser</summary>
    <releases><release version="2026.47.7" timestamp="1795305600"/></releases>
    <bundle type="flatpak">app/org.ladybird.Ladybird/x86_64/stable</bundle>
  </component>
  <component type="desktop-application">
    <id>org.example.Editor</id><name>Editor (nightly)</name><summary>Edits text</summary>
    <bundle type="flatpak">app/org.example.Editor/x86_64/stable</bundle>
  </component>
</components>`

var repoKey = append([]byte{0x98, 0x33, 0x04}, bytes.Repeat([]byte{7}, 60)...)

const remotesUser = "remotes --user --columns=name,title,url,options,comment,homepage"
const remotesSystem = "remotes --system --columns=name,title,url,options,comment,homepage"

// repoSession has a catalog with a Flathub app (org.example.Editor), a user Flatpak installation with the
// ladybird repository and its AppStream data and key, and Ladybird installed from it.
func repoSession(t *testing.T) (*Session, *flatpakRunner) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.db")
	apps := []catalog.App{
		{ID: "org.example.Editor", Kind: catalog.KindDesktopApp, Name: "Editor",
			Listings: []catalog.Listing{{Source: catalog.SourceFlathub, Ref: "app/org.example.Editor/x86_64/stable",
				AppStreamID: "org.example.Editor", Name: "Editor", Summary: "Edits text"}}},
	}
	if err := catalog.Write(ctx, path, apps, catalog.BuildInfo{BuiltAt: time.Now(), Apps: len(apps)}); err != nil {
		t.Fatal(err)
	}
	fpDir := filepath.Join(dir, "flatpak")
	active := filepath.Join(fpDir, "appstream", "ladybird", "x86_64", "active")
	os.MkdirAll(active, 0o755)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte(repoAppStream))
	w.Close()
	os.WriteFile(filepath.Join(active, "appstream.xml.gz"), gz.Bytes(), 0o644)
	os.MkdirAll(filepath.Join(fpDir, "repo"), 0o755)
	os.WriteFile(filepath.Join(fpDir, "repo", "ladybird.trustedkeys.gpg"), repoKey, 0o644)

	r := &flatpakRunner{outputs: map[string]string{
		remotesUser: "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n" +
			"ladybird\tLadybird\thttps://flatpak.ladybird.org/repo/\t\t-\t-\n",
		remotesSystem:                                 "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n",
		"remotes --user --columns=name":               "flathub\nladybird\n",
		"list --user --all --columns=ref,name,origin": "app/org.ladybird.Ladybird/x86_64/stable\tLadybird\tladybird\n",
		"list --app --columns=application,ref,name,version,origin,installation": "org.ladybird.Ladybird\t" +
			"org.ladybird.Ladybird/x86_64/stable\tLadybird\t2026.46.1\tladybird\tuser\n",
		"remote-ls --user --updates --app --columns=application,ref,version": "org.ladybird.Ladybird\t" +
			"app/org.ladybird.Ladybird/x86_64/stable\t2026.46.1\n",
	}}
	fp := &flatpak.Backend{Runner: r, Path: "flatpak", Scope: settings.ScopeUser, Arch: "x86_64", UserDir: fpDir,
		SystemDir: filepath.Join(dir, "system")}
	s := &Session{Settings: settings.Default(), Telemetry: telemetry.Nop{}, CatalogPath: path,
		Platform: platform.Info{Arch: "x86_64", Flatpak: "flatpak"},
		Backends: map[catalog.SourceID]backend.Backend{catalog.SourceFlathub: fp, catalog.SourceFlatpakRepo: fp}}
	return s, r
}

func TestSearchAndResolveRepoApps(t *testing.T) {
	s, _ := repoSession(t)
	ctx := context.Background()
	db, err := catalog.Open(s.CatalogPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	res, err := s.Search(ctx, db, "ladybird", catalog.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != "flatpak-repo:org.ladybird.Ladybird" ||
		!slices.Equal(res[0].Sources, []catalog.SourceID{catalog.SourceFlatpakRepo}) {
		t.Fatalf("search ladybird = %+v", res)
	}
	// The catalog's app gets the repository as another source, rather than a second result.
	res, err = s.Search(ctx, db, "editor", catalog.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != "org.example.Editor" ||
		!slices.Equal(res[0].Sources, []catalog.SourceID{catalog.SourceFlathub, catalog.SourceFlatpakRepo}) {
		t.Fatalf("search editor = %+v", res)
	}
	if res, _ := s.Search(ctx, db, "editor", catalog.SearchOptions{Source: catalog.SourceFlathub}); len(res) != 1 ||
		len(res[0].Sources) != 1 {
		t.Errorf("a Flathub-only search = %+v", res)
	}

	app, err := s.ResolveApp(ctx, db, "org.example.Editor")
	if err != nil {
		t.Fatal(err)
	}
	if len(app.Listings) != 2 || app.Listings[1].Remote == nil || app.Listings[1].Remote.Name != "ladybird" {
		t.Fatalf("listings = %+v", app.Listings)
	}
	// Flathub stays the recommendation; the repository is offered beside it.
	if c, err := s.Choose(app, ""); err != nil || c.Listing.Source != catalog.SourceFlathub {
		t.Errorf("choice = %+v, %v", c, err)
	}
	for _, id := range []string{"flatpak-repo:org.ladybird.Ladybird", "org.ladybird.Ladybird", "ladybird"} {
		app, err := s.ResolveApp(ctx, db, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if app.ID != "flatpak-repo:org.ladybird.Ladybird" || app.Listings[0].Version != "2026.47.7" {
			t.Errorf("%s = %+v", id, app)
		}
		c, err := s.Choose(app, "")
		if err != nil || c.Listing.Remote.Name != "ladybird" {
			t.Errorf("%s choice = %+v, %v", id, c, err)
		}
	}
	if _, err := s.ResolveApp(ctx, db, "flatpak-repo:org.example.Missing"); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("missing app err = %v", err)
	}
	// The installed copy is found from the app's page, and the Installed page finds the app.
	in, ok, err := s.InstalledCopy(ctx, mustResolve(t, s, db, "ladybird").Listings[0])
	if err != nil || !ok || in.Origin != "ladybird" {
		t.Errorf("installed copy = %+v, %v, %v", in, ok, err)
	}
	if app, err := s.AppFor(ctx, db, in); err != nil || app == nil || app.Name != "Ladybird" {
		t.Errorf("AppFor = %+v, %v", app, err)
	}
	ups, err := s.Updates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := ups[in.Key()]; !ok || v != "2026.47.7" {
		t.Errorf("updates = %v", ups)
	}
}

func mustResolve(t *testing.T, s *Session, db *catalog.DB, id string) *catalog.App {
	t.Helper()
	app, err := s.ResolveApp(context.Background(), db, id)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestRemoveRepositoryInUse(t *testing.T) {
	s, r := repoSession(t)
	ctx := context.Background()
	repos, err := s.Repositories(ctx)
	if err != nil || len(repos) != 1 || repos[0].Name != "ladybird" {
		t.Fatalf("repositories = %+v, %v", repos, err)
	}
	var inUse *RepoInUseError
	if err := s.RemoveRepository(ctx, "ladybird", "user"); !errors.As(err, &inUse) ||
		!strings.Contains(err.Error(), "Ladybird is installed from it") {
		t.Fatalf("err = %v", err)
	}
	if r.called("remote-delete") {
		t.Error("the repository was removed with Ladybird installed from it")
	}
	r.outputs["list --user --all --columns=ref,name,origin"] = ""
	if err := s.RemoveRepository(ctx, "ladybird", "user"); err != nil {
		t.Fatal(err)
	}
	if !r.called("remote-delete --user -- ladybird") {
		t.Errorf("calls = %q", r.calls)
	}
	if err := s.RemoveRepository(ctx, "flathub", "user"); err == nil {
		t.Error("Flathub was removed")
	}
}

func refText(url, name string) string {
	return "[Flatpak Ref]\nName=org.example.Tool\nBranch=stable\nTitle=Tool\nUrl=" + url +
		"\nSuggestRemoteName=" + name + "\nGPGKey=" + base64.StdEncoding.EncodeToString(repoKey) + "\n"
}

func TestPlanAndInstallRefFile(t *testing.T) {
	s, r := repoSession(t)
	ctx := context.Background()
	dir := t.TempDir()
	// A new repository, whose suggested name another repository has: it gets a number.
	path := filepath.Join(dir, "tool.flatpakref")
	os.WriteFile(path, []byte(refText("https://tools.example.org/repo/", "ladybird")), 0o644)
	p, err := s.PlanFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != FileRef || p.Repo == nil || p.Repo.Name != "ladybird-2" || p.Repo.Existing != "" ||
		p.Ref != "app/org.example.Tool/x86_64/stable" || p.Name != "Tool" || p.Installed {
		t.Fatalf("plan = %+v, repo %+v", p, p.Repo)
	}
	if !strings.Contains(p.Notes[0], "https://tools.example.org/repo/") || !strings.Contains(p.Notes[0], "ladybird-2") {
		t.Errorf("notes = %q", p.Notes)
	}
	if _, err := s.InstallFile(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	if !r.called("remote-add --user --from -- ladybird-2 ") ||
		!r.called("install --user --noninteractive -- ladybird-2 app/org.example.Tool/x86_64/stable") {
		t.Errorf("calls = %q", r.calls)
	}
	if f := r.files["ladybird-2"]; !strings.Contains(f, "Url=https://tools.example.org/repo/\n") ||
		strings.Contains(f, "SuggestRemoteName") {
		t.Errorf("repo file = %q", f)
	}

	// A repository this system has: no new one, and the app installed from it.
	path = filepath.Join(dir, "ladybird.flatpakref")
	os.WriteFile(path, []byte(strings.Replace(refText("https://flatpak.ladybird.org/repo", "lb"),
		"org.example.Tool", "org.ladybird.Ladybird", 1)), 0o644)
	p, err = s.PlanFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Repo.Existing != "ladybird" || !p.Installed {
		t.Errorf("plan = %+v, repo %+v", p, p.Repo)
	}

	// A .flatpakrepo of the same: nothing to add.
	path = filepath.Join(dir, "lb.flatpakrepo")
	os.WriteFile(path, []byte("[Flatpak Repo]\nUrl=https://flatpak.ladybird.org/repo/\nGPGKey="+
		base64.StdEncoding.EncodeToString(repoKey)+"\n"), 0o644)
	if p, err := s.PlanFile(ctx, path); err != nil || p.Kind != FileRepo || p.Repo.Existing != "ladybird" {
		t.Errorf("repo plan = %+v, %v", p, err)
	}
	if _, err := s.ReadRepository(ctx, path); err != nil {
		t.Error(err)
	}

	// Files uas doesn't take, and links to plain repositories.
	junk := filepath.Join(dir, "notes.txt")
	os.WriteFile(junk, []byte("hello"), 0o644)
	if _, err := s.PlanFile(ctx, junk); err == nil {
		t.Error("a text file was planned")
	}
	if _, err := s.PlanFile(ctx, "https://flatpak.example.org/app.flatpak"); err == nil {
		t.Error("a link to a bundle was planned")
	}
}

func TestExportAndRestoreRepoApp(t *testing.T) {
	s, r := repoSession(t)
	ctx := context.Background()
	ex, err := s.Export(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lb ExportedApp
	for _, a := range ex.Apps {
		if a.AppID == "org.ladybird.Ladybird" {
			lb = a
		}
	}
	if lb.Repo == nil || lb.Repo.URL != "https://flatpak.ladybird.org/repo/" ||
		lb.Repo.GPGKey != base64.StdEncoding.EncodeToString(repoKey) {
		t.Fatalf("exported = %+v", lb)
	}

	// On a system without the repository (or Ladybird), the restore adds it again.
	r.outputs[remotesUser] = "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n"
	r.outputs["list --app --columns=application,ref,name,version,origin,installation"] = ""
	s.forgetRepositories()
	plan, err := s.PlanRestore(ctx, Export{Version: 1, Apps: []ExportedApp{lb}})
	if err != nil {
		t.Fatal(err)
	}
	it := plan[0]
	if it.Action != RestoreInstall || it.Repo == nil || it.Repo.Name != "ladybird" ||
		!strings.Contains(it.Note, "https://flatpak.ladybird.org/repo/") {
		t.Fatalf("plan = %+v", it)
	}
	if err := s.Restore(ctx, it, nil); err != nil {
		t.Fatal(err)
	}
	if !r.called("remote-add --user --from -- ladybird ") ||
		!r.called("install --user --noninteractive -- ladybird app/org.ladybird.Ladybird/x86_64/stable") {
		t.Errorf("calls = %q", r.calls)
	}

	// A damaged or tampered key is refused, and a bundle's app can't be restored by uas.
	bad := lb
	bad.Repo = &ExportedRepo{Name: "ladybird", URL: "http://flatpak.ladybird.org/repo/", GPGKey: lb.Repo.GPGKey}
	bundle := lb
	bundle.Repo, bundle.Ref, bundle.AppID = nil, "app/org.example.Bundle/x86_64/master", "org.example.Bundle"
	plan, err = s.PlanRestore(ctx, Export{Version: 1, Apps: []ExportedApp{bad, bundle}})
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].Action != RestoreUnavailable || plan[1].Action != RestoreManual {
		t.Errorf("plan = %+v", plan)
	}
}

func TestReadRepositoryFromPlainAddress(t *testing.T) {
	s, _ := repoSession(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page/":
			w.Write([]byte("<html>A repository</html>"))
		case "/ok.flatpakrepo":
			w.Write([]byte("[Flatpak Repo]\nUrl=https://flatpak.example.org/repo/\nGPGKey=" +
				base64.StdEncoding.EncodeToString(repoKey) + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	linkTransport = srv.Client().Transport
	defer func() { linkTransport = nil }()
	ctx := context.Background()

	// A repository's own address: the status, and what uas needs instead.
	for _, path := range []string{"/repo/", "/page/"} {
		_, err := s.ReadRepository(ctx, srv.URL+path)
		if err == nil || !strings.Contains(err.Error(), ".flatpakrepo file, which carries the key") {
			t.Errorf("%s: err = %v", path, err)
		}
		if path == "/repo/" && !strings.Contains(err.Error(), "404 Not Found") {
			t.Errorf("%s: no status in %v", path, err)
		}
	}
	// A mistyped link to a file: the status alone, which says enough.
	_, err := s.ReadRepository(ctx, srv.URL+"/missing.flatpakrepo")
	if err == nil || !strings.Contains(err.Error(), "404 Not Found") || strings.Contains(err.Error(), "carries the key") {
		t.Errorf("missing file: err = %v", err)
	}
	if _, err := s.PlanFile(ctx, srv.URL+"/missing.flatpakref"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("uas add of a missing link: err = %v", err)
	}
	if p, err := s.ReadRepository(ctx, srv.URL+"/ok.flatpakrepo"); err != nil || p.Name != "ok" {
		t.Errorf("a real file = %+v, %v", p, err)
	}
}
