// Package paths finds the user's home folder and expands a leading ~ the way a shell (and
// Python's Path.expanduser, which alchemica's first version used) does.
package paths

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// Home is the user's home folder: $HOME (%USERPROFILE% on Windows), or the account's own when
// that isn't set, as for a service started without it.
func Home() (string, error) {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// Expand is ExpandUser, but a ~ it can't expand is an error, as it was for Python's
// Path.expanduser: "~typo/data" must not become a folder named ~typo in whatever folder
// alchemica was started from.
func Expand(p string) (string, error) {
	out := ExpandUser(p)
	if !strings.HasPrefix(out, "~") {
		return out, nil
	}
	name := out[1:]
	if end := strings.IndexAny(name, `/`+string(filepath.Separator)); end >= 0 {
		name = name[:end]
	}
	if name == "" {
		return "", fmt.Errorf("%s: there's no telling where the home folder is (HOME isn't set)", p)
	}
	return "", fmt.Errorf("%s: there's no user %q", p, name)
}

// ExpandUser replaces a leading "~" or "~name" with that user's home folder: "~/x", "~", and on
// Windows "~\x". Anything else, or a user that doesn't exist, comes back unchanged.
func ExpandUser(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	end := strings.IndexAny(p, `/`+string(filepath.Separator))
	if end < 0 {
		end = len(p)
	}
	var home string
	if name := p[1:end]; name == "" {
		h, err := Home()
		if err != nil {
			return p
		}
		home = h
	} else {
		u, err := user.Lookup(name)
		if err != nil {
			return p
		}
		home = u.HomeDir
	}
	out := strings.TrimRight(home, `/`+string(filepath.Separator)) + p[end:]
	if out == "" {
		return string(filepath.Separator)
	}
	return out
}
