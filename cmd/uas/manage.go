package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/tyler-builds/uas/internal/catalog"
	"github.com/tyler-builds/uas/internal/client/backend"
	"github.com/tyler-builds/uas/internal/client/paths"
	"github.com/tyler-builds/uas/internal/client/session"
	"golang.org/x/term"
)

func runInstall(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	catalogPath := catalogFlag(fs)
	source := fs.String("source", "", "install from this source instead of the recommended one")
	scope := fs.String("scope", "", "Flatpak scope: user or system (default from settings)")
	yes := fs.Bool("y", false, "do not ask for confirmation")
	noLive := fs.Bool("no-live", false, "layer a package for the next restart, even when it could work at once")
	ids, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return errors.New("install: give exactly one app ID (see \"uas search\") or a link to the app's GitHub repo")
	}
	e, err := session.Load(ctx, *scope, *catalogPath)
	if err != nil {
		return err
	}
	db, err := openCatalog(ctx, e)
	if err != nil {
		return err
	}
	defer db.Close()
	app, err := e.ResolveApp(ctx, db, ids[0])
	if err != nil {
		return err
	}
	if app.Live() {
		if why := e.Unavailable(app.Listings[0]); why != "" {
			return fmt.Errorf("can't install %s: %s", app.Name, why)
		}
	}
	if app.Kind == catalog.KindShellExtension && len(app.Listings) > 0 {
		return fmt.Errorf("%s is a GNOME extension, which GNOME Shell installs: run \"uas extensions install %s\"",
			app.Name, app.Listings[0].Ref)
	}
	if app.Kind.Appearance() {
		return fmt.Errorf("%s is a font or theme: run \"uas appearance install %s\"", app.Name, app.ID)
	}
	choice, err := e.Choose(app, catalog.SourceID(*source))
	if err != nil {
		return err
	}
	l := choice.Listing

	if a, ok, err := e.InstalledCopy(ctx, l); err != nil {
		return err
	} else if ok {
		fmt.Printf("%s is already installed (%s).\n", app.Name, a.Scope)
		return nil
	}
	if installed, err := e.Installed(ctx); err == nil && *source == "" {
		if in, ok := session.AddedCopy(installed, app); ok {
			which := "the AppImage you added"
			if in.Version != "" {
				which += ", version " + in.Version
			}
			fmt.Printf("%s is already installed (%s). To install a copy from %s as well, run:\n"+
				"  uas install --source %s %s\n", app.Name, which, l.Source.Name(), l.Source, ids[0])
			return nil
		}
	}
	if _, ok := e.SystemApp(app); ok && *source == "" {
		fmt.Printf("%s is already on this system (%s). To install a copy from %s as well, run:\n  uas install --source %s %s\n",
			app.Name, strings.ToLower(e.SystemAppLabel()[:1])+e.SystemAppLabel()[1:], l.Source.Name(), l.Source, ids[0])
		return nil
	}

	fmt.Printf("%s %s from %s", app.Name, l.Version, l.SourceName())
	if l.Verified {
		fmt.Print(", verified publisher")
		if l.VerifiedAs != "" {
			fmt.Printf(" (%s)", l.VerifiedAs)
		}
	}
	fmt.Printf("\nWhy this source: %s\n", choice.Reason)
	if l.Trust != nil {
		fmt.Printf("Trust score %d/100:\n", l.Trust.Score)
		printTrust(os.Stdout, l)
	}
	for _, n := range e.InstallNotes(l) {
		fmt.Println(n)
	}
	// A layered package that only adds packages goes into the running system too, unless -no-live.
	live := false
	if !*noLive && e.CanInstallLive(l) {
		p := newProgressPrinter()
		p.report(backend.Progress{Message: "Checking whether it can work without a restart..."})
		check := e.CheckLive(ctx, l)
		p.done()
		if live = check.OK; live {
			fmt.Println("It can work right away, without a restart (-no-live waits for one).")
		} else {
			fmt.Printf("It takes effect after a restart: %s.\n", check.Why)
		}
	}
	if !*yes {
		ok, err := confirm("Install?")
		if err != nil || !ok {
			return err
		}
	}

	p := newProgressPrinter()
	if live {
		err = e.InstallLive(ctx, l, p.report)
	} else {
		err = e.Install(ctx, l, p.report)
	}
	p.done()
	if err != nil {
		return err
	}
	fmt.Printf("Installed %s.\n", app.Name)
	switch {
	case live:
		fmt.Println("It's ready to use, no restart needed.")
	case e.NeedsRestart(l.Source):
		fmt.Println("Restart your computer to finish.")
	}
	return nil
}

