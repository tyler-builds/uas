package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/tyler-builds/uas/internal/client/backend/flatpak"
	"github.com/tyler-builds/uas/internal/client/paths"
	"github.com/tyler-builds/uas/internal/client/session"
)

const reposUsage = `usage: uas repos [command]

Flatpak repositories besides Flathub. Their apps show up in search, and install and update like Flathub's.
Flatpak's own list of remotes is the list: repositories added with flatpak show up here too.

commands:
  list                       list them (the default)
  add <link|file.flatpakrepo> [-name n] [-y]
                             add one from its .flatpakrepo file, in the installation of the flatpak_scope
                             setting (a .flatpakref adds the repository of its app)
  remove <name> [-scope s] [-y]
                             remove one; refused while apps or runtimes are installed from it
`

// runRepos lists, adds and removes the Flatpak repositories the user added.
func runRepos(ctx context.Context, w io.Writer, args []string) error {
	cmd := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "list", "ls":
		return runReposList(ctx, w, args)
	case "add":
		return runReposAdd(ctx, w, args)
	case "remove", "rm", "delete":
		return runReposRemove(ctx, w, args)
	case "help", "-h", "--help":
		fmt.Fprint(w, reposUsage)
		return nil
	}
	return fmt.Errorf("repos: unknown command %q\n\n%s", cmd, reposUsage)
}

func runReposList(ctx context.Context, w io.Writer, args []string) error {
	fs := flag.NewFlagSet("repos list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the list as JSON")
	if rest, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(rest) > 0 {
		return errors.New("repos list: takes no arguments")
	}
	catalogPath, _ := paths.Catalog()
	e, err := session.Load(ctx, "", catalogPath)
	if err != nil {
		return err
	}
	repos, err := e.Repositories(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		if repos == nil {
			repos = []flatpak.Remote{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(repos)
	}
	if len(repos) == 0 {
		fmt.Fprintln(w, "No Flatpak repositories besides Flathub. Add one with \"uas repos add <link>\".")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTITLE\tURL\tSCOPE")
	for _, r := range repos {
		scope := r.Scope
		if r.NoGPGVerify {
			scope += " (no signature checks)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Name, r.Title, r.URL, scope)
	}
	return tw.Flush()
}

func runReposAdd(ctx context.Context, w io.Writer, args []string) error {
	fs := flag.NewFlagSet("repos add", flag.ContinueOnError)
	name := fs.String("name", "", "the repository's name in Flatpak (default: the one its file suggests)")
	scope := fs.String("scope", "", "Flatpak installation: user or system (default from settings)")
	yes := fs.Bool("y", false, "do not ask for confirmation")
	srcs, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(srcs) != 1 {
		return errors.New("repos add: give one link to a .flatpakrepo file, or the file")
	}
	catalogPath, _ := paths.Catalog()
	e, err := session.Load(ctx, *scope, catalogPath)
	if err != nil {
		return err
	}
	plan, err := e.ReadRepository(ctx, srcs[0])
	if err != nil {
		return err
	}
	if plan.Existing != "" {
		fmt.Fprintf(w, "%s (%s) is on this system already, as %q.\n", plan.Label(), plan.File.URL, plan.Existing)
		return nil
	}
	if *name != "" {
		if !flatpak.ValidRemoteName(*name) {
			return fmt.Errorf("repos add: %q isn't a repository name (letters, digits, - _ and .)", *name)
		}
		plan.Name = *name
	}
	printRepoPlan(w, plan)
	if !*yes {
		ok, err := confirm("Add this repository?")
		if err != nil || !ok {
			return err
		}
	}
	p := newProgressPrinter()
	err = e.AddRepository(ctx, plan, p.report)
	p.done()
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Added %s. Its apps show up in \"uas search\".\n", plan.Name)
	return nil
}

// printRepoPlan shows a repository before it is added: what it calls itself, where it is, and that nobody
// uas knows has vetted it.
func printRepoPlan(w io.Writer, p session.RepoPlan) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range [][2]string{
		{"Repository", p.Label()},
		{"Address", p.File.URL},
		{"Name", map[bool]string{true: "", false: p.Name}[p.Label() == p.Name]},
		{"Installs", map[string]string{"user": "for you", "system": "for everyone"}[p.Scope]},
		{"About", p.File.Comment},
		{"Homepage", p.File.Homepage},
	} {
		if row[1] != "" {
			fmt.Fprintf(tw, "%s:\t%s\n", row[0], row[1])
		}
	}
	tw.Flush()
	if p.ForApp != "" {
		fmt.Fprintf(w, "This is the repository %s comes from.\n", p.ForApp)
	}
	fmt.Fprintln(w, "uas didn't vet this repository. Flatpak checks everything from it against the signing key "+
		"in the file. Add it only if you trust who runs it.")
}

func runReposRemove(ctx context.Context, w io.Writer, args []string) error {
	fs := flag.NewFlagSet("repos remove", flag.ContinueOnError)
	scope := fs.String("scope", "", "the installation it is in, when both have one of that name")
	yes := fs.Bool("y", false, "do not ask for confirmation")
	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(names) != 1 {
		return errors.New("repos remove: give the repository's name (see \"uas repos\")")
	}
	catalogPath, _ := paths.Catalog()
	e, err := session.Load(ctx, "", catalogPath)
	if err != nil {
		return err
	}
	repos, err := e.Repositories(ctx)
	if err != nil {
		return err
	}
	var found []flatpak.Remote
	for _, r := range repos {
		if r.Name == names[0] && (*scope == "" || r.Scope == *scope) {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		if names[0] == flatpak.FlathubRemote {
			return errors.New("repos remove: uas needs Flathub and doesn't remove it")
		}
		return fmt.Errorf("repos remove: no repository named %q (see \"uas repos\")", names[0])
	case 1:
	default:
		return fmt.Errorf("repos remove: both installations have %q; pick one with -scope user or -scope system",
			names[0])
	}
	r := found[0]
	if !*yes {
		ok, err := confirm(fmt.Sprintf("Remove the repository %s (%s, %s)?", r.Label(), r.URL, r.Scope))
		if err != nil || !ok {
			return err
		}
	}
	if err := e.RemoveRepository(ctx, r.Name, r.Scope); err != nil {
		var inUse *session.RepoInUseError
		if errors.As(err, &inUse) {
			fmt.Fprintln(os.Stderr, "Nothing was removed.")
		}
		return err
	}
	fmt.Fprintf(w, "Removed %s.\n", r.Name)
	return nil
}
