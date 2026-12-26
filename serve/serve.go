// Package serve resolves a file request from a booting machine against its
// manifest: the bundled iPXE binaries, then the manifest's mounts. The TFTP and
// HTTP servers share it so that both serve exactly the same thing for the same
// path, and only differ in how they put the result on the wire.
package serve

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"text/template"
	"time"

	mfest "github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/static"
	"github.com/Masterminds/sprig/v3"
)

// Kind says where a resolved file comes from.
type Kind string

const (
	KindStatic   Kind = "static"   // bundled iPXE binary
	KindContent  Kind = "content"  // rendered mount.content template
	KindProxy    Kind = "proxy"    // mount.proxy upstream, fetched by the caller
	KindLocalDir Kind = "localDir" // file under mount.localDir
)

var (
	// ErrNotFound: no mount matches, or the file does not exist.
	ErrNotFound = errors.New("not found")
	// ErrForbidden: the path resolves outside the mount's directory.
	ErrForbidden = errors.New("path outside mount")
)

// Request describes a file request. The URL fields are what the content
// template sees, and differ by protocol: HTTP reuses the Host header the client
// sent, TFTP builds them from the address the request arrived on.
type Request struct {
	Path        string
	LocalIP     net.IP
	RemoteIP    net.IP
	HttpBaseUrl *url.URL
	ApiBaseUrl  *url.URL
	SyslogHost  string
}

// File is a resolved request. For KindProxy, ProxyURL is set and the caller
// fetches it; for every other kind Body holds the content and must be closed.
type File struct {
	Kind  Kind
	Mount mfest.Mount // zero for KindStatic

	Body    io.ReadSeekCloser
	Name    string
	Size    int64
	ModTime time.Time

	ProxyURL *url.URL
}

// Resolve finds what to serve for req on manifest m: a bundled iPXE binary if
// m.Ipxe and the path names one, else the best mount. A mount that sets more
// than one source uses content first, then proxy, then localDir.
// rootPath is the base for
// relative mount.localDir paths. Errors wrap ErrNotFound or ErrForbidden when
// the client asked for something that isn't there or isn't allowed; any other
// error is a server-side problem (bad template, unreadable file).
func Resolve(m *mfest.Manifest, rootPath string, req Request) (*File, error) {
	if m.Ipxe {
		if f, err := openStatic(req.Path); err == nil {
			return f, nil
		}
	}

	mount, err := m.GetMount(req.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
	}

	switch {
	case mount.Content != "":
		buf, err := render(mount, m, req)
		if err != nil {
			return nil, err
		}
		return &File{
			Kind:  KindContent,
			Mount: mount,
			Body:  nopCloser{bytes.NewReader(buf)},
			Name:  mount.Path,
			Size:  int64(len(buf)),
		}, nil

	case mount.Proxy != "":
		u, err := mount.ProxyURL(req.Path)
		if err != nil {
			return nil, fmt.Errorf("mount %s: invalid proxy URL: %w", mount.Path, err)
		}
		return &File{Kind: KindProxy, Mount: mount, ProxyURL: u}, nil

	case mount.LocalDir != "":
		if rootPath == "" && !filepath.IsAbs(mount.LocalDir) {
			// Validation refuses this, but a stored manifest or profile is
			// not validated again when read back: never serve from the CWD.
			return nil, fmt.Errorf("%w: localDir %q is relative and no root is set", ErrForbidden, mount.LocalDir)
		}
		path := mount.HostPath(rootPath, req.Path)
		if !mount.ValidateHostPath(rootPath, path) {
			return nil, fmt.Errorf("%w: %q", ErrForbidden, path)
		}
		f, err := os.Open(path)
		if isClientPathError(err) {
			return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
		} else if err != nil {
			return nil, err
		}
		stat, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if stat.IsDir() {
			f.Close()
			return nil, fmt.Errorf("%w: %q is a directory", ErrNotFound, path)
		}
		return &File{
			Kind:    KindLocalDir,
			Mount:   mount,
			Body:    f,
			Name:    stat.Name(),
			Size:    stat.Size(),
			ModTime: stat.ModTime(),
		}, nil

	default:
		return nil, fmt.Errorf("mount %s has none of content, proxy or localDir", mount.Path)
	}
}

// isClientPathError reports whether opening a requested path failed because
// of the path itself (missing, a file used as a directory, malformed) rather
// than a server-side problem such as permissions.
func isClientPathError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.EINVAL)
}

func openStatic(path string) (*File, error) {
	name := strings.TrimLeft(path, "/")
	b, err := static.Files.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return &File{
		Kind: KindStatic,
		Body: nopCloser{bytes.NewReader(b)},
		Name: name,
		Size: int64(len(b)),
	}, nil
}

func render(mount mfest.Mount, m *mfest.Manifest, req Request) ([]byte, error) {
	tmpl, err := template.New(mount.Path).Funcs(sprig.TxtFuncMap()).Parse(mount.Content)
	if err != nil {
		return nil, fmt.Errorf("mount %s: parsing content template: %w", mount.Path, err)
	}
	buf := new(bytes.Buffer)
	err = tmpl.Execute(buf, mfest.ContentContext{
		LocalIP:     req.LocalIP,
		RemoteIP:    req.RemoteIP,
		HttpBaseUrl: req.HttpBaseUrl,
		ApiBaseUrl:  req.ApiBaseUrl,
		SyslogHost:  req.SyslogHost,
		// m is the store's, shared with every other request: the template
		// gets its own copy to change.
		Manifest: m.Clone(),
	})
	if err != nil {
		return nil, fmt.Errorf("mount %s: executing content template: %w", mount.Path, err)
	}
	return buf.Bytes(), nil
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }
