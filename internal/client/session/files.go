package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
)

// Installing from a file: an AppImage (see AddAppImage), a Flatpak bundle, a .flatpakref (an app in a
// Flatpak repository, which adds the repository) or a .flatpakrepo (a repository). PlanFile reads the file
// and says what installing it does; InstallFile does it once the user agrees.

// FileKind is the kind of file a user gave to install.
type FileKind string

const (
	FileAppImage FileKind = "appimage"
	FileBundle   FileKind = "flatpak-bundle"
	FileRef      FileKind = "flatpakref"
	FileRepo     FileKind = "flatpakrepo"
)

// FilePlan is what installing a file does, for the user to see before agreeing.
type FilePlan struct {
	Kind FileKind
	// Source is the file's path, or the link it was read from.
	Source string
	// AppID, Ref and Name are the app it installs, for a bundle or a .flatpakref.
	AppID, Ref, Name string
	// Repo is the repository it adds, for a .flatpakref or a .flatpakrepo.
	Repo *RepoPlan
	// Installed is set when the app is installed already, in the installation it would go into.
	Installed bool
	// Notes say what installing it means: where it goes, what is checked, whether it updates.
	Notes []string

	ref *flatpak.RefFile
}

// Title says in a few words what the plan does: "Install Ladybird", "Add the Ladybird repository".
func (p FilePlan) Title() string {
	if p.Kind == FileRepo {
		return "Add the " + p.Repo.Label() + " repository"
	}
	return "Install " + p.Name
}

// PlanFile reads a file to install, or a link to a .flatpakref or .flatpakrepo, and says what installing it
// would do. It changes nothing. For an AppImage it says only that; AddAppImage reads it.
func (s *Session) PlanFile(ctx context.Context, src string) (FilePlan, error) {
	src = strings.TrimSpace(src)
	kind, err := fileKind(src)
	if err != nil {
		return FilePlan{}, err
	}
	p := FilePlan{Kind: kind, Source: src}
	if kind == FileAppImage {
		p.Name = filepath.Base(src)
		return p, nil
	}
	fp := s.flatpakBackend()
	if fp == nil {
		return FilePlan{}, ErrNoFlatpak
	}
	scope := string(s.Settings.FlatpakScope)
	where := "for your user account only"
	if scope != "user" {
		where = "for all users; Flatpak will ask for your password"
	}
	switch kind {
	case FileBundle:
		ref, err := flatpak.BundleRef(src)
		if err != nil {
			return FilePlan{}, err
		}
		p.Ref, p.AppID = ref, flatpak.FlatpakID(ref)
		p.Name = s.appName(ctx, p.AppID)
		if arch := s.Platform.Arch; arch != "" && flatpak.FlatpakArch(ref) != arch {
			return FilePlan{}, fmt.Errorf("the bundle is for %s, and this computer is %s", flatpak.FlatpakArch(ref), arch)
		}
		p.Installed = s.installedRef(ctx, p.Ref, scope)
		p.Notes = []string{
			fmt.Sprintf("Installs %s (%s) from the bundle file, %s.", p.Name, p.AppID, where),
			"A bundle file isn't a repository, so uas won't find updates for it. To update it, install a newer file.",
			"Nobody reviews a bundle file and it carries no signature uas checks: install it only if you trust " +
				"where it came from. It runs in a sandbox, and its runtime comes from Flathub.",
		}
	case FileRef, FileRepo:
		b, name, err := readSource(ctx, src)
		if err != nil {
			return FilePlan{}, err
		}
		var repo flatpak.RepoFile
		if kind == FileRef {
			ref, err := flatpak.ParseRefFile(b)
			if err != nil {
				return FilePlan{}, err
			}
			p.ref, repo = &ref, ref.Repo
			arch := s.Platform.Arch
			if arch == "" {
				arch = fp.Arch
			}
			p.AppID, p.Ref = ref.AppID, ref.Ref(arch)
			if !flatpak.ValidBundleRef(p.Ref) {
				return FilePlan{}, fmt.Errorf("uas can't install %s on this computer (%q)", ref.AppID, arch)
			}
			p.Name = ref.Title
			if p.Name == "" {
				p.Name = s.appName(ctx, ref.AppID)
			}
		} else if repo, err = flatpak.ParseRepoFile(b); err != nil {
			return FilePlan{}, err
		}
		plan, err := s.planRepo(ctx, repo, name, scope)
		if err != nil {
			return FilePlan{}, err
		}
		p.Repo = &plan
		p.Notes = repoFileNotes(p, where)
		if kind == FileRef {
			p.Installed = s.installedRef(ctx, p.Ref, scope)
		}
	}
	return p, nil
}

