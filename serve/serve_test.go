package serve

import (
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	mfest "github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/static"
)

func testManifest(ipxe bool) *mfest.Manifest {
	return &mfest.Manifest{
		ID:       "m1",
		Hostname: "host1",
		Ipxe:     ipxe,
		Mounts: []mfest.Mount{
			{Path: "/script", Content: "host={{ .Manifest.Hostname }} from={{ .RemoteIP }} to={{ .LocalIP }} http={{ .HttpBaseUrl }} api={{ .ApiBaseUrl }} syslog={{ .SyslogHost }}"},
			{Path: "/ipxe.efi", Content: "shadowed by the bundled binary when ipxe is on"},
			{Path: "/both", Content: "content wins", Proxy: "http://upstream/", LocalDir: "files"},
			{Path: "/proxy-dir", Proxy: "http://upstream/p", LocalDir: "files"},
			{Path: "/up-exact", Proxy: "http://upstream/one/file?x=1"},
			{Path: "/bad-proxy", Proxy: "http://[::1"},
			{Path: "/escape/../../secret", LocalDir: "files"},
			{Path: "/bad", Content: "{{ .Nope"},
			{Path: "/up", PathIsPrefix: true, Proxy: "http://upstream/base/", AppendSuffix: true},
			{Path: "/files", PathIsPrefix: true, LocalDir: "files", AppendSuffix: true},
			{Path: "/empty"},
		},
	}
}

func testRequest(path string) Request {
	return Request{
		Path:        path,
		LocalIP:     net.ParseIP("10.0.0.1"),
		RemoteIP:    net.ParseIP("10.0.0.2"),
		HttpBaseUrl: &url.URL{Scheme: "http", Host: "10.0.0.1:8080"},
		ApiBaseUrl:  &url.URL{Scheme: "http", Host: "10.0.0.1:8081"},
		SyslogHost:  "10.0.0.1:514",
	}
}

func readAll(t *testing.T, f *File) string {
	t.Helper()
	defer f.Body.Close()
	b, err := io.ReadAll(f.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestResolveStatic(t *testing.T) {
	want, _ := static.Files.ReadFile("undionly.kpxe")
	for _, path := range []string{"undionly.kpxe", "/undionly.kpxe"} {
		f, err := Resolve(testManifest(true), "", testRequest(path))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if f.Kind != KindStatic || f.Name != "undionly.kpxe" || f.Size != int64(len(want)) || readAll(t, f) != string(want) {
			t.Errorf("%s: got kind %s size %d", path, f.Kind, f.Size)
		}
	}
	if _, err := Resolve(testManifest(false), "", testRequest("undionly.kpxe")); !errors.Is(err, ErrNotFound) {
		t.Errorf("without ipxe: err = %v, want ErrNotFound", err)
	}
}

func TestResolveContent(t *testing.T) {
	f, err := Resolve(testManifest(false), "", testRequest("script"))
	if err != nil {
		t.Fatal(err)
	}
	want := "host=host1 from=10.0.0.2 to=10.0.0.1 http=http://10.0.0.1:8080 api=http://10.0.0.1:8081 syslog=10.0.0.1:514"
	if got := readAll(t, f); f.Kind != KindContent || got != want || f.Size != int64(len(want)) || f.Name != "/script" {
		t.Errorf("got %s %q size %d", f.Kind, got, f.Size)
	}

	_, err = Resolve(testManifest(false), "", testRequest("/bad"))
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
		t.Errorf("bad template: err = %v, want a server error", err)
	}
}

func TestResolveProxy(t *testing.T) {
	for path, want := range map[string]string{
		"/up/a b/c":    "http://upstream/base/a%20b/c",
		"/up":          "http://upstream/base/", // mount root keeps the target's trailing slash
		"/up/":         "http://upstream/base/",
		"/up/d/":       "http://upstream/base/d/",
		"/up/100%/x?y": "http://upstream/base/100%25/x%3Fy",
		"/up-exact":    "http://upstream/one/file?x=1", // no appendSuffix: target verbatim, query kept
	} {
		f, err := Resolve(testManifest(false), "", testRequest(path))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if f.Kind != KindProxy || f.ProxyURL.String() != want {
			t.Errorf("%s: got %s %v, want %s", path, f.Kind, f.ProxyURL, want)
		}
	}

	_, err := Resolve(testManifest(false), "", testRequest("/bad-proxy"))
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
		t.Errorf("invalid proxy URL: err = %v, want a server error", err)
	}
}

