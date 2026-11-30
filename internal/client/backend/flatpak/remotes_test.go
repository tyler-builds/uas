package flatpak

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/settings"
)

func TestRemotes(t *testing.T) {
	r := &fakeRunner{outputs: map[string]string{
		"remotes --user " + remoteColumns: "" +
			"ladybird\tLadybird\thttps://flatpak.ladybird.org/repo/\t\tA browser\thttps://ladybird.org\n" +
			"flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n" +
			"org.example.App-origin\t-\t\tno-enumerate,no-gpg-verify\t-\t-\n" +
			"--evil\tEvil\thttps://evil.example/\t\t-\t-\n",
		"remotes --system " + remoteColumns: "flathub\tFlathub\thttps://dl.flathub.org/repo/\t\t-\t-\n" +
			"old\tOld\thttps://old.example/repo/\tdisabled\t-\t-\n",
	}}
	b := &Backend{Runner: r, Path: "flatpak"}
	got, err := b.Remotes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Remote{
		{Name: "ladybird", Title: "Ladybird", URL: "https://flatpak.ladybird.org/repo/", Scope: "user",
			Comment: "A browser", Homepage: "https://ladybird.org"},
		{Name: "flathub", Title: "Flathub", URL: "https://dl.flathub.org/repo/", Scope: "user"},
		{Name: "org.example.App-origin", Scope: "user", NoGPGVerify: true, NoEnumerate: true},
		{Name: "flathub", Title: "Flathub", URL: "https://dl.flathub.org/repo/", Scope: "system"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("remotes = %+v\nwant %+v", got, want)
	}
	if !got[1].Flathub() || got[0].Flathub() {
		t.Error("Flathub()")
	}
}

func TestAddRemoteWritesCheckedFile(t *testing.T) {
	var written string
	r := &fakeRunner{}
	b := &Backend{Runner: hookRunner{r, func(args []string) {
		if args[0] == "remote-add" {
			data, err := os.ReadFile(args[len(args)-1])
			if err != nil {
				t.Error(err)
			}
			written = string(data)
		}
	}}, Path: "flatpak", Arch: "x86_64"}
	f := RepoFile{URL: "https://flatpak.example.org/repo/", GPGKey: testKey, Title: "Example"}
	if err := b.AddRemote(context.Background(), "example", "user", f, nil); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 2 || !strings.HasPrefix(r.calls[0], "flatpak remote-add --user --from -- example /") ||
		r.calls[1] != "flatpak update --user --appstream --noninteractive -- example" {
		t.Errorf("calls = %q", r.calls)
	}
	if written != string(f.Encode()) {
		t.Errorf("file = %q", written)
	}
	for _, bad := range []struct {
		name, scope string
		f           RepoFile
	}{
		{"--system", "user", f},
		{"example", "--evil", f},
		{"example", "user", RepoFile{URL: "http://flatpak.example.org/repo/", GPGKey: testKey}},
		{"example", "user", RepoFile{URL: "https://flatpak.example.org/repo/"}},
	} {
		if err := b.AddRemote(context.Background(), bad.name, bad.scope, bad.f, nil); err == nil {
			t.Errorf("AddRemote(%q, %q, %+v) succeeded", bad.name, bad.scope, bad.f)
		}
	}
}

// hookRunner calls a hook with each command's arguments before the fake runs it.
type hookRunner struct {
	*fakeRunner
	hook func([]string)
}

func (h hookRunner) Run(ctx context.Context, name string, args []string, onLine func(string)) (string, error) {
	h.hook(args)
	return h.fakeRunner.Run(ctx, name, args, onLine)
}

func TestRemoveRemoteAndInstalledFrom(t *testing.T) {
	r := &fakeRunner{outputs: map[string]string{
		"list --user --all --columns=ref,name,origin": "app/org.ladybird.Ladybird/x86_64/stable\tLadybird\tladybird\n" +
			"runtime/org.kde.Platform/x86_64/6.10\tKDE Application Platform\tflathub\n",
	}}
	b := &Backend{Runner: r, Path: "flatpak"}
	ctx := context.Background()
	refs, err := b.InstalledFrom(ctx, "ladybird", "user")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Name != "Ladybird" {
		t.Errorf("refs = %+v", refs)
	}
	if err := b.RemoveRemote(ctx, "ladybird", "user"); err != nil {
		t.Fatal(err)
	}
	if r.calls[len(r.calls)-1] != "flatpak remote-delete --user -- ladybird" {
		t.Errorf("calls = %q", r.calls)
	}
	for _, name := range []string{"flathub", "--force", "a/b"} {
		if err := b.RemoveRemote(ctx, name, "user"); err == nil {
			t.Errorf("RemoveRemote(%q) succeeded", name)
		}
	}
}

// appstreamXML is a remote's AppStream data: an app, one for another architecture, one with a ref that isn't
// one, a runtime, and an app that claims Flathub's verification.
const appstreamXML = `<?xml version="1.0" encoding="UTF-8"?>
<components version="0.8" origin="flatpak">
  <component type="desktop-application">
    <id>org.example.Browser</id>
    <name>Example Browser</name>
    <summary>Browses the web</summary>
    <developer_name>Example Org</developer_name>
    <project_license>BSD-2-Clause</project_license>
    <icon type="cached" width="64" height="64">org.example.Browser.png</icon>
    <icon type="cached" width="128" height="128">org.example.Browser.png</icon>
    <url type="homepage">https://example.org</url>
    <url type="bugtracker">javascript:alert(1)</url>
    <screenshots><screenshot type="default"><image type="source">http://example.org/shot.png</image></screenshot>
      <screenshot><image type="source">https://example.org/shot2.png</image></screenshot></screenshots>
    <releases><release version="2.0" timestamp="1795305600"/></releases>
    <bundle type="flatpak" runtime="org.kde.Platform/x86_64/6.10">app/org.example.Browser/x86_64/stable</bundle>
    <custom><value key="flathub::verification::verified">true</value></custom>
  </component>
  <component type="desktop-application">
    <id>org.example.Arm</id><name>Arm only</name>
    <bundle type="flatpak">app/org.example.Arm/aarch64/stable</bundle>
  </component>
  <component type="desktop-application">
    <id>org.example.Evil</id><name>Evil</name>
    <bundle type="flatpak">--system</bundle>
  </component>
  <component type="runtime">
    <id>org.example.Platform</id><name>Platform</name>
    <bundle type="flatpak">runtime/org.example.Platform/x86_64/1</bundle>
  </component>
</components>`

func TestRemoteApps(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "appstream", "example", "x86_64", "active")
	if err := os.MkdirAll(filepath.Join(active, "icons", "128x128"), 0o755); err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte(appstreamXML))
	w.Close()
	os.WriteFile(filepath.Join(active, "appstream.xml.gz"), gz.Bytes(), 0o644)
	icon := filepath.Join(active, "icons", "128x128", "org.example.Browser.png")
	os.WriteFile(icon, []byte("png"), 0o644)

	b := &Backend{Runner: &fakeRunner{}, Path: "flatpak", Arch: "x86_64", UserDir: dir}
	remote := Remote{Name: "example", Title: "Example", URL: "https://flatpak.example.org/repo/", Scope: "user"}
	if b.AppStreamTime(remote).IsZero() {
		t.Error("AppStreamTime is zero with data on disk")
	}
	apps, err := b.RemoteApps(remote)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 {
		t.Fatalf("apps = %+v", apps)
	}
	l := apps[0]
	if l.Source != catalog.SourceFlatpakRepo || l.Ref != "app/org.example.Browser/x86_64/stable" ||
		l.Name != "Example Browser" || l.Version != "2.0" || l.Developer != "Example Org" {
		t.Errorf("listing = %+v", l)
	}
	if l.Verified {
		t.Error("a repository's own claim of Flathub verification was believed")
	}
	if l.IconURL != "file://"+icon {
		t.Errorf("icon = %q", l.IconURL)
	}
	if l.BugTracker != "" || len(l.Screenshots) != 1 || l.Screenshots[0].URL != "https://example.org/shot2.png" {
		t.Errorf("links = %q, %+v", l.BugTracker, l.Screenshots)
	}
	if l.Remote == nil || l.Remote.Name != "example" || l.Remote.Scope != "user" || l.SourceName() != "Example repo" {
		t.Errorf("remote = %+v", l.Remote)
	}

	none, err := b.RemoteApps(Remote{Name: "other", Scope: "user"})
	if err != nil || none != nil {
		t.Errorf("a remote without AppStream data = %v, %v", none, err)
	}
	if _, err := b.RemoteApps(Remote{Name: "../etc", Scope: "user"}); err == nil {
		t.Error("a remote name with a path in it was read")
	}
}