// repoFileNotes say what adding a repository (and installing an app from it) does.
func repoFileNotes(p FilePlan, where string) []string {
	r := p.Repo
	var notes []string
	as := ""
	if r.Label() != r.Name {
		as = fmt.Sprintf(" as %q", r.Name)
	}
	switch {
	case r.Existing != "" && p.Kind == FileRepo:
		notes = append(notes, fmt.Sprintf("The repository %s (%s) is on this system already, as %q.",
			r.Label(), r.File.URL, r.Existing))
	case r.Existing != "":
		notes = append(notes, fmt.Sprintf("Installs %s (%s, %s) from %s (%s), a repository this system has "+
			"already, %s.", p.Name, p.ref.AppID, p.ref.Branch, r.Label(), r.File.URL, where))
	case p.Kind == FileRepo:
		notes = append(notes, fmt.Sprintf("Adds the Flatpak repository %s (%s)%s, %s. Its apps then show up "+
			"in search.", r.Label(), r.File.URL, as, where))
	default:
		notes = append(notes, fmt.Sprintf("Adds the Flatpak repository %s (%s)%s and installs %s (%s, %s) "+
			"from it, %s.", r.Label(), r.File.URL, as, p.Name, p.ref.AppID, p.ref.Branch, where))
	}
	if r.Existing == "" {
		notes = append(notes, "uas didn't vet this repository. Flatpak checks everything it downloads from it "+
			"against the signing key in the file.")
	}
	if p.Kind == FileRef {
		if p.ref.RuntimeFromFlathub() {
			notes = append(notes, "Its runtime comes from Flathub, which uas adds if needed.")
		} else {
			notes = append(notes, "The file says its runtime comes from "+p.ref.RuntimeRepo+"; uas adds only "+
				"Flathub. If the install stops for a missing runtime, add that repository first.")
		}
	}
	return notes
}

// InstallFile does what a plan says. It returns the app installed, or for a repository nothing.
func (s *Session) InstallFile(ctx context.Context, p FilePlan, progress func(backend.Progress)) (
	backend.InstalledApp, error) {
	if p.Kind == FileAppImage {
		return s.AddAppImage(ctx, p.Source, progress)
	}
	fp := s.flatpakBackend()
	if fp == nil {
		return backend.InstalledApp{}, ErrNoFlatpak
	}
	scope := string(s.Settings.FlatpakScope)
	app := backend.InstalledApp{Source: catalog.SourceFlatpakRepo, Ref: p.Ref, AppID: p.AppID, Name: p.Name,
		Scope: scope}
	var err error
	switch p.Kind {
	case FileBundle:
		app.Ref, err = fp.InstallBundle(ctx, p.Source, scope, progress)
		app.AppID = flatpak.FlatpakID(app.Ref)
		s.emit("install-bundle", catalog.SourceFlatpakRepo, err)
	case FileRepo:
		if p.Repo.Existing != "" {
			return backend.InstalledApp{}, nil
		}
		err = s.AddRepository(ctx, *p.Repo, progress)
	case FileRef:
		if err = s.AddRepository(ctx, *p.Repo, progress); err != nil {
			break
		}
		app.Origin = p.Repo.Name
		r := &catalog.FlatpakRemote{Name: p.Repo.Name, Title: p.Repo.File.Title, URL: p.Repo.File.URL, Scope: scope}
		err = s.Install(ctx, catalog.Listing{Source: catalog.SourceFlatpakRepo, Ref: p.Ref, AppStreamID: p.AppID,
			Name: p.Name, Remote: r}, progress)
	default:
		err = fmt.Errorf("uas can't install a %s", p.Kind)
	}
	if err != nil {
		return backend.InstalledApp{}, err
	}
	return app, nil
}

// fileKind tells an AppImage, a Flatpak bundle, a .flatpakref and a .flatpakrepo apart: by the file's name,
// and for a file named otherwise, by how it starts.
func fileKind(src string) (FileKind, error) {
	lower := strings.ToLower(src)
	if isLink(src) {
		switch {
		case strings.HasSuffix(lower, ".flatpakref"):
			return FileRef, nil
		case strings.HasSuffix(lower, ".flatpakrepo"):
			return FileRepo, nil
		}
		return "", errors.New("uas reads .flatpakref and .flatpakrepo files from links; download an AppImage or " +
			"a Flatpak bundle first, then add the file")
	}
	switch {
	case strings.HasSuffix(lower, ".appimage"):
		return FileAppImage, nil
	case strings.HasSuffix(lower, ".flatpak"):
		return FileBundle, nil
	case strings.HasSuffix(lower, ".flatpakref"):
		return FileRef, nil
	case strings.HasSuffix(lower, ".flatpakrepo"):
		return FileRepo, nil
	}
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 4096)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case len(head) > 10 && bytes.HasPrefix(head, []byte("\x7fELF")) && bytes.Equal(head[8:11], []byte("AI\x02")):
		return FileAppImage, nil
	case bytes.Contains(head, []byte("[Flatpak Ref]")):
		return FileRef, nil
	case bytes.Contains(head, []byte("[Flatpak Repo]")):
		return FileRepo, nil
	}
	return "", fmt.Errorf("%s isn't a file uas can install: it takes AppImages, Flatpak bundles (.flatpak), "+
		".flatpakref and .flatpakrepo files", filepath.Base(src))
}

// appName is an app's name from the catalog or the user's repositories, else the last part of its ID.
func (s *Session) appName(ctx context.Context, appID string) string {
	if db, err := catalog.Open(s.CatalogPath); err == nil {
		defer db.Close()
		if app, err := db.Resolve(ctx, appID); err == nil {
			return app.Name
		}
	}
	if app, ok := s.repoAppByID(ctx, catalog.FlatpakRepoAppID(appID)); ok {
		return app.Name
	}
	return backend.IDTail(appID)
}

// installedRef reports whether a Flatpak ref is installed in an installation.
func (s *Session) installedRef(ctx context.Context, ref, scope string) bool {
	fp := s.flatpakBackend()
	if fp == nil {
		return false
	}
	apps, err := fp.Installed(ctx)
	if err != nil {
		return false
	}
	for _, a := range apps {
		if a.Ref == ref && a.Scope == scope {
			return true
		}
	}
	return false
}
