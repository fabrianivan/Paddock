// Package webapp carries the built web app (web/, a React app) inside the binary.
//
// `npm --prefix web run build:go` builds it into internal/webapp/dist, and `go build` embeds
// whatever is there. Set ALCHEMICA_WEB_DIR to serve a build from disk instead (handy while
// working on the web app).
package webapp

import (
	"embed"
	"io/fs"
	"os"
)

//go:embed all:dist
var embedded embed.FS

// FS returns the web app's files: index.html, login.html, assets/, icons/, sw.js, …
// Built reports whether a build is present (a fresh checkout has none until the web app is built).
func FS() (files fs.FS, built bool) {
	if dir := os.Getenv("ALCHEMICA_WEB_DIR"); dir != "" {
		files = diskFS(dir)
	} else {
		files, _ = fs.Sub(embedded, "dist")
	}
	_, err := fs.Stat(files, "index.html")
	return files, err == nil
}

// diskFS serves a build folder on disk as the Python version's static files did: the regular files
// and folders inside it, nothing else. A link that leads out of the folder is refused (os.Root), and
// so is anything that isn't a regular file or a folder: a named pipe would hold a request forever,
// and a device such as /dev/zero never ends. The folder is opened for each file, since a build may
// appear, or be replaced, while the server runs; a file stays readable after its root is closed.
type diskFS string

func (d diskFS) lookup(op, name string) (*os.Root, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	st, err := root.Stat(name) // follows links that stay inside, refuses ones that leave; doesn't open
	if err == nil && !st.Mode().IsRegular() && !st.IsDir() {
		err = fs.ErrNotExist
	}
	if err != nil {
		root.Close()
		return nil, &fs.PathError{Op: op, Path: name, Err: err}
	}
	return root, nil
}

// Open opens a regular file or folder inside the build folder.
func (d diskFS) Open(name string) (fs.File, error) {
	root, err := d.lookup("open", name)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(name)
}

// Stat describes a regular file or folder inside the build folder.
func (d diskFS) Stat(name string) (fs.FileInfo, error) {
	root, err := d.lookup("stat", name)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Stat(name)
}

// Embedded reports whether FS serves the files built into the binary, which can't change while
// it runs (a build served from disk can).
func Embedded() bool { return os.Getenv("ALCHEMICA_WEB_DIR") == "" }