func repoListing() catalog.Listing {
	return catalog.Listing{Source: catalog.SourceFlatpakRepo, Ref: "app/org.example.Browser/x86_64/stable",
		Remote: &catalog.FlatpakRemote{Name: "example", URL: "https://flatpak.example.org/repo/", Scope: "user"}}
}

func TestInstallFromRepository(t *testing.T) {
	r := &fakeRunner{outputs: map[string]string{"remotes --user --columns=name": "flathub\nexample\n"}}
	b := &Backend{Runner: r, Path: "flatpak", Scope: settings.ScopeSystem}
	l := repoListing()
	if !b.Supports(l) {
		t.Fatal("Supports is false")
	}
	if err := b.Install(context.Background(), l, nil); err != nil {
		t.Fatal(err)
	}
	// The repository's installation, not the scope setting.
	want := []string{"flatpak remotes --user --columns=name",
		"flatpak install --user --noninteractive -- example app/org.example.Browser/x86_64/stable"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Errorf("calls = %q", r.calls)
	}
	for _, bad := range []func(*catalog.Listing){
		func(l *catalog.Listing) { l.Remote = nil },
		func(l *catalog.Listing) { l.Remote.Name = "--no-gpg-verify" },
		func(l *catalog.Listing) { l.Remote.Scope = "--evil" },
		func(l *catalog.Listing) { l.Ref = "app/org.example.Browser/x86_64/stable --reinstall" },
	} {
		l := repoListing()
		bad(&l)
		if b.Supports(l) {
			t.Errorf("Supports(%+v)", l)
		}
		if err := b.Install(context.Background(), l, nil); err == nil {
			t.Errorf("Install(%+v) succeeded", l)
		}
	}
}

