package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/run"
)

// Flatpak repositories the user added. Flatpak's own list of remotes is the record (see flatpak.Remotes): uas
// keeps none of its own. The catalog never has their apps, so the client reads each repository's AppStream
// data, which Flatpak downloads beside the installation, and adds the apps to search and app pages as
// listings of catalog.SourceFlatpakRepo. Nobody has reviewed them, so they carry no trust score or stats.

// repoState caches the repositories and their apps between calls.
type repoState struct {
	mu      sync.Mutex
	remotes []flatpak.Remote
	readAt  time.Time
	apps    map[string]repoApps // by scope and name
	fetched map[string]bool     // repositories whose AppStream data this session asked for
}

// repoApps are one repository's apps as read from AppStream data of a given time.
type repoApps struct {
	stamp    time.Time
	listings []catalog.Listing
}

// remotesFresh is how long the list of repositories is reused.
const remotesFresh = time.Minute

// flatpakBackend returns the Flatpak backend, or one made from the detected system for sessions without
// backends (uas info), or nil when Flatpak isn't installed.
func (s *Session) flatpakBackend() *flatpak.Backend {
	for _, src := range []catalog.SourceID{catalog.SourceFlatpakRepo, catalog.SourceFlathub} {
		if fp, ok := s.Backends[src].(*flatpak.Backend); ok {
			return fp
		}
	}
	if s.Platform.Flatpak == "" {
		return nil
	}
	return &flatpak.Backend{Runner: run.Exec{}, Path: s.Platform.Flatpak, Scope: s.Settings.FlatpakScope,
		Arch: s.Platform.Arch}
}

// ErrNoFlatpak is returned for repository work on a system without Flatpak.
var ErrNoFlatpak = errors.New("flatpak is not installed on this system")

// Repositories lists the Flatpak repositories of the user and system installations besides Flathub: those
// the user added with uas, flatpak or a .flatpakref file. Disabled ones, and the ones Flatpak adds for apps
// installed from bundle files, are left out. The user's come first.
func (s *Session) Repositories(ctx context.Context) ([]flatpak.Remote, error) {
	fp := s.flatpakBackend()
	if fp == nil {
		return nil, nil
	}
	s.repos.mu.Lock()
	defer s.repos.mu.Unlock()
	if s.repos.remotes != nil && time.Since(s.repos.readAt) < remotesFresh {
		return slices.Clone(s.repos.remotes), nil
	}
	all, err := fp.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	remotes := []flatpak.Remote{}
	for _, r := range all {
		if !r.Flathub() && !r.NoEnumerate {
			remotes = append(remotes, r)
		}
	}
	sort.SliceStable(remotes, func(i, j int) bool { return remotes[i].Scope == "user" && remotes[j].Scope != "user" })
	s.repos.remotes, s.repos.readAt = remotes, time.Now()
	return slices.Clone(remotes), nil
}

// forgetRepositories drops what is cached about the repositories, after one is added or removed.
func (s *Session) forgetRepositories() {
	s.repos.mu.Lock()
	s.repos.remotes = nil
	s.repos.mu.Unlock()
}

// RepoApps returns the apps of every repository the user added (see Repositories). A repository whose
// AppStream data Flatpak hasn't downloaded is asked for it now, once a session; data older than a day is
// fetched again in the background, for next time. A repository without AppStream data is listed with
// flatpak remote-ls, which gives little more than names.
func (s *Session) RepoApps(ctx context.Context) ([]catalog.Listing, error) {
	remotes, err := s.Repositories(ctx)
	if err != nil || len(remotes) == 0 {
		return nil, err
	}
	fp := s.flatpakBackend()
	var all []catalog.Listing
	var errs []error
	for _, r := range remotes {
		ls, err := s.remoteApps(ctx, fp, r)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Name, err))
		}
		all = append(all, ls...)
	}
	if len(all) == 0 {
		return nil, errors.Join(errs...)
	}
	return all, nil
}

