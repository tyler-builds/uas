package flatpak

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/settings"
	"github.com/tyler-builds/uas/internal/indexer/appstream"
	"github.com/tyler-builds/uas/internal/indexer/changelog"
)

// Flatpak's own list of remotes is the record of which repositories the user has: uas keeps no list of its
// own, so a repository added with flatpak, GNOME Software or a .flatpakref file shows up in uas too, and
// one removed elsewhere is gone from uas as well.

// Remote is a Flatpak repository configured in the user or system installation.
type Remote struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
	URL   string `json:"url"`
	// Scope is the installation: "user" or "system".
	Scope    string `json:"scope"`
	Comment  string `json:"comment,omitempty"`
	Homepage string `json:"homepage,omitempty"`
	// NoGPGVerify is true for a remote added without signature checks (not by uas, which refuses to).
	NoGPGVerify bool `json:"no_gpg_verify,omitempty"`
	// NoEnumerate is true for a remote that isn't browsed for apps: the one Flatpak adds for each app
	// installed from a bundle file ("<app>-origin").
	NoEnumerate bool `json:"no_enumerate,omitempty"`
}

// Flathub reports whether the remote is Flathub.
func (r Remote) Flathub() bool { return r.Name == FlathubRemote || IsFlathubURL(r.URL) }

// Label names the remote for people: its title, else its name.
func (r Remote) Label() string {
	if r.Title != "" {
		return r.Title
	}
	return r.Name
}

// Catalog is the remote as a listing names it.
func (r Remote) Catalog() *catalog.FlatpakRemote {
	return &catalog.FlatpakRemote{Name: r.Name, Title: r.Title, URL: r.URL, Scope: r.Scope}
}

// remoteColumns are the columns uas reads from flatpak remotes.
const remoteColumns = "--columns=name,title,url,options,comment,homepage"

// Remotes lists the enabled remotes of the user and system installations. An installation that can't be read
// is skipped, unless neither can.
func (b *Backend) Remotes(ctx context.Context) ([]Remote, error) {
	var remotes []Remote
	var errs []error
	for _, scope := range []string{string(settings.ScopeUser), string(settings.ScopeSystem)} {
		out, err := b.Runner.Run(ctx, b.Path, []string{"remotes", "--" + scope, remoteColumns}, nil)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			if len(f) != 6 || !ValidRemoteName(f[0]) {
				continue
			}
			for i := range f {
				if f[i] == "-" {
					f[i] = "" // flatpak's empty value
				}
			}
			opts := strings.Split(f[3], ",")
			if slices.Contains(opts, "disabled") {
				continue
			}
			remotes = append(remotes, Remote{Name: f[0], Title: cleanText(f[1], 100), URL: f[2], Scope: scope,
				Comment: cleanText(f[4], 300), Homepage: f[5],
				NoGPGVerify: slices.Contains(opts, "no-gpg-verify"), NoEnumerate: slices.Contains(opts, "no-enumerate")})
		}
	}
	if len(errs) == 2 {
		return nil, errs[0]
	}
	return remotes, nil
}

// AddRemote adds a repository to an installation as name, from a .flatpakrepo uas writes from the checked
// fields of f, and then fetches its AppStream data so its apps can be found. Flatpak checks the repository's
// signature with f's key from the first download on. In the system installation Flatpak asks for a password.
func (b *Backend) AddRemote(ctx context.Context, name, scope string, f RepoFile, progress func(backend.Progress)) error {
	if !ValidRemoteName(name) {
		return fmt.Errorf("flatpak: %q isn't a repository name uas uses", name)
	}
	flag, err := scopeFlag(scope)
	if err != nil {
		return err
	}
	if _, err := httpsURL(f.URL); err != nil || len(f.GPGKey) == 0 {
		return errors.New("flatpak: refusing a repository without an https address and a signing key")
	}
	tmp, err := os.CreateTemp("", "uas-*.flatpakrepo")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(f.Encode()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	report(progress, "Adding the repository "+name)
	if _, err := b.Runner.Run(ctx, b.Path, []string{"remote-add", flag, "--from", "--", name, tmp.Name()}, nil); err != nil {
		return err
	}
	// Without its AppStream data the repository's apps can't be found; a failure here isn't one of the add.
	report(progress, "Reading the repository's apps")
	_ = b.RefreshAppStream(ctx, Remote{Name: name, Scope: scope})
	return nil
}

// RemoveRemote removes a repository from an installation. Flatpak refuses while apps or runtimes from it are
// installed; check InstalledFrom first, to say which.
func (b *Backend) RemoveRemote(ctx context.Context, name, scope string) error {
	if !ValidRemoteName(name) || name == FlathubRemote {
		return fmt.Errorf("flatpak: refusing to remove the repository %q", name)
	}
	flag, err := scopeFlag(scope)
	if err != nil {
		return err
	}
	_, err = b.Runner.Run(ctx, b.Path, []string{"remote-delete", flag, "--", name}, nil)
	return err
}

// InstalledRef is an app or runtime installed with Flatpak.
type InstalledRef struct {
	Ref, Name string
}

// InstalledFrom lists what is installed from a remote in an installation: apps and runtimes.
func (b *Backend) InstalledFrom(ctx context.Context, name, scope string) ([]InstalledRef, error) {
	flag, err := scopeFlag(scope)
	if err != nil {
		return nil, err
	}
	out, err := b.Runner.Run(ctx, b.Path, []string{"list", flag, "--all", "--columns=ref,name,origin"}, nil)
	if err != nil {
		return nil, err
	}
	var refs []InstalledRef
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 3 && f[2] == name && f[0] != "" {
			refs = append(refs, InstalledRef{Ref: f[0], Name: f[1]})
		}
	}
	return refs, nil
}

