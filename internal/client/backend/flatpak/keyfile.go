package flatpak

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// .flatpakrepo and .flatpakref files describe a Flatpak repository, and an app in one, for people to add with
// a click. They are untrusted input: uas reads them itself (they are GLib key files, INI-like), checks every
// field it uses, and passes Flatpak a file it writes from the checked fields alone, never the original.

// MaxKeyFile is the largest .flatpakrepo or .flatpakref file uas reads. Real ones are a few kilobytes, most
// of it the signing key.
const MaxKeyFile = 256 << 10

// RepoFile is a Flatpak repository, as a .flatpakrepo file describes it.
type RepoFile struct {
	// URL is the repository's address (https only).
	URL string
	// GPGKey is the repository's signing key, an OpenPGP public key in binary form. Flatpak checks every
	// download against it, so a file without one is refused.
	GPGKey []byte
	// Title, Comment, Description, Homepage and Icon describe the repository; any may be empty.
	Title, Comment, Description, Homepage, Icon string
	// SuggestedName is the remote name the file suggests, if any (a .flatpakref's SuggestRemoteName).
	SuggestedName string
}

// RefFile is an app in a Flatpak repository, as a .flatpakref file describes it. Installing it adds the
// repository (Repo) and installs the app from it.
type RefFile struct {
	// AppID is the app's Flatpak ID ("org.ladybird.Ladybird") and Branch its branch ("stable").
	AppID, Branch string
	// Title is the app's name as the file gives it, if it does.
	Title string
	Repo  RepoFile
	// RuntimeRepo is the .flatpakrepo link of the repository the app's runtime comes from, usually Flathub's.
	RuntimeRepo string
}

// Ref is the app's ref on a machine of the given architecture: app/<id>/<arch>/<branch>.
func (r RefFile) Ref(arch string) string { return "app/" + r.AppID + "/" + arch + "/" + r.Branch }

// RuntimeFromFlathub reports whether the app's runtime comes from Flathub (or the file doesn't say), which uas
// adds before installing.
func (r RefFile) RuntimeFromFlathub() bool {
	return r.RuntimeRepo == "" || IsFlathubURL(r.RuntimeRepo)
}