func TestInstalledFromRepositories(t *testing.T) {
	r := &fakeRunner{outputs: map[string]string{
		"list --app --columns=application,ref,name,version,origin,installation": "" +
			"org.ladybird.Ladybird\torg.ladybird.Ladybird/x86_64/stable\tLadybird\t2026.47.7\tladybird\tuser\n",
		"remote-ls --user --updates --app --columns=application,ref,version": "org.ladybird.Ladybird\t" +
			"app/org.ladybird.Ladybird/x86_64/stable\t2026.48.1\n",
	}}
	b := &Backend{Runner: r, Path: "flatpak"}
	ctx := context.Background()
	apps, err := b.Installed(ctx)
	if err != nil || len(apps) != 1 || apps[0].Source != catalog.SourceFlatpakRepo || apps[0].Origin != "ladybird" {
		t.Fatalf("apps = %+v, %v", apps, err)
	}
	ups, err := b.Updates(ctx)
	if err != nil || len(ups) != 1 || ups[0].Source != catalog.SourceFlatpakRepo {
		t.Fatalf("updates = %+v, %v", ups, err)
	}
	if err := b.Update(ctx, apps[0], nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(ctx, apps[0], nil); err != nil {
		t.Fatal(err)
	}
	if got := r.calls[len(r.calls)-2:]; got[0] != "flatpak update --user --noninteractive app/org.ladybird.Ladybird/x86_64/stable" ||
		got[1] != "flatpak uninstall --user --noninteractive app/org.ladybird.Ladybird/x86_64/stable" {
		t.Errorf("calls = %q", got)
	}
	// The listing of the app's repository matches it; the same app from another repository doesn't.
	l := catalog.Listing{Source: catalog.SourceFlatpakRepo, Ref: apps[0].Ref,
		Remote: &catalog.FlatpakRemote{Name: "ladybird", Scope: "user"}}
	if !apps[0].Matches(l) {
		t.Error("the repository's listing doesn't match")
	}
	l.Remote = &catalog.FlatpakRemote{Name: "mirror", Scope: "user"}
	if apps[0].Matches(l) {
		t.Error("another repository's listing matches")
	}
}

func TestInstallBundle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.flatpak")
	os.WriteFile(path, []byte("flatpak\x00\x01\x00junk app/org.example.Tool/x86_64/master junk"), 0o644)
	r := &fakeRunner{outputs: map[string]string{"remotes --user --columns=name": "flathub\n"}}
	b := &Backend{Runner: r, Path: "flatpak", Arch: "x86_64"}
	ref, err := b.InstallBundle(context.Background(), path, "user", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ref != "app/org.example.Tool/x86_64/master" ||
		r.calls[len(r.calls)-1] != "flatpak install --user --noninteractive --bundle -- "+path {
		t.Errorf("ref = %q, calls = %q", ref, r.calls)
	}
	b.Arch = "aarch64"
	if _, err := b.InstallBundle(context.Background(), path, "user", nil); err == nil {
		t.Error("a bundle for another architecture installed")
	}
}