func (s *Session) remoteApps(ctx context.Context, fp *flatpak.Backend, r flatpak.Remote) ([]catalog.Listing, error) {
	key := r.Scope + "/" + r.Name
	stamp := fp.AppStreamTime(r)
	s.repos.mu.Lock()
	if s.repos.fetched == nil {
		s.repos.fetched, s.repos.apps = map[string]bool{}, map[string]repoApps{}
	}
	first := !s.repos.fetched[key]
	s.repos.fetched[key] = true
	cached, ok := s.repos.apps[key]
	s.repos.mu.Unlock()

	switch {
	case stamp.IsZero() && first:
		// Never fetched: needed now, or the repository has no apps to show.
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_ = fp.RefreshAppStream(fctx, r)
		cancel()
		stamp = fp.AppStreamTime(r)
	case !stamp.IsZero() && first && time.Since(stamp) > flatpak.AppStreamAge:
		go func() {
			fctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if fp.RefreshAppStream(fctx, r) == nil {
				s.repos.mu.Lock()
				delete(s.repos.apps, key) // read again next time
				s.repos.mu.Unlock()
			}
		}()
	}
	if ok && cached.stamp.Equal(stamp) {
		return cached.listings, nil
	}
	listings, err := fp.RemoteApps(r)
	if err == nil && len(listings) == 0 && stamp.IsZero() {
		// No AppStream data at all: Flatpak's own list of the repository's apps.
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		listings, err = fp.RemoteLsApps(lctx, r)
		cancel()
	}
	if err != nil {
		return nil, err
	}
	s.repos.mu.Lock()
	s.repos.apps[key] = repoApps{stamp: stamp, listings: listings}
	s.repos.mu.Unlock()
	return listings, nil
}

// repoIndex groups repository listings by Flatpak app ID.
func repoIndex(listings []catalog.Listing) (map[string][]catalog.Listing, []string) {
	idx := map[string][]catalog.Listing{}
	var order []string
	for _, l := range listings {
		id := flatpak.FlatpakID(l.Ref)
		if id == "" {
			continue
		}
		if _, ok := idx[id]; !ok {
			order = append(order, id)
		}
		idx[id] = append(idx[id], l)
	}
	return idx, order
}

