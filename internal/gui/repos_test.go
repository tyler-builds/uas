package gui

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tyler-builds/jamb/access"
	"github.com/tyler-builds/jamb/ui/uitest"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/session"
	"github.com/tyler-builds/uas/internal/client/settings"
)

// repoRunner answers the flatpak commands of a user installation with Flathub, Ladybird's repository and an
// example repository, and records them.
type repoRunner struct {
	mu      sync.Mutex
	calls   []string
	outputs map[string]string
}

func (r *repoRunner) Run(_ context.Context, _ string, args []string, _ func(string)) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.Join(args, " ")
	r.calls = append(r.calls, key)
	return r.outputs[key], nil
}

// The AppStream data of the two repositories: Ladybird's as its repository publishes it, and an example
// repository with a nightly build of an app the catalog has from Flathub.
const (
	ladybirdAppStream = `<components version="0.8" origin="flatpak">
  <component type="desktop-application">
    <id>org.ladybird.Ladybird</id>
    <name>Ladybird</name>
    <summary>Truly independent web browser</summary>
    <project_license>BSD-2-Clause</project_license>
    <description><p>Ladybird is a brand-new browser and web engine. Driven by a web standards first approach,
      Ladybird aims to render the modern web with good performance, stability and security.</p></description>
    <developer_name>Ladybird Browser Initiative</developer_name>
    <icon type="remote" width="128" height="128">https://flatpak.ladybird.org/ladybird.svg</icon>
    <url type="homepage">https://ladybird.org</url>
    <url type="bugtracker">https://github.com/LadybirdBrowser/ladybird/issues</url>
    <url type="vcs-browser">https://github.com/LadybirdBrowser/ladybird</url>
    <categories><category>Network</category><category>WebBrowser</category></categories>
    <releases><release type="development" version="2026.47.7" timestamp="1795305600"/></releases>
    <bundle type="flatpak" runtime="org.kde.Platform/x86_64/6.10">app/org.ladybird.Ladybird/x86_64/stable</bundle>
  </component>
</components>`
	exampleAppStream = `<components version="0.8" origin="flatpak">
  <component type="desktop-application">
    <id>org.darktable.Darktable</id>
    <name>darktable (nightly)</name>
    <summary>Organize and develop images from digital cameras</summary>
    <releases><release type="development" version="5.5.0~git412" timestamp="1795219200"/></releases>
    <bundle type="flatpak">app/org.darktable.Darktable/x86_64/stable</bundle>
  </component>
</components>`
)

// shotKey stands in for a repository's signing key; nothing in the tests checks it.
var shotKey = base64.StdEncoding.EncodeToString(append([]byte{0x98, 0x33, 0x04}, bytes.Repeat([]byte{9}, 60)...))