// RemoteKey returns a remote's signing key as Flatpak keeps it (the key a .flatpakrepo file carries), for an
// export to add the repository again elsewhere.
func (b *Backend) RemoteKey(r Remote) ([]byte, error) {
	if !ValidRemoteName(r.Name) {
		return nil, fmt.Errorf("flatpak: bad remote name %q", r.Name)
	}
	dir, err := b.dir(r.Scope)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "repo", r.Name+".trustedkeys.gpg"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	key, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil {
		return nil, err
	}
	if len(key) == 0 || len(key) > 64<<10 {
		return nil, fmt.Errorf("flatpak: %s has no usable signing key", r.Name)
	}
	return key, nil
}

// dir is an installation's folder: $FLATPAK_USER_DIR or ~/.local/share/flatpak for the user's,
// $FLATPAK_SYSTEM_DIR or /var/lib/flatpak for the system's, as Flatpak finds them.
func (b *Backend) dir(scope string) (string, error) {
	switch scope {
	case string(settings.ScopeUser):
		if b.UserDir != "" {
			return b.UserDir, nil
		}
		if d := os.Getenv("FLATPAK_USER_DIR"); d != "" {
			return d, nil
		}
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			data = filepath.Join(home, ".local", "share")
		}
		return filepath.Join(data, "flatpak"), nil
	case string(settings.ScopeSystem):
		if b.SystemDir != "" {
			return b.SystemDir, nil
		}
		if d := os.Getenv("FLATPAK_SYSTEM_DIR"); d != "" {
			return d, nil
		}
		return "/var/lib/flatpak", nil
	}
	return "", fmt.Errorf("flatpak: unknown installation %q", scope)
}

// appstreamDir is where Flatpak keeps a remote's AppStream data for this machine's architecture.
func (b *Backend) appstreamDir(r Remote) (string, error) {
	if !ValidRemoteName(r.Name) {
		return "", fmt.Errorf("flatpak: bad remote name %q", r.Name)
	}
	if b.arch() == "" {
		return "", errors.New("flatpak: unknown architecture")
	}
	dir, err := b.dir(r.Scope)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "appstream", r.Name, b.arch(), "active"), nil
}

func (b *Backend) arch() string {
	switch b.Arch {
	case "x86_64", "aarch64":
		return b.Arch
	}
	return ""
}

// AppStreamAge is how old a remote's AppStream data may get before RemoteApps asks for it to be fetched again.
const AppStreamAge = 24 * time.Hour

// AppStreamTime returns when a remote's AppStream data was last fetched, or the zero time if it never was.
func (b *Backend) AppStreamTime(r Remote) time.Time {
	dir, err := b.appstreamDir(r)
	if err != nil {
		return time.Time{}
	}
	// Flatpak touches .timestamp beside "active" on every fetch, even when nothing changed.
	for _, p := range []string{filepath.Join(filepath.Dir(dir), ".timestamp"), filepath.Join(dir, "appstream.xml.gz")} {
		if fi, err := os.Stat(p); err == nil {
			return fi.ModTime()
		}
	}
	return time.Time{}
}

// RefreshAppStream fetches a remote's AppStream data again, as flatpak update --appstream does.
func (b *Backend) RefreshAppStream(ctx context.Context, r Remote) error {
	if !ValidRemoteName(r.Name) {
		return fmt.Errorf("flatpak: bad remote name %q", r.Name)
	}
	flag, err := scopeFlag(r.Scope)
	if err != nil {
		return err
	}
	_, err = b.Runner.Run(ctx, b.Path, []string{"update", flag, "--appstream", "--noninteractive", "--", r.Name}, nil)
	return err
}

