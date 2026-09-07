package projectkey

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"git@github.com:TurinAI/turin-v2.git":       "github.com/turinai/turin-v2",
		"https://github.com/TurinAI/turin-v2.git":   "github.com/turinai/turin-v2",
		"https://github.com/TurinAI/turin-v2/":      "github.com/turinai/turin-v2",
		"ssh://git@github.com:22/TurinAI/turin-v2":  "github.com/turinai/turin-v2",
		"git@gitlab.example.com:group/sub/repo.git": "gitlab.example.com/group/sub/repo",
		"https://user:tok@bitbucket.org/Owner/Repo": "bitbucket.org/owner/repo",
	}
	for in, want := range cases {
		got, err := NormalizeRemote(in)
		if err != nil || got != want {
			t.Errorf("%s: got %q err %v, want %q", in, got, err, want)
		}
	}
	if _, err := NormalizeRemote("nonsense"); err == nil {
		t.Error("expected error for unparsable url")
	}
}

func TestDecodeSlug(t *testing.T) {
	root := t.TempDir()
	dirs := []string{"Users/nico/turin-v2", "Users/nico/turin/v2", "Users/nico/Local Sites/site.app/public"}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Build slugs relative to the temp root, then prepend the root's slug.
	rootSlug := Slugify(root)
	cases := map[string]string{
		rootSlug + "-Users-nico-turin-v2":                    filepath.Join(root, "Users/nico/turin-v2"),
		rootSlug + "-Users-nico-Local-Sites-site-app-public": filepath.Join(root, "Users/nico/Local Sites/site.app/public"),
		rootSlug + "-Users-nico-missing":                     "",
	}
	for slug, want := range cases {
		if got := DecodeSlug(slug); got != want {
			t.Errorf("%s: got %q want %q", slug, got, want)
		}
	}
}

func TestLocalKey(t *testing.T) {
	if got := LocalKey("/Users/nico/My Project.v2"); got != "local/my-project-v2" {
		t.Errorf("got %q", got)
	}
}
