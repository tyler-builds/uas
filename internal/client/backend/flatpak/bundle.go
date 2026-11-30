package flatpak

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/tyler-builds/uas/internal/client/backend"
)

// bundleRefPattern finds the ref a Flatpak bundle installs, which its header spells out near the start:
// app/org.example.App/x86_64/stable.
var bundleRefPattern = regexp.MustCompile(`app/[A-Za-z][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+)+/(?:x86_64|aarch64)/[A-Za-z0-9][A-Za-z0-9._-]*`)

// bundleHeader is how much of a bundle is searched for its ref.
const bundleHeader = 64 << 10

// ValidBundleRef reports whether ref is an app ref as a bundle's header gives it.
func ValidBundleRef(ref string) bool {
	return bundleRefPattern.MatchString(ref) && bundleRefPattern.FindString(ref) == ref
}

// BundleRef reads the ref of the app a Flatpak bundle file installs.
func BundleRef(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, bundleHeader)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	ref := bundleRefPattern.Find(head[:n])
	if ref == nil {
		return "", errors.New("not a Flatpak bundle: no app ref in its header")
	}
	return string(ref), nil
}

// InstallBundle installs a Flatpak bundle file the user picked into the installation of scope, with Flathub
// added there first for the app's runtime. A bundle names no repository uas reads, so the app gets no
// updates unless the bundle itself names a repository Flatpak updates it from.
func (b *Backend) InstallBundle(ctx context.Context, path, scope string, progress func(backend.Progress)) (string, error) {
	flag, err := scopeFlag(scope)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	ref, err := BundleRef(abs)
	if err != nil {
		return "", err
	}
	if arch := b.arch(); arch != "" && FlatpakArch(ref) != arch {
		return "", fmt.Errorf("the bundle is for %s, and this computer is %s", FlatpakArch(ref), arch)
	}
	if err := b.ensureFlathub(ctx, flag, progress); err != nil {
		return "", err
	}
	report(progress, "Installing "+ref)
	if err := b.runWithProgress(ctx, []string{"install", flag, "--noninteractive", "--bundle", "--", abs},
		progress); err != nil {
		return "", err
	}
	return ref, nil
}

// FlatpakArch is the architecture in a ref: "x86_64" of "app/org.example.App/x86_64/stable".
func FlatpakArch(ref string) string {
	if m := refPattern.FindStringSubmatch(ref); m != nil {
		return m[1]
	}
	return ""
}