// RemoteApps reads the apps a remote offers from its AppStream data on disk, as listings of
// catalog.SourceFlatpakRepo. Nothing in it is trusted: refs, IDs and links are checked like a catalog's, and
// no listing is ever marked verified, whatever the data claims. It returns no listings, and no error, when
// the remote's AppStream data hasn't been fetched.
func (b *Backend) RemoteApps(r Remote) ([]catalog.Listing, error) {
	dir, err := b.appstreamDir(r)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if f, err := os.Open(filepath.Join(dir, "appstream.xml.gz")); err == nil {
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
		defer gz.Close()
		rd = gz
	} else if f, err := os.Open(filepath.Join(dir, "appstream.xml")); err == nil {
		defer f.Close()
		rd = f
	} else {
		return nil, nil
	}
	var listings []catalog.Listing
	seen := map[string]bool{}
	err = appstream.Parse(io.LimitReader(rd, 256<<20), func(c *appstream.Component) error {
		if l, ok := remoteListing(c, r, b.arch(), dir); ok && !seen[l.Ref] {
			seen[l.Ref] = true
			listings = append(listings, l)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Name, err)
	}
	return listings, nil
}

// iconFile matches the cached icon file names an AppStream catalog lists.
var iconFile = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.png$`)

// remoteListing turns one component of a remote's AppStream data into a listing, if it is an app for this
// architecture with a ref uas can pass to flatpak.
func remoteListing(c *appstream.Component, r Remote, arch, dir string) (catalog.Listing, bool) {
	var kind catalog.Kind
	switch c.Type {
	case "desktop-application", "desktop":
		kind = catalog.KindDesktopApp
	case "console-application":
		kind = catalog.KindConsoleApp
	default:
		return catalog.Listing{}, false
	}
	ref := c.Bundle.Ref
	if !refPattern.MatchString(ref) || strings.Split(ref, "/")[2] != arch {
		return catalog.Listing{}, false
	}
	name := cleanText(c.Name, 100)
	if name == "" {
		return catalog.Listing{}, false
	}
	https := func(u string) string {
		if v, err := httpsURL(u); err == nil {
			return v
		}
		return ""
	}
	l := catalog.Listing{
		Source:      catalog.SourceFlatpakRepo,
		Ref:         ref,
		AppStreamID: c.ID,
		Kind:        kind,
		Name:        name,
		Summary:     cleanText(c.Summary, 300),
		Description: c.Description,
		Developer:   cleanText(c.Developer, 100),
		License:     cleanText(c.License, 200),
		Homepage:    https(c.URLs["homepage"]),
		VCSURL:      https(c.URLs["vcs-browser"]),
		BugTracker:  https(c.URLs["bugtracker"]),
		Categories:  c.Categories,
		Keywords:    c.Keywords,
		Runtime:     c.Bundle.Runtime,
		Remote:      r.Catalog(),
	}
	// The icon Flatpak saved with the data, else one the data links to.
	for _, size := range []string{"128x128", "64x64"} {
		for _, ic := range c.Icons {
			if ic.Type == "cached" && iconFile.MatchString(ic.Value) {
				p := filepath.Join(dir, "icons", size, ic.Value)
				if _, err := os.Stat(p); err == nil && l.IconURL == "" {
					l.IconURL = "file://" + p
				}
			}
		}
	}
	if l.IconURL == "" {
		l.IconURL = https(c.BestRemoteIcon())
	}
	for _, s := range c.Screenshots {
		if u := https(s.Source); u != "" {
			l.Screenshots = append(l.Screenshots, catalog.Screenshot{URL: u, ThumbURL: https(s.Thumbnail),
				Caption: cleanText(s.Caption, 200)})
		}
	}
	if rel, ok := c.Latest(); ok {
		l.Version, l.Released = cleanText(rel.Version, 64), rel.Time
	}
	changelog.FromAppStream(&l, c.Releases)
	return l, true
}

// FlatpakID is the Flatpak app ID in a ref: "org.example.App" of "app/org.example.App/x86_64/stable".
func FlatpakID(ref string) string {
	parts := strings.Split(ref, "/")
	if len(parts) == 4 && parts[0] == "app" {
		return parts[1]
	}
	return ""
}

// RemoteLsApps lists a remote's apps with flatpak remote-ls, for a remote whose AppStream data can't be had:
// a name (Flatpak's, from the data it has, else the ID's last part) and a version at most.
func (b *Backend) RemoteLsApps(ctx context.Context, r Remote) ([]catalog.Listing, error) {
	if !ValidRemoteName(r.Name) {
		return nil, fmt.Errorf("flatpak: bad remote name %q", r.Name)
	}
	flag, err := scopeFlag(r.Scope)
	if err != nil {
		return nil, err
	}
	out, err := b.Runner.Run(ctx, b.Path, []string{"remote-ls", flag, "--app", "--columns=application,ref,name,version",
		"--", r.Name}, nil)
	if err != nil {
		return nil, err
	}
	var listings []catalog.Listing
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		ref := f[1]
		if !strings.HasPrefix(ref, "app/") {
			ref = "app/" + ref
		}
		if !refPattern.MatchString(ref) || strings.Split(ref, "/")[2] != b.arch() {
			continue
		}
		name := cleanText(f[2], 100)
		if name == "" || name == "-" {
			name = backend.IDTail(FlatpakID(ref))
		}
		listings = append(listings, catalog.Listing{Source: catalog.SourceFlatpakRepo, Ref: ref,
			AppStreamID: FlatpakID(ref), Kind: catalog.KindDesktopApp, Name: name, Version: cleanText(f[3], 64),
			Remote: r.Catalog()})
	}
	return listings, nil
}