func TestResolvePrecedence(t *testing.T) {
	// With ipxe on, the bundled binary wins over a mount of the same path;
	// other paths still reach the mounts.
	f, err := Resolve(testManifest(true), "", testRequest("/ipxe.efi"))
	if err != nil || f.Kind != KindStatic {
		t.Errorf("ipxe on: got %v, %v", f, err)
	}
	f, err = Resolve(testManifest(true), "", testRequest("/script"))
	if err != nil || f.Kind != KindContent {
		t.Errorf("ipxe on, mount path: got %v, %v", f, err)
	}
	f, err = Resolve(testManifest(false), "", testRequest("/ipxe.efi"))
	if err != nil || f.Kind != KindContent {
		t.Errorf("ipxe off: got %v, %v", f, err)
	}
	// content, then proxy, then localDir
	f, err = Resolve(testManifest(false), "", testRequest("/both"))
	if err != nil || f.Kind != KindContent || readAll(t, f) != "content wins" {
		t.Errorf("mount with several sources: got %v, %v", f, err)
	}
	f, err = Resolve(testManifest(false), "", testRequest("/proxy-dir"))
	if err != nil || f.Kind != KindProxy {
		t.Errorf("proxy and localDir: got %v, %v", f, err)
	}
}

func TestResolveLocalDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "files", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "files", "sub", "f.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := Resolve(testManifest(false), root, testRequest("/files/sub/f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != KindLocalDir || f.Size != 4 || readAll(t, f) != "data" || f.ModTime.IsZero() {
		t.Errorf("got %s size %d", f.Kind, f.Size)
	}

	for _, path := range []string{"/files/missing", "/files/sub", "/files/../../other", "/nomount",
		"/files/sub/f.txt/x", "/files/a\x00b"} {
		if f, err := Resolve(testManifest(false), root, testRequest(path)); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", path, err)
			if f != nil && f.Body != nil {
				f.Body.Close()
			}
		}
	}
}

func TestResolveForbidden(t *testing.T) {
	// A mount whose own path climbs out of its directory (no appendSuffix,
	// so the mount path itself is joined to localDir).
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Resolve(testManifest(false), root, testRequest("/escape/../../secret"))
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestResolveEmptyMount(t *testing.T) {
	_, err := Resolve(testManifest(false), "", testRequest("/empty"))
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want a server error", err)
	}
}

func TestResolveRelativeLocalDirWithoutRoot(t *testing.T) {
	m := &mfest.Manifest{Mounts: []mfest.Mount{{Path: "/f", PathIsPrefix: true, LocalDir: "files", AppendSuffix: true}}}
	if _, err := Resolve(m, "", testRequest("/f/x")); !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

// A template that changes .Manifest.Vars must not change the manifest it was
// given: the store shares that one with every other request.
func TestResolveContentMutatingTemplate(t *testing.T) {
	m := &mfest.Manifest{
		ID: "m1",
		Vars: map[string]interface{}{
			"n":    map[string]interface{}{"k": "orig"},
			"list": []interface{}{"a"},
		},
		Mounts: []mfest.Mount{{
			Path: "/t",
			Content: `{{ $_ := set .Manifest.Vars "seen" .RemoteIP.String }}` +
				`{{ $_ := set .Manifest.Vars.n "k" "changed" }}` +
				`{{ $_ := unset .Manifest.Vars "list" }}` +
				`{{ len .Manifest.Vars }}`,
		}},
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := Resolve(m, "", testRequest("/t"))
			if err != nil {
				t.Error(err)
				return
			}
			f.Body.Close()
		}()
	}
	wg.Wait()
	if _, ok := m.Vars["seen"]; ok {
		t.Error("template's set reached the manifest")
	}
	if m.Vars["n"].(map[string]interface{})["k"] != "orig" {
		t.Error("template's set on a nested map reached the manifest")
	}
	if _, ok := m.Vars["list"]; !ok {
		t.Error("template's unset reached the manifest")
	}
}
