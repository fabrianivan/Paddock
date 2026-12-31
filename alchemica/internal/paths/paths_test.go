package paths

import (
	"os/user"
	"path/filepath"
	"runtime"
	"testing"
)

func TestExpandUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sep := string(filepath.Separator)
	cases := map[string]string{
		"~":                  home,
		"~/.alchemica":       home + "/.alchemica",
		"~/a/../b":           home + "/a/../b", // left as written, like Python
		"/srv/alchemica":     "/srv/alchemica",
		"relative/~/x":       "relative/~/x",
		"":                   "",
		"~no-such-user-x9/y": "~no-such-user-x9/y",
	}
	if runtime.GOOS == "windows" {
		cases[`~\.alchemica`] = home + sep + ".alchemica"
	}
	for in, want := range cases {
		if got := ExpandUser(in); got != want {
			t.Errorf("ExpandUser(%q) = %q, want %q", in, got, want)
		}
	}
	if me, err := user.Current(); err == nil && me.Username != "" && runtime.GOOS != "windows" {
		if got := ExpandUser("~" + me.Username + "/x"); got != filepath.Clean(me.HomeDir)+"/x" {
			t.Errorf("~%s/x = %q", me.Username, got)
		}
	}
}

// A service started without HOME still finds the account's home folder.
func TestHomeWithoutHOME(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("HOME isn't how Windows finds the home folder")
	}
	t.Setenv("HOME", "")
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	if got, err := Home(); err != nil || got != me.HomeDir {
		t.Errorf("Home() = %q %v, want %q", got, err, me.HomeDir)
	}
	if got := ExpandUser("~/.alchemica"); got != me.HomeDir+"/.alchemica" {
		t.Errorf("ExpandUser without HOME = %q", got)
	}
}
