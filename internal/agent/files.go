package agent

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxFileWriteBytes = 8 << 20

type fileEntry struct {
	Name        string `json:"name"`
	IsDir       bool   `json:"isDir"`
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
}

// validPathElement reports whether s can be used as a single directory name
// under the volumes (or logs) directory: a namespace or a volume/pod name.
// Anything that could be interpreted as more than one path element, or as
// a reference to the parent directory, is rejected outright, so the
// identity part of a request can never move the base directory itself.
func validPathElement(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 253 {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00")
}

// volumeRelPath turns the user-supplied path of a file inside a volume into
// the relative form os.Root expects. A leading slash is accepted and
// treated as the volume's root, matching what the dashboard sends.
func volumeRelPath(p string) string {
	p = strings.TrimLeft(filepath.ToSlash(p), "/")
	if p == "" {
		return "."
	}
	return filepath.FromSlash(p)
}

// openVolume opens the directory of the namespace/name volume as an
// os.Root. Every file operation then goes through that root, which refuses
// any path that would resolve outside of it — including through a symlink
// planted by the container that mounts the volume, which a purely lexical
// check like filepath.Rel cannot catch (and the agent runs as root).
func openVolume(volumesDir, namespace, name string) (*os.Root, error) {
	if !validPathElement(namespace) || !validPathElement(name) {
		return nil, errInvalidVolume
	}
	if err := os.MkdirAll(volumesDir, 0o755); err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(volumesDir)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	rel := filepath.Join(namespace, name)
	if err := base.MkdirAll(rel, 0o755); err != nil {
		return nil, err
	}
	return base.OpenRoot(rel)
}

var errInvalidVolume = errors.New("invalid namespace/name")

// writeFSError maps a filesystem error to an HTTP status: 404 for a missing
// file, 400 for a path os.Root refused (escape attempt), 500 otherwise.
func writeFSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errInvalidVolume):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "file not found", http.StatusNotFound)
	case isPathEscape(err):
		http.Error(w, "invalid path", http.StatusBadRequest)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// isPathEscape reports whether err is os.Root refusing a path that leaves
// the root. The error is not exported, so match on its message.
func isPathEscape(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

func NewFilesHandler(volumesDir string) http.Handler {
	mux := http.NewServeMux()

	// withVolume opens the requested volume and, when needsPath is set,
	// insists on a non-empty file path, so each handler below only deals
	// with an already-validated root and relative path.
	withVolume := func(needsPath bool, fn func(w http.ResponseWriter, r *http.Request, root *os.Root, rel string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			rel := volumeRelPath(q.Get("path"))
			if needsPath && rel == "." {
				http.Error(w, "invalid namespace/name/path", http.StatusBadRequest)
				return
			}
			root, err := openVolume(volumesDir, q.Get("namespace"), q.Get("name"))
			if err != nil {
				writeFSError(w, err)
				return
			}
			defer root.Close()
			fn(w, r, root, rel)
		}
	}

	mux.HandleFunc("/files/list", withVolume(false, func(w http.ResponseWriter, r *http.Request, root *os.Root, rel string) {
		dir, err := root.Open(rel)
		if err != nil {
			writeFSError(w, err)
			return
		}
		defer dir.Close()
		entries, err := dir.ReadDir(-1)
		if err != nil {
			writeFSError(w, err)
			return
		}
		out := make([]fileEntry, 0, len(entries))
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, fileEntry{
				Name:        e.Name(),
				IsDir:       e.IsDir(),
				Size:        info.Size(),
				ModTimeUnix: info.ModTime().Unix(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out) //nolint:errcheck
	}))

	mux.HandleFunc("/files/read", withVolume(true, func(w http.ResponseWriter, r *http.Request, root *os.Root, rel string) {
		b, err := root.ReadFile(rel)
		if err != nil {
			writeFSError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(b) //nolint:errcheck
	}))

	mux.HandleFunc("/files/write", withVolume(true, func(w http.ResponseWriter, r *http.Request, root *os.Root, rel string) {
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxFileWriteBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(body) > maxFileWriteBytes {
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
			return
		}
		if parent := filepath.Dir(rel); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				writeFSError(w, err)
				return
			}
		}
		if err := root.WriteFile(rel, body, 0o644); err != nil {
			writeFSError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	mux.HandleFunc("/files/delete", withVolume(true, func(w http.ResponseWriter, r *http.Request, root *os.Root, rel string) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Lstat, not Stat: deleting a symlink removes the link itself, and
		// must not be refused (or followed) because of where it points.
		info, err := root.Lstat(rel)
		if err != nil {
			writeFSError(w, err)
			return
		}
		if info.IsDir() {
			http.Error(w, "cannot delete a directory", http.StatusBadRequest)
			return
		}
		if err := root.Remove(rel); err != nil {
			writeFSError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	return mux
}

// StartFilesServer serves the volume files API on addr. With a non-nil
// tlsConfig (the production path, see identity.SVID.MTLSServerConfig) it
// only accepts mutually authenticated TLS connections; nil serves plain
// HTTP and exists for tests only.
func StartFilesServer(addr, volumesDir string, tlsConfig *tls.Config) error {
	return serveHTTP(addr, NewFilesHandler(volumesDir), tlsConfig)
}

func serveHTTP(addr string, h http.Handler, tlsConfig *tls.Config) error {
	srv := &http.Server{Addr: addr, Handler: h, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
	var err error
	if tlsConfig != nil {
		err = srv.ListenAndServeTLS("", "")
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