// The patterns of what reaches a flatpak command line.
var (
	// refAppIDPattern matches Flatpak app IDs: at least two dot-separated parts, as Flatpak requires.
	refAppIDPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)+$`)
	// branchPattern matches ref branches ("stable", "master", "24.08").
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	// remoteNamePattern matches the remote names uas uses or accepts. Flatpak allows more; uas keeps to
	// names that are plainly names.
	remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// ValidRemoteName reports whether name is a remote name uas passes to flatpak.
func ValidRemoteName(name string) bool { return remoteNamePattern.MatchString(name) }

// ValidAppID reports whether id is a Flatpak app ID.
func ValidAppID(id string) bool { return len(id) <= 255 && refAppIDPattern.MatchString(id) }

// keyFile is a parsed GLib key file: groups of keys, without localized keys ("Title[de]").
type keyFile map[string]map[string]string

// parseKeyFile reads a GLib key file. It refuses anything that isn't one: text that isn't UTF-8, lines that
// are neither a group, a key, a comment nor blank, and a key given twice.
func parseKeyFile(b []byte) (keyFile, error) {
	if len(b) > MaxKeyFile {
		return nil, fmt.Errorf("the file is too large (%d KB) to be a Flatpak description", len(b)>>10)
	}
	if !utf8.Valid(b) {
		return nil, errors.New("the file isn't text")
	}
	kf := keyFile{}
	var group map[string]string
	for i, line := range strings.Split(string(bytes.TrimPrefix(b, []byte("\ufeff"))), "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
			continue
		case strings.HasPrefix(trimmed, "["):
			if !strings.HasSuffix(trimmed, "]") {
				return nil, fmt.Errorf("line %d: unfinished group name", i+1)
			}
			name := trimmed[1 : len(trimmed)-1]
			if _, dup := kf[name]; dup {
				return nil, fmt.Errorf("line %d: group [%s] appears twice", i+1, name)
			}
			group = map[string]string{}
			kf[name] = group
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: not a key=value line", i+1)
		}
		if group == nil {
			return nil, fmt.Errorf("line %d: a key before any group", i+1)
		}
		key = strings.TrimSpace(key)
		if strings.Contains(key, "[") {
			continue // a translation
		}
		if _, dup := group[key]; dup {
			return nil, fmt.Errorf("line %d: %s appears twice", i+1, key)
		}
		group[key] = unescape(strings.TrimSpace(value))
	}
	return kf, nil
}

// unescape undoes a key file's escapes: \s \n \t \r \\.
func unescape(v string) string {
	if !strings.Contains(v, `\`) {
		return v
	}
	var sb strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i == len(v)-1 {
			sb.WriteByte(v[i])
			continue
		}
		i++
		switch v[i] {
		case 's':
			sb.WriteByte(' ')
		case 'n':
			sb.WriteByte('\n')
		case 't':
			sb.WriteByte('\t')
		case 'r':
			sb.WriteByte('\r')
		default:
			sb.WriteByte(v[i])
		}
	}
	return sb.String()
}

// ParseRepoFile reads a .flatpakrepo file.
func ParseRepoFile(b []byte) (RepoFile, error) {
	kf, err := parseKeyFile(b)
	if err != nil {
		return RepoFile{}, fmt.Errorf("not a .flatpakrepo file: %w", err)
	}
	g, ok := kf["Flatpak Repo"]
	if !ok {
		if _, ref := kf["Flatpak Ref"]; ref {
			return RepoFile{}, errors.New("this is a .flatpakref file (an app), not a .flatpakrepo file (a repository)")
		}
		return RepoFile{}, errors.New("not a .flatpakrepo file: it has no [Flatpak Repo] group")
	}
	return repoFrom(g, false)
}

// ParseRefFile reads a .flatpakref file.
func ParseRefFile(b []byte) (RefFile, error) {
	kf, err := parseKeyFile(b)
	if err != nil {
		return RefFile{}, fmt.Errorf("not a .flatpakref file: %w", err)
	}
	g, ok := kf["Flatpak Ref"]
	if !ok {
		if _, repo := kf["Flatpak Repo"]; repo {
			return RefFile{}, errors.New("this is a .flatpakrepo file (a repository), not a .flatpakref file (an app)")
		}
		return RefFile{}, errors.New("not a .flatpakref file: it has no [Flatpak Ref] group")
	}
	if strings.EqualFold(g["IsRuntime"], "true") {
		return RefFile{}, errors.New("the file describes a runtime, not an app; uas installs apps")
	}
	ref := RefFile{AppID: g["Name"], Branch: g["Branch"], Title: cleanText(g["Title"], 100)}
	if !ValidAppID(ref.AppID) {
		return RefFile{}, fmt.Errorf("the file's app ID %q isn't a Flatpak app ID", truncateRunes(ref.AppID, 80))
	}
	if ref.Branch == "" {
		ref.Branch = "master" // what Flatpak assumes
	}
	if !branchPattern.MatchString(ref.Branch) || len(ref.Branch) > 64 {
		return RefFile{}, fmt.Errorf("the file's branch %q isn't a Flatpak branch", truncateRunes(ref.Branch, 80))
	}
	if ref.Repo, err = repoFrom(g, true); err != nil {
		return RefFile{}, err
	}
	if rr := g["RuntimeRepo"]; rr != "" {
		if ref.RuntimeRepo, err = httpsURL(rr); err != nil {
			return RefFile{}, fmt.Errorf("the file's runtime repository: %w", err)
		}
	}
	return ref, nil
}

// repoFrom reads the repository fields that .flatpakrepo and .flatpakref files share.
func repoFrom(g map[string]string, ref bool) (RepoFile, error) {
	var r RepoFile
	var err error
	if r.URL, err = httpsURL(g["Url"]); err != nil {
		return RepoFile{}, fmt.Errorf("the repository's address: %w", err)
	}
	key := g["GPGKey"]
	if key == "" {
		return RepoFile{}, errors.New("the file has no signing key (GPGKey), so Flatpak couldn't check what it " +
			"downloads; uas only adds repositories that sign their apps")
	}
	if r.GPGKey, err = decodeKey(key); err != nil {
		return RepoFile{}, err
	}
	if !ref {
		r.Title = cleanText(g["Title"], 100)
	}
	r.Comment = cleanText(g["Comment"], 300)
	r.Description = cleanText(g["Description"], 2000)
	if h, err := httpsURL(g["Homepage"]); err == nil {
		r.Homepage = h
	}
	if ic, err := httpsURL(g["Icon"]); err == nil {
		r.Icon = ic
	}
	if n := g["SuggestRemoteName"]; ValidRemoteName(n) {
		r.SuggestedName = n
	}
	return r, nil
}

// decodeKey reads a GPGKey value: base64 of OpenPGP packets, the first a public key.
func decodeKey(s string) ([]byte, error) {
	s = strings.Join(strings.Fields(s), "")
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("the file's signing key (GPGKey) isn't base64")
	}
	if len(b) < 32 || len(b) > 64<<10 {
		return nil, errors.New("the file's signing key (GPGKey) is not an OpenPGP key")
	}
	// The first packet's tag: 6 is a public key, in either the old format (0b10tttt__) or the new (0b11tttttt).
	tag := -1
	switch {
	case b[0]&0xC0 == 0xC0:
		tag = int(b[0] & 0x3F)
	case b[0]&0xC0 == 0x80:
		tag = int(b[0]>>2) & 0x0F
	}
	if tag != 6 {
		return nil, errors.New("the file's signing key (GPGKey) is not an OpenPGP public key")
	}
	return b, nil
}

// httpsURL checks that s is an https URL with a host and nothing in it that could be read as more than a
// URL, and returns it.
func httpsURL(s string) (string, error) {
	if s == "" {
		return "", errors.New("missing")
	}
	if len(s) > 2048 || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("%q is not a web address", truncateRunes(s, 80))
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%q is not a web address", truncateRunes(s, 80))
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("%s is not an https address; uas only uses repositories over https", truncateRunes(s, 80))
	}
	if u.User != nil {
		return "", fmt.Errorf("%s has a user name in it", truncateRunes(s, 80))
	}
	return s, nil
}

// IsFlathubURL reports whether u is Flathub's repository or its .flatpakrepo file.
func IsFlathubURL(u string) bool {
	u = strings.TrimSuffix(strings.ToLower(u), "/")
	return u == "https://dl.flathub.org/repo" || u == strings.ToLower(FlathubRepoFile) ||
		u == "https://flathub.org/repo" || u == "https://flathub.org/repo/flathub.flatpakrepo"
}

// SameURL reports whether two repository addresses are the same, ignoring a trailing slash and the case of
// the scheme and host.
func SameURL(a, b string) bool {
	norm := func(s string) string {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		return strings.TrimSuffix(u.String(), "/")
	}
	return norm(a) == norm(b)
}

// cleanText keeps a description field to one line of printable text, at most n characters.
func cleanText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r) || r == '‮' || r == '‭' || r == '⁦' || r == '⁧' ||
			r == '⁨' || r == '⁩':
			return -1
		}
		return r
	}, s)
	return truncateRunes(strings.Join(strings.Fields(s), " "), n)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Encode writes the repository as a .flatpakrepo file with only the checked fields, for flatpak remote-add.
func (r RepoFile) Encode() []byte {
	var b bytes.Buffer
	b.WriteString("[Flatpak Repo]\n")
	put := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	put("Title", r.Title)
	put("Url", r.URL)
	put("Homepage", r.Homepage)
	put("Comment", r.Comment)
	put("Description", r.Description)
	put("Icon", r.Icon)
	put("GPGKey", base64.StdEncoding.EncodeToString(r.GPGKey))
	return b.Bytes()
}

// SuggestName picks a remote name for a repository: the one its file suggests, else one made from the file's
// name ("ladybird" for ladybird.flatpakrepo) or its title. It is "" when none of them makes a valid name.
func SuggestName(r RepoFile, fileName string) string {
	if r.SuggestedName != "" {
		return r.SuggestedName
	}
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(fileName), ".flatpakrepo"), ".flatpakref")
	for _, c := range []string{base, r.Title} {
		name := strings.Trim(strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
				return r
			case r >= 'A' && r <= 'Z':
				return unicode.ToLower(r)
			case r == ' ':
				return '-'
			}
			return -1
		}, c), "-_.")
		if ValidRemoteName(name) {
			return name
		}
	}
	return ""
}

// ReadKeyFile reads a .flatpakrepo or .flatpakref file from disk, refusing anything larger than one could be.
func ReadKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxKeyFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxKeyFile {
		return nil, fmt.Errorf("%s is too large to be a Flatpak description", filepath.Base(path))
	}
	return b, nil
}