// runAdd installs a downloaded file: an AppImage, a Flatpak bundle, a .flatpakref or a .flatpakrepo.
func runAdd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	catalogPath := catalogFlag(fs)
	scope := fs.String("scope", "", "Flatpak scope: user or system (default from settings)")
	yes := fs.Bool("y", false, "do not ask for confirmation (Flatpak files)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `usage: uas add [-y] [-scope s] <file|link>

  file.AppImage     uas moves it into its folder, adds it to your app menu and keeps it updated
                    when the AppImage says where its updates come from
  file.flatpak      a Flatpak bundle: installed as it is; it gets no updates
  file.flatpakref   an app in a Flatpak repository: adds the repository and installs the app
  file.flatpakrepo  a Flatpak repository: adds it, and its apps show up in search

.flatpakref and .flatpakrepo files can also be https links. uas shows what it will do and asks first.

`)
		fs.PrintDefaults()
	}
	files, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(files) != 1 {
		return errors.New("add: give exactly one file (or a link to a .flatpakref or .flatpakrepo)")
	}
	e, err := session.Load(ctx, *scope, *catalogPath)
	if err != nil {
		return err
	}
	plan, err := e.PlanFile(ctx, files[0])
	if err != nil {
		return err
	}
	if plan.Kind == session.FileAppImage {
		p := newProgressPrinter()
		app, err := e.AddAppImage(ctx, files[0], p.report)
		p.done()
		if err != nil {
			return err
		}
		fmt.Printf("Added %s. Remove it with \"uas remove %s\".\n", app.Name, app.AppID)
		return nil
	}
	if plan.Kind == session.FileRepo && plan.Repo.Existing != "" {
		fmt.Println(plan.Notes[0])
		return nil
	}
	if plan.Installed {
		fmt.Printf("%s is already installed. Update it with \"uas update %s\".\n", plan.Name, plan.AppID)
		return nil
	}
	if plan.Repo != nil && plan.Repo.Existing == "" {
		printRepoPlan(os.Stdout, *plan.Repo)
		fmt.Println()
	}
	for _, n := range plan.Notes {
		fmt.Println(n)
	}
	if !*yes {
		q := "Install?"
		switch {
		case plan.Kind == session.FileRepo:
			q = "Add this repository?"
		case plan.Repo != nil && plan.Repo.Existing == "":
			q = "Add the repository and install " + plan.Name + "?"
		}
		ok, err := confirm(q)
		if err != nil || !ok {
			return err
		}
	}
	p := newProgressPrinter()
	app, err := e.InstallFile(ctx, plan, p.report)
	p.done()
	if err != nil {
		return err
	}
	if plan.Kind == session.FileRepo {
		fmt.Printf("Added %s. Its apps show up in \"uas search\".\n", plan.Repo.Name)
		return nil
	}
	fmt.Printf("Installed %s. Remove it with \"uas remove %s\".\n", plan.Name, app.AppID)
	return nil
}

func runRemove(ctx context.Context, args []string) error {
	return runOnInstalled(ctx, "remove", "Remove", args, (*session.Session).Remove)
}

func runUpdate(ctx context.Context, args []string) error {
	return runOnInstalled(ctx, "update", "Update", args, (*session.Session).Update)
}

// runOnInstalled finds one installed app by ID and runs an action on it.
func runOnInstalled(ctx context.Context, cmd, verb string, args []string,
	action func(*session.Session, context.Context, backend.InstalledApp, func(backend.Progress)) error) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	catalogPath := catalogFlag(fs)
	scope := fs.String("scope", "", "pick the copy in this scope when an app is installed more than once")
	yes := fs.Bool("y", false, "do not ask for confirmation")
	ids, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return fmt.Errorf("%s: give exactly one app ID (see \"uas list\")", cmd)
	}
	e, err := session.Load(ctx, "", *catalogPath)
	if err != nil {
		return err
	}
	matches, err := e.FindInstalled(ctx, ids[0], *scope)
	if err != nil {
		return err
	}
	switch len(matches) {
	case 0:
		return fmt.Errorf("%s is not installed", ids[0])
	case 1:
	default:
		var scopes []string
		for _, m := range matches {
			scopes = append(scopes, m.Scope)
		}
		return fmt.Errorf("%s is installed more than once (%s); pick one with -scope",
			ids[0], strings.Join(scopes, ", "))
	}
	a := matches[0]

	if !*yes {
		ok, err := confirm(fmt.Sprintf("%s %s %s (%s, %s)?", verb, a.Name, a.Version, a.Source, a.Scope))
		if err != nil || !ok {
			return err
		}
	}
	p := newProgressPrinter()
	err = action(e, ctx, a, p.report)
	p.done()
	if err != nil {
		return err
	}
	fmt.Printf("%s: done.\n", verb)
	if e.NeedsRestart(a.Source) {
		fmt.Println("Restart your computer to finish.")
	}
	return nil
}

func runList(ctx context.Context, w io.Writer, args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the list as JSON")
	if rest, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(rest) > 0 {
		return errors.New("list: takes no arguments")
	}
	catalogPath, _ := paths.Catalog()
	e, err := session.Load(ctx, "", catalogPath)
	if err != nil {
		return err
	}
	apps, err := e.Installed(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		if apps == nil {
			apps = []backend.InstalledApp{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(apps)
	}
	if len(apps) == 0 {
		fmt.Fprintln(w, "No apps installed.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tVERSION\tSOURCE\tSCOPE")
	for _, a := range apps {
		scope := a.Scope
		if a.Pending {
			scope += " (after restart)"
		}
		origin := a.Origin
		if a.Source == catalog.SourceFlatpakRepo && strings.HasSuffix(origin, "-origin") {
			origin = "bundle file" // the remote Flatpak adds for an app installed from a bundle
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", truncate(a.Name, 30), a.AppID, a.Version, origin, scope)
	}
	return tw.Flush()
}

// confirm asks a yes/no question on the terminal. Without a terminal it refuses, so scripts must pass -y.
func confirm(question string) (bool, error) {
	if !isTerminal(os.Stdin) {
		return false, errors.New("not a terminal; pass -y to confirm")
	}
	fmt.Printf("%s [y/N] ", question)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	fmt.Println("Cancelled.")
	return false, nil
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// progressPrinter shows job progress on stderr: one updating line on a terminal, plain lines otherwise.
type progressPrinter struct {
	tty   bool
	dirty bool
}

func newProgressPrinter() *progressPrinter { return &progressPrinter{tty: isTerminal(os.Stderr)} }

func (p *progressPrinter) report(pr backend.Progress) {
	if p.tty {
		fmt.Fprintf(os.Stderr, "\r\033[K%s", truncate(pr.Message, 100))
		p.dirty = true
		return
	}
	fmt.Fprintln(os.Stderr, pr.Message)
}

func (p *progressPrinter) done() {
	if p.dirty {
		fmt.Fprint(os.Stderr, "\r\033[K")
		p.dirty = false
	}
}

func runUpdates(ctx context.Context, w io.Writer, args []string) error {
	fs := flag.NewFlagSet("updates", flag.ContinueOnError)
	if rest, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(rest) > 0 {
		return errors.New("updates: takes no arguments")
	}
	catalogPath, _ := paths.Catalog()
	e, err := session.Load(ctx, "", catalogPath)
	if err != nil {
		return err
	}
	apps, err := e.Installed(ctx)
	if err != nil {
		return err
	}
	ups, checkErr := e.Updates(ctx)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	n := 0
	for _, a := range apps {
		if v, ok := ups[a.Key()]; ok {
			if v != "" && v == a.Version {
				v += " (new build)"
			}
			if n == 0 {
				fmt.Fprintln(tw, "NAME\tID\tINSTALLED\tAVAILABLE\tSOURCE")
			}
			n++
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", truncate(a.Name, 30), a.AppID, a.Version, v, a.Source.Name())
		}
	}
	tw.Flush()
	exts, extErr := e.ExtensionUpdates(ctx)
	if n == 0 && len(exts) == 0 {
		fmt.Fprintln(w, "Everything is up to date.")
	}
	if len(exts) > 0 {
		if n > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, "GNOME extensions with an update downloaded. GNOME installs it the next time you log in:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tUUID\tINSTALLED\tAVAILABLE")
		for _, x := range exts {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", truncate(x.Name, 30), x.UUID, x.Version, x.UpdateVersion)
		}
		tw.Flush()
	}
	if extErr != nil {
		checkErr = errors.Join(checkErr, fmt.Errorf("GNOME extensions: %w", extErr))
	}
	switch {
	case e.Backends[catalog.SourceFedora] != nil && e.NeedsRestart(catalog.SourceFedora):
		fmt.Fprintln(w, "Packages layered onto the system image update with the system (ujust update).")
	case e.Backends[catalog.SourceArch] != nil:
		fmt.Fprintln(w, "Arch packages update with the system (sudo pacman -Syu).")
	}
	if checkErr != nil {
		fmt.Fprintln(w, "Some sources could not be checked:", checkErr)
	}
	return nil
}