// flatpakIDs are the Flatpak app IDs an app goes by: its catalog ID and those in its Flathub refs.
func flatpakIDs(app *catalog.App) []string {
	ids := []string{strings.TrimSuffix(app.ID, ".desktop")}
	for _, l := range app.Listings {
		if l.Source == catalog.SourceFlathub {
			if id := flatpak.FlatpakID(l.Ref); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// repoApp makes the app of an ID that only the user's repositories have, from its listings there.
func repoApp(id string, listings []catalog.Listing) *catalog.App {
	l := listings[0]
	app := &catalog.App{ID: catalog.FlatpakRepoAppID(id), Kind: l.Kind, Name: l.Name, Summary: l.Summary,
		Description: l.Description, Developer: l.Developer, License: l.License, Homepage: l.Homepage,
		VCSURL: l.VCSURL, IconURL: l.IconURL, Categories: l.Categories, Keywords: l.Keywords,
		Screenshots: l.Screenshots, Listings: slices.Clone(listings)}
	for _, l := range listings {
		if l.Released.After(app.Updated) {
			app.Updated = l.Released
		}
	}
	return app
}

// withRepos adds the listings of the user's repositories that are the same app (by Flatpak app ID) to a
// catalog app, after its own: an app both on Flathub and in a repository the user added shows both, for the
// user to pick.
func (s *Session) withRepos(ctx context.Context, app *catalog.App) *catalog.App {
	if app == nil || !app.Kind.App() {
		return app
	}
	listings, _ := s.RepoApps(ctx)
	if len(listings) == 0 {
		return app
	}
	idx, _ := repoIndex(listings)
	added := map[string]bool{}
	for _, id := range flatpakIDs(app) {
		if added[id] {
			continue
		}
		added[id] = true
		if ls, ok := idx[id]; ok {
			cp := *app
			cp.Listings = append(slices.Clone(app.Listings), ls...)
			if cp.IconURL == "" {
				cp.IconURL = ls[0].IconURL
			}
			app = &cp
		}
	}
	return app
}

// repoAppByID returns the app of the user's repositories with a Flatpak app ID, or by name when the name is
// one app's alone.
func (s *Session) repoAppByID(ctx context.Context, id string) (*catalog.App, bool) {
	listings, _ := s.RepoApps(ctx)
	idx, order := repoIndex(listings)
	if ls, ok := idx[strings.TrimPrefix(id, string(catalog.SourceFlatpakRepo)+":")]; ok {
		return repoApp(flatpak.FlatpakID(ls[0].Ref), ls), true
	}
	var named []string
	for _, fid := range order {
		if strings.EqualFold(idx[fid][0].Name, id) {
			named = append(named, fid)
		}
	}
	if len(named) == 1 {
		return repoApp(named[0], idx[named[0]]), true
	}
	return nil, false
}

// Search searches the catalog and the user's repositories. Apps the user's repositories have that the catalog
// has too get them as another source; the others are results of their own, an exact or leading name match
// first, the rest after the catalog's.
func (s *Session) Search(ctx context.Context, db *catalog.DB, q string, opt catalog.SearchOptions) (
	[]catalog.SearchResult, error) {
	var results []catalog.SearchResult
	if opt.Source != catalog.SourceFlatpakRepo {
		var err error
		if results, err = db.Search(ctx, q, opt); err != nil {
			return nil, err
		}
	}
	if opt.Extensions || opt.Kind != "" || (opt.Source != "" && opt.Source != catalog.SourceFlatpakRepo) {
		return results, nil
	}
	listings, _ := s.RepoApps(ctx)
	if len(listings) == 0 {
		return results, nil
	}
	idx, order := repoIndex(listings)
	merged := map[string]bool{}
	for i, r := range results {
		ids := []string{strings.TrimSuffix(r.ID, ".desktop")}
		for _, ref := range r.Refs {
			if ref.Source == catalog.SourceFlathub {
				ids = append(ids, flatpak.FlatpakID(ref.Ref))
			}
		}
		for _, id := range ids {
			if ls, ok := idx[id]; ok && !merged[id] {
				merged[id] = true
				results[i] = withRepoSource(r, ls)
			}
		}
	}
	words := strings.Fields(strings.ToLower(q))
	var front, back []catalog.SearchResult
	for _, id := range order {
		ls := idx[id]
		if merged[id] || !matchesWords(ls[0], id, words) {
			continue
		}
		// The catalog may have it under an ID the search didn't return.
		if app, err := db.Resolve(ctx, id); err == nil && app.Kind.App() {
			continue
		}
		r := withRepoSource(catalog.SearchResult{ID: catalog.FlatpakRepoAppID(id), Name: ls[0].Name,
			Summary: ls[0].Summary, Developer: ls[0].Developer, Kind: ls[0].Kind, IconURL: ls[0].IconURL}, ls)
		name := strings.ToLower(r.Name)
		if name == strings.Join(words, " ") || (len(words) > 0 && strings.HasPrefix(name, words[0])) {
			front = append(front, r)
		} else {
			back = append(back, r)
		}
	}
	return append(append(front, results...), back...), nil
}

// withRepoSource adds the user's repositories as a source of a search result.
func withRepoSource(r catalog.SearchResult, ls []catalog.Listing) catalog.SearchResult {
	if !slices.Contains(r.Sources, catalog.SourceFlatpakRepo) {
		r.Sources = append(slices.Clone(r.Sources), catalog.SourceFlatpakRepo)
	}
	r.Refs = slices.Clone(r.Refs)
	for _, l := range ls {
		r.Refs = append(r.Refs, catalog.ListingRef{Source: l.Source, Ref: l.Ref})
		if l.Released.After(r.Updated) {
			r.Updated = l.Released
		}
	}
	if r.IconURL == "" {
		r.IconURL = ls[0].IconURL
	}
	return r
}

// matchesWords reports whether every word is in the listing's name, summary, developer, keywords or ID.
func matchesWords(l catalog.Listing, id string, words []string) bool {
	if len(words) == 0 {
		return false
	}
	hay := strings.ToLower(strings.Join(append([]string{l.Name, l.Summary, l.Developer, id}, l.Keywords...), " "))
	for _, w := range words {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// AppFor finds the app of an installed one: the catalog's (see CatalogApp), with the user's repositories'
// listings, or for an app installed from one of those repositories that the catalog doesn't have, the app
// read from it. It is nil when neither has it.
func (s *Session) AppFor(ctx context.Context, db *catalog.DB, in backend.InstalledApp) (*catalog.App, error) {
	app, err := CatalogApp(ctx, db, in)
	if err != nil || app != nil {
		return s.withRepos(ctx, app), err
	}
	if in.Source == catalog.SourceFlatpakRepo {
		if app, ok := s.repoAppByID(ctx, catalog.FlatpakRepoAppID(in.AppID)); ok {
			return app, nil
		}
	}
	return nil, nil
}

// RepoInUseError says which apps and runtimes are still installed from a repository being removed.
type RepoInUseError struct {
	Repo string
	Refs []flatpak.InstalledRef
}

func (e *RepoInUseError) Error() string {
	var names []string
	for _, r := range e.Refs {
		n := r.Name
		if n == "" || n == "-" {
			n = r.Ref
		}
		names = append(names, n)
	}
	return fmt.Sprintf("%s is still in use: %s %s installed from it. Remove %s first, then the repository",
		e.Repo, strings.Join(names, ", "), map[bool]string{true: "is", false: "are"}[len(names) == 1],
		map[bool]string{true: "it", false: "them"}[len(names) == 1])
}

// RepoInUse lists what is installed from a repository: apps and runtimes.
func (s *Session) RepoInUse(ctx context.Context, name, scope string) ([]flatpak.InstalledRef, error) {
	fp := s.flatpakBackend()
	if fp == nil {
		return nil, ErrNoFlatpak
	}
	return fp.InstalledFrom(ctx, name, scope)
}

// RemoveRepository removes a repository the user added. It refuses while anything is installed from it
// (a RepoInUseError names what), so no app is left without the repository it updates from.
func (s *Session) RemoveRepository(ctx context.Context, name, scope string) error {
	fp := s.flatpakBackend()
	if fp == nil {
		return ErrNoFlatpak
	}
	remotes, err := s.Repositories(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(remotes, func(r flatpak.Remote) bool { return r.Name == name && r.Scope == scope })
	if i < 0 {
		return fmt.Errorf("there is no repository %q in the %s installation (Flathub can't be removed here)",
			name, scope)
	}
	refs, err := fp.InstalledFrom(ctx, name, scope)
	if err != nil {
		return err
	}
	if len(refs) > 0 {
		return &RepoInUseError{Repo: remotes[i].Label(), Refs: refs}
	}
	defer s.forgetRepositories()
	return fp.RemoveRemote(ctx, name, scope)
}

// RepoPlan is a repository about to be added, for the user to confirm.
type RepoPlan struct {
	File flatpak.RepoFile
	// Name is the remote name it will have, and Scope the installation it goes into.
	Name, Scope string
	// Existing is set when the installation has the repository already (the same address), under that name:
	// there is nothing to add.
	Existing string
	// ForApp is set when the repository came from a .flatpakref file: the app it was for.
	ForApp string
}

// Label names the repository for people: its title, else its name.
func (p RepoPlan) Label() string {
	if p.File.Title != "" {
		return p.File.Title
	}
	return p.Name
}

// planRepo decides the name a repository gets in the installation of scope: the one it already has there,
// the name it suggests, or that name with a number when another repository has it.
func (s *Session) planRepo(ctx context.Context, f flatpak.RepoFile, source, scope string) (RepoPlan, error) {
	fp := s.flatpakBackend()
	if fp == nil {
		return RepoPlan{}, ErrNoFlatpak
	}
	if flatpak.IsFlathubURL(f.URL) {
		return RepoPlan{}, errors.New("that is Flathub, which uas always uses; there is nothing to add")
	}
	all, err := fp.Remotes(ctx)
	if err != nil {
		return RepoPlan{}, err
	}
	p := RepoPlan{File: f, Scope: scope}
	taken := map[string]bool{}
	for _, r := range all {
		if r.Scope != scope {
			continue
		}
		if flatpak.SameURL(r.URL, f.URL) {
			p.Name, p.Existing = r.Name, r.Name
			return p, nil
		}
		taken[r.Name] = true
	}
	base := flatpak.SuggestName(f, source)
	if base == "" {
		base = "repo"
	}
	p.Name = base
	for n := 2; taken[p.Name]; n++ {
		p.Name = fmt.Sprintf("%s-%d", base, n)
		if !flatpak.ValidRemoteName(p.Name) || n > 99 {
			return RepoPlan{}, fmt.Errorf("can't find a free name for the repository %q", base)
		}
	}
	return p, nil
}

// ReadRepository reads a repository to add from a link to its .flatpakrepo file or the file on disk, and
// plans adding it to the installation of the Flatpak scope setting. A .flatpakref file (an app) gives its
// app's repository. A plain repository address isn't enough: it carries no signing key, and uas never adds
// a repository it can't check.
func (s *Session) ReadRepository(ctx context.Context, src string) (RepoPlan, error) {
	b, name, err := readSource(ctx, src)
	if err != nil {
		return RepoPlan{}, err
	}
	f, err := flatpak.ParseRepoFile(b)
	forApp := ""
	if err != nil {
		ref, rerr := flatpak.ParseRefFile(b)
		if rerr != nil {
			if isLink(src) && !hasKeyFileGroup(b) {
				return RepoPlan{}, errors.New("that link isn't a .flatpakrepo file. " + repoFileHint)
			}
			return RepoPlan{}, err
		}
		f, forApp = ref.Repo, ref.AppID
		if ref.Title != "" {
			forApp = ref.Title
		}
	}
	p, err := s.planRepo(ctx, f, name, string(s.Settings.FlatpakScope))
	p.ForApp = forApp
	return p, err
}

// AddRepository adds a planned repository, and Flathub beside it, since most apps in other repositories
// take their runtime from Flathub.
func (s *Session) AddRepository(ctx context.Context, p RepoPlan, progress func(backend.Progress)) error {
	fp := s.flatpakBackend()
	if fp == nil {
		return ErrNoFlatpak
	}
	defer s.forgetRepositories()
	if err := fp.EnsureFlathub(ctx, p.Scope, progress); err != nil {
		return err
	}
	if p.Existing != "" {
		return nil
	}
	err := fp.AddRemote(ctx, p.Name, p.Scope, p.File, progress)
	s.emit("add-repo", catalog.SourceFlatpakRepo, err)
	return err
}

// repoFileHint says what uas needs to add a repository, for a link that isn't to it.
const repoFileHint = "uas needs the repository's .flatpakrepo file, which carries the key its apps are signed " +
	"with; the repository's website usually links to it. A repository's own address isn't enough."

// linkTransport is how links to Flatpak files are fetched; nil is Go's default. Tests set it.
var linkTransport http.RoundTripper

// readSource reads a .flatpakrepo or .flatpakref from an https link or a file, with the file name it goes by.
func readSource(ctx context.Context, src string) ([]byte, string, error) {
	src = strings.TrimSpace(src)
	if !isLink(src) {
		b, err := flatpak.ReadKeyFile(strings.TrimPrefix(src, "file://"))
		return b, path.Base(src), err
	}
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, "", fmt.Errorf("%q is not an https link", src)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "uas")
	client := &http.Client{Transport: linkTransport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) > 5 {
			return errors.New("the link redirects somewhere uas won't follow")
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		lower := strings.ToLower(u.Path)
		if strings.HasSuffix(lower, ".flatpakrepo") || strings.HasSuffix(lower, ".flatpakref") {
			// Most likely a mistyped or moved link: the status says enough.
			return nil, "", fmt.Errorf("%s answered %s: check the link", u.Host, resp.Status)
		}
		// Most likely the repository's own address, which serves no page and holds no key.
		return nil, "", fmt.Errorf("%s answered %s, so that link isn't a .flatpakrepo file. %s", u.Host,
			resp.Status, repoFileHint)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, flatpak.MaxKeyFile+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > flatpak.MaxKeyFile {
		return nil, "", errors.New("the link's file is too large to be a Flatpak description")
	}
	return b, path.Base(u.Path), nil
}

// isLink reports whether s is a web link rather than a file path.
func isLink(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// hasKeyFileGroup reports whether b starts like a Flatpak key file.
func hasKeyFileGroup(b []byte) bool {
	s := string(b[:min(len(b), 4096)])
	return strings.Contains(s, "[Flatpak Repo]") || strings.Contains(s, "[Flatpak Ref]")
}

// repoVersion is the version of a repository app, for an update the backend can't name the version of.
func (s *Session) repoVersion(ctx context.Context, ref string) string {
	listings, _ := s.RepoApps(ctx)
	for _, l := range listings {
		if l.Ref == ref {
			return l.Version
		}
	}
	return ""
}

// repoNotes are the install notes of a listing from a repository the user added.
func (s *Session) repoNotes(l catalog.Listing) []string {
	r := l.Remote
	if r == nil {
		return nil
	}
	notes := []string{fmt.Sprintf("From %s (%s), a Flatpak repository on this system that uas didn't vet. "+
		"It has no trust score or install counts.", r.Label(), r.URL)}
	if r.Scope == "user" {
		notes = append(notes, "Installs for your user account only, like the repository.")
	} else {
		notes = append(notes, "Installs for all users, like the repository. Flatpak will ask for your password.")
	}
	return append(notes, "Runs in a sandbox. Its runtime usually comes from Flathub, which uas adds if needed.")
}