// useRepos gives the app's session a Flatpak backend with the user's repositories: Ladybird's (when
// withLadybird is set, with Ladybird installed from it when installed is) and an example one.
func useRepos(t *testing.T, a *App, withLadybird, installed bool) *repoRunner {
	t.Helper()
	dir := t.TempDir()
	write := func(remote, xml string) {
		active := filepath.Join(dir, "appstream", remote, "x86_64", "active")
		if err := os.MkdirAll(active, 0o755); err != nil {
			t.Fatal(err)
		}
		var gz bytes.Buffer
		w := gzip.NewWriter(&gz)
		w.Write([]byte(xml))
		w.Close()
		if err := os.WriteFile(filepath.Join(active, "appstream.xml.gz"), gz.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("example", exampleAppStream)
	user := "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n" +
		"example\tExample Nightlies\thttps://flatpak.example.org/repo/\t\tNightly builds\t-\n"
	names := "flathub\nexample\n"
	r := &repoRunner{outputs: map[string]string{}}
	if withLadybird {
		write("ladybird", ladybirdAppStream)
		user = "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n" +
			"ladybird\tLadybird\thttps://flatpak.ladybird.org/repo/\t\tLadybird, a truly independent web browser\t" +
			"https://ladybird.org\n" +
			"example\tExample Nightlies\thttps://flatpak.example.org/repo/\t\tNightly builds\t-\n"
		names = "flathub\nladybird\nexample\n"
	}
	if installed {
		r.outputs["list --app --columns=application,ref,name,version,origin,installation"] = "org.ladybird.Ladybird\t" +
			"org.ladybird.Ladybird/x86_64/stable\tLadybird\t2026.47.7\tladybird\tuser\n"
		r.outputs["list --user --all --columns=ref,name,origin"] = "app/org.ladybird.Ladybird/x86_64/stable\t" +
			"Ladybird\tladybird\nruntime/org.kde.Platform/x86_64/6.10\tKDE Application Platform\tflathub\n"
	}
	r.outputs["remotes --user --columns=name,title,url,options,comment,homepage"] = user
	r.outputs["remotes --system --columns=name,title,url,options,comment,homepage"] =
		"flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n"
	r.outputs["remotes --user --columns=name"] = names
	a.s.Platform.Flatpak = "flatpak"
	a.s.Backends[catalog.SourceFlatpakRepo] = &flatpak.Backend{Runner: r, Path: "flatpak", Arch: "x86_64",
		Scope: settings.ScopeUser, UserDir: dir, SystemDir: filepath.Join(dir, "none")}
	return r
}

// ladybirdFile writes a .flatpakref like the one Ladybird hands out (with a stand-in key), or a .flatpakrepo
// of its repository.
func ladybirdFile(t *testing.T, ref bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ladybird.flatpakrepo")
	text := "[Flatpak Repo]\nTitle=Ladybird\nUrl=https://flatpak.ladybird.org/repo/\nHomepage=https://ladybird.org\n" +
		"Comment=Ladybird, a truly independent web browser\nGPGKey=" + shotKey + "\n"
	if ref {
		path = filepath.Join(filepath.Dir(path), "ladybird.flatpakref")
		text = "[Flatpak Ref]\nName=org.ladybird.Ladybird\nBranch=stable\nTitle=Ladybird\n" +
			"Url=https://flatpak.ladybird.org/repo/\nRuntimeRepo=https://dl.flathub.org/repo/flathub.flatpakrepo\n" +
			"Homepage=https://ladybird.org\nIcon=https://flatpak.ladybird.org/ladybird.svg\nIsRuntime=false\n" +
			"SuggestRemoteName=ladybird\nGPGKey=" + shotKey + "\n"
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// bundleFile writes a stand-in Flatpak bundle: just enough header for its ref.
func bundleFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "example-tool.flatpak")
	if err := os.WriteFile(path, []byte("flatpak\x00\x01\x00 app/org.example.Tool/x86_64/master \x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// mustPlanFile reads a file to install, for a shot's dialog.
func mustPlanFile(t *testing.T, a *App, path string) *session.FilePlan {
	t.Helper()
	p, err := a.s.PlanFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestSettingsRepositories(t *testing.T) {
	a, _, _ := testApp(t)
	r := useRepos(t, a, true, true)
	a.goTo(view{page: pageSettings})
	u := uitest.New(t, a.Root, uitest.Size(1280, 1600))
	defer u.Close()
	u.WaitFor("the repository's row", func() bool { return hasText(u, "Ladybird") && hasText(u, "Example Nightlies") })
	if !hasText(u, "https://flatpak.ladybird.org/repo/") {
		t.Error("the repository's address isn't shown")
	}
	// Removing a repository Ladybird is installed from says so and removes nothing.
	r.mu.Lock()
	remotes := len(r.calls)
	r.mu.Unlock()
	a.repoRemoving.Set(&flatpak.Remote{Name: "ladybird", Title: "Ladybird", URL: "https://flatpak.ladybird.org/repo/",
		Scope: "user"})
	u.WaitFor("the in-use message", func() bool { return hasText(u, "Ladybird is installed from it") })
	r.mu.Lock()
	for _, c := range r.calls[remotes:] {
		if strings.HasPrefix(c, "remote-delete") {
			t.Errorf("removed: %q", c)
		}
	}
	r.mu.Unlock()
}

func TestFileDialogAddsRepositoryAndInstalls(t *testing.T) {
	a, _, _ := testApp(t)
	r := useRepos(t, a, false, false)
	a.goTo(view{page: pageInstalled})
	a.filePlan.Set(mustPlanFile(t, a, ladybirdFile(t, true)))
	u := uitest.New(t, a.Root, uitest.Size(1280, 900))
	defer u.Close()
	u.WaitFor("the plan", func() bool { return hasText(u, "Install Ladybird?") })
	if !hasText(u, "https://flatpak.ladybird.org/repo/") {
		t.Error("the repository's address isn't shown before adding it")
	}
	clickButton(u, "Add and install")
	defer func() {
		if t.Failed() {
			r.mu.Lock()
			t.Logf("calls = %q", r.calls)
			r.mu.Unlock()
		}
	}()
	u.WaitFor("the install", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.calls {
			if c == "install --user --noninteractive -- ladybird app/org.ladybird.Ladybird/x86_64/stable" {
				return true
			}
		}
		return false
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	added := false
	for _, c := range r.calls {
		added = added || strings.HasPrefix(c, "remote-add --user --from -- ladybird ")
	}
	if !added {
		t.Errorf("the repository wasn't added: %q", r.calls)
	}
}

// hasText reports whether any node of the accessibility tree names or holds text containing s.
func hasText(u *uitest.UI, s string) bool {
	found := false
	u.Tree().Walk(func(n *access.Node) bool {
		found = strings.Contains(n.Name, s) || strings.Contains(n.Value, s) || strings.Contains(n.Description, s)
		return !found
	})
	return found
}
