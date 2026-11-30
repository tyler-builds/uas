package flatpak

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

// testKey is a made-up OpenPGP public key packet: an old-format tag 6 header, then filler. Parsing only
// checks the packet type; Flatpak checks the key itself.
var testKey = append([]byte{0x98, 0x33, 0x04}, bytes.Repeat([]byte{0x42}, 60)...)

var testKeyB64 = base64.StdEncoding.EncodeToString(testKey)

func refFile(extra string) []byte {
	return []byte("[Flatpak Ref]\nName=org.example.Browser\nBranch=stable\nTitle=Example Browser\n" +
		"Url=https://flatpak.example.org/repo/\nRuntimeRepo=https://dl.flathub.org/repo/flathub.flatpakrepo\n" +
		"Homepage=https://example.org\nIsRuntime=false\nSuggestRemoteName=example\nGPGKey=" + testKeyB64 + "\n" + extra)
}

func TestParseRefFile(t *testing.T) {
	ref, err := ParseRefFile(refFile("Title[de]=Beispiel\n# a comment\n"))
	if err != nil {
		t.Fatal(err)
	}
	if ref.AppID != "org.example.Browser" || ref.Branch != "stable" || ref.Title != "Example Browser" {
		t.Errorf("ref = %+v", ref)
	}
	if ref.Repo.URL != "https://flatpak.example.org/repo/" || !bytes.Equal(ref.Repo.GPGKey, testKey) ||
		ref.Repo.SuggestedName != "example" || ref.Repo.Homepage != "https://example.org" {
		t.Errorf("repo = %+v", ref.Repo)
	}
	if !ref.RuntimeFromFlathub() {
		t.Error("the runtime should come from Flathub")
	}
	if got := ref.Ref("x86_64"); got != "app/org.example.Browser/x86_64/stable" {
		t.Errorf("Ref = %q", got)
	}
}

func TestParseRefFileRefuses(t *testing.T) {
	good := string(refFile(""))
	for name, text := range map[string]string{
		"no key":          strings.Replace(good, "GPGKey="+testKeyB64+"\n", "", 1),
		"http":            strings.Replace(good, "Url=https://", "Url=http://", 1),
		"file url":        strings.Replace(good, "Url=https://flatpak.example.org/repo/", "Url=file:///tmp/repo", 1),
		"user in url":     strings.Replace(good, "Url=https://", "Url=https://me:pw@", 1),
		"space in url":    strings.Replace(good, "repo/\n", "repo/ --no-gpg-verify\n", 1),
		"escaped newline": strings.Replace(good, "repo/\n", `repo/\n--no-gpg-verify`+"\n", 1),
		"runtime":         strings.Replace(good, "IsRuntime=false", "IsRuntime=true", 1),
		"option as name":  strings.Replace(good, "Name=org.example.Browser", "Name=--system", 1),
		"one-part name":   strings.Replace(good, "Name=org.example.Browser", "Name=browser", 1),
		"bad branch":      strings.Replace(good, "Branch=stable", "Branch=../stable", 1),
		"not a key":       strings.Replace(good, testKeyB64, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 40)), 1),
		"not base64":      strings.Replace(good, testKeyB64, "@@@@", 1),
		"repeated key":    good + "Url=https://evil.example/repo/\n",
		"repo file":       strings.Replace(good, "[Flatpak Ref]", "[Flatpak Repo]", 1),
		"not text":        good + "\xff\xfe\n",
		"stray line":      good + "just words\n",
		"http runtime":    strings.Replace(good, "RuntimeRepo=https://", "RuntimeRepo=http://", 1),
	} {
		if _, err := ParseRefFile([]byte(text)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if _, err := ParseRefFile(bytes.Repeat([]byte("#"), MaxKeyFile+1)); err == nil {
		t.Error("an oversized file parsed")
	}
}

func TestParseRepoFileAndEncode(t *testing.T) {
	text := "[Flatpak Repo]\nTitle=Example\\sApps\u202e\nUrl=https://flatpak.example.org/repo/\n" +
		"Comment=Apps\\nfrom Example\nHomepage=javascript:alert(1)\nIcon=https://flatpak.example.org/logo.svg\n" +
		"Filter=/etc/passwd\nNoGPGVerify=true\nAuthenticatorName=org.evil.Auth\nGPGKey=" + testKeyB64 + "\n"
	r, err := ParseRepoFile([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if r.Title != "Example Apps" || r.Comment != "Apps from Example" || r.Homepage != "" ||
		r.Icon != "https://flatpak.example.org/logo.svg" {
		t.Errorf("repo = %+v", r)
	}
	enc := string(r.Encode())
	for _, bad := range []string{"Filter", "NoGPGVerify", "Authenticator", "javascript", "\u202e"} {
		if strings.Contains(enc, bad) {
			t.Errorf("encoded file has %q:\n%s", bad, enc)
		}
	}
	again, err := ParseRepoFile([]byte(enc))
	if err != nil {
		t.Fatal(err)
	}
	if again.URL != r.URL || again.Title != r.Title || !bytes.Equal(again.GPGKey, testKey) {
		t.Errorf("round trip = %+v", again)
	}
	if _, err := ParseRepoFile(refFile("")); err == nil || !strings.Contains(err.Error(), ".flatpakref") {
		t.Errorf("a ref file as a repo file: %v", err)
	}
}

func TestSuggestName(t *testing.T) {
	for _, tc := range []struct {
		r    RepoFile
		file string
		want string
	}{
		{RepoFile{SuggestedName: "ladybird"}, "x.flatpakrepo", "ladybird"},
		{RepoFile{Title: "Example Apps"}, "example-beta.flatpakrepo", "example-beta"},
		{RepoFile{Title: "Example Apps"}, "", "example-apps"},
		{RepoFile{Title: "!!!"}, "@@.flatpakrepo", ""},
	} {
		if got := SuggestName(tc.r, tc.file); got != tc.want {
			t.Errorf("SuggestName(%+v, %q) = %q, want %q", tc.r, tc.file, got, tc.want)
		}
	}
}

func TestURLs(t *testing.T) {
	if !IsFlathubURL("https://dl.flathub.org/repo/") || !IsFlathubURL(FlathubRepoFile) || IsFlathubURL("https://example.org/repo") {
		t.Error("IsFlathubURL")
	}
	if !SameURL("https://Flatpak.Example.org/repo/", "https://flatpak.example.org/repo") ||
		SameURL("https://example.org/a", "https://example.org/b") {
		t.Error("SameURL")
	}
}
