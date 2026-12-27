package store

import (
	"database/sql"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/manifest"
	_ "modernc.org/sqlite"
)

func testProfile(t *testing.T) manifest.Profile {
	t.Helper()
	p, err := manifest.ProfileFromYaml([]byte(`id: workers
domain: example.net
leaseDuration: 1h
dns: [10.0.0.53]
ipxe: true
bootFilename: boot.ipxe
pool:
  start: 192.168.1.100/24
  end: 192.168.1.102
mounts:
  - path: /boot.ipxe
    content: from profile
  - path: /common
    content: common
vars:
  role: worker
  zone: a
`), "/srv")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStore_Profiles(t *testing.T) {
	for _, b := range allBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			s := b.make(t)
			defer s.Close()

			m := testManifest(t, "host1", "192.168.1.10", "aa:bb:cc:dd:ee:ff")
			m.Profile = "workers"
			if err := s.PutManifest(m); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("manifest naming a missing profile: got %v", err)
			}
			if s.Find("host1") != nil {
				t.Fatal("rejected manifest was stored")
			}

			p := testProfile(t)
			if err := s.PutProfile(p); err != nil {
				t.Fatalf("PutProfile: %v", err)
			}
			if g := s.FindProfile("workers"); g == nil || g.Pool == nil || g.Pool.End.String() != "192.168.1.102" ||
				g.LeaseDuration != time.Hour || len(g.Mounts) != 2 {
				t.Fatalf("FindProfile: got %+v", g)
			}
			if all := s.GetAllProfiles(); len(all) != 1 || all["workers"] == nil {
				t.Fatalf("GetAllProfiles: got %v", all)
			}

			m.Mounts = []manifest.Mount{{Path: "/boot.ipxe", Content: "from manifest"}}
			m.Vars = map[string]interface{}{"zone": "b"}
			if err := s.PutManifest(m); err != nil {
				t.Fatalf("PutManifest: %v", err)
			}
			raw := s.Find("host1")
			if raw.Domain != "" || raw.Profile != "workers" {
				t.Fatalf("Find must return the manifest as stored: %+v", raw)
			}
			e := Effective(s, s.FindByMAC(net.HardwareAddr(m.MAC[0])))
			if e.Domain != "example.net" || !e.Ipxe || e.BootFilename != "boot.ipxe" || e.LeaseDuration != time.Hour ||
				len(e.DNS) != 1 || len(e.Mounts) != 2 || e.Mounts[0].Content != "from manifest" || e.Mounts[1].Path != "/common" ||
				e.Vars["role"] != "worker" || e.Vars["zone"] != "b" {
				t.Fatalf("Effective: got %+v", e)
			}

			if err := s.ForgetProfile("workers"); !errors.Is(err, ErrProfileInUse) {
				t.Fatalf("ForgetProfile in use: got %v", err)
			}
			if s.FindProfile("workers") == nil {
				t.Fatal("profile in use was removed")
			}

			// Profile changes apply to manifests at once.
			p.Domain = "changed.net"
			if err := s.PutProfile(p); err != nil {
				t.Fatal(err)
			}
			if e := Effective(s, s.Find("host1")); e.Domain != "changed.net" {
				t.Fatalf("after profile update: %q", e.Domain)
			}

			m.Profile = ""
			if err := s.PutManifest(m); err != nil {
				t.Fatal(err)
			}
			if err := s.ForgetProfile("workers"); err != nil {
				t.Fatalf("ForgetProfile: %v", err)
			}
			if s.FindProfile("workers") != nil {
				t.Fatal("profile not removed")
			}
			if err := s.ForgetProfile("workers"); err != nil {
				t.Fatalf("ForgetProfile of a missing profile: %v", err)
			}
		})
	}
}

func TestStore_PutProfileInvalid(t *testing.T) {
	for _, b := range allBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			s := b.make(t)
			defer s.Close()
			for _, p := range []manifest.Profile{
				{},
				{ID: "../x"},
				{ID: "p", Pool: &manifest.Pool{Start: ipWithMask("10.0.0.10", 24), End: net.ParseIP("10.0.1.1")}},
				{ID: "p", Pool: &manifest.Pool{Start: ipWithMask("10.0.0.10", 24), End: net.ParseIP("10.0.0.9")}},
				{ID: "p", Pool: &manifest.Pool{Start: ipWithMask("10.0.0.0", 24), End: net.ParseIP("10.0.0.9")}},    // network address
				{ID: "p", Pool: &manifest.Pool{Start: ipWithMask("10.0.0.10", 24), End: net.ParseIP("10.0.0.255")}}, // broadcast address
				{ID: "p", Pool: &manifest.Pool{Start: ipWithMask("0.0.0.0", 1), End: net.ParseIP("0.0.0.9")}},
			} {
				if err := s.PutProfile(p); !errors.Is(err, ErrInvalidManifest) {
					t.Errorf("PutProfile(%+v): got %v", p, err)
				}
			}
		})
	}
}

func TestNextFreeIP(t *testing.T) {
	s, _ := NewMemoryStore(Config{})
	p := testProfile(t)
	if err := s.PutProfile(p); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"192.168.1.100", "192.168.1.101", "192.168.1.102"} {
		ip, err := NextFreeIP(s, &p)
		if err != nil || ip.String() != want {
			t.Fatalf("step %d: got %v %v, want %s", i, ip, err, want)
		}
		m := testManifest(t, "h"+want, want, "aa:bb:cc:dd:ee:0"+string(rune('0'+i)))
		if err := s.PutManifest(m); err != nil {
			t.Fatal(err)
		}
	}
	if ip, err := NextFreeIP(s, &p); err == nil {
		t.Fatalf("pool used up: got %v", ip)
	}
	if _, err := NextFreeIP(s, &manifest.Profile{ID: "nopool"}); err == nil {
		t.Fatal("profile without pool: no error")
	}
}

func TestLoadFromDirectory_Profiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ProfilesDir), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("profiles/workers.yml", "id: workers\ndomain: example.net\n")
	write("host1.yml", "id: host1\nipv4: 192.168.1.10/24\nmac: [aa:bb:cc:dd:ee:ff]\nprofile: workers\n")
	write("host2.yml", "id: host2\nipv4: 192.168.1.11/24\nprofile: missing\n")

	for _, b := range allBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			s := b.make(t)
			defer s.Close()
			if err := s.LoadFromDirectory(dir, "/srv"); err != nil {
				t.Fatal(err)
			}
			if e := Effective(s, s.Find("host1")); e == nil || e.Domain != "example.net" {
				t.Fatalf("host1: %+v", e)
			}
			if s.Find("host2") != nil {
				t.Fatal("manifest naming a missing profile was loaded")
			}
		})
	}
}

func TestDiskStore_ProfilesPersist(t *testing.T) {
	dir := t.TempDir()
	s, err := NewDiskStore(Config{DiskPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutProfile(testProfile(t)); err != nil {
		t.Fatal(err)
	}
	m := testManifest(t, "host1", "192.168.1.10", "aa:bb:cc:dd:ee:ff")
	m.Profile = "workers"
	if err := s.PutManifest(m); err != nil {
		t.Fatal(err)
	}
	if err := s.PutProfile(manifest.Profile{ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetProfile("gone"); err != nil {
		t.Fatal(err)
	}

	s2, err := NewDiskStore(Config{DiskPath: dir, RootPath: "/srv"})
	if err != nil {
		t.Fatal(err)
	}
	if e := Effective(s2, s2.Find("host1")); e == nil || e.Domain != "example.net" || s2.FindProfile("gone") != nil {
		t.Fatalf("after restart: %+v, profiles %v", e, s2.GetAllProfiles())
	}
}

func TestSQLiteStore_MigratesOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t, "host1", "192.168.1.10", "aa:bb:cc:dd:ee:ff")
	blob, _ := encodeManifest(m)
	for _, q := range []string{
		`CREATE TABLE manifests (id TEXT PRIMARY KEY, data BLOB NOT NULL, ip_norm TEXT);`,
		`CREATE TABLE manifest_macs (mac TEXT NOT NULL, id TEXT NOT NULL REFERENCES manifests(id) ON DELETE CASCADE, PRIMARY KEY (mac, id));`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO manifests(id, data, ip_norm) VALUES(?,?,?);`, m.ID, blob, sqliteIPNorm(m.IPv4.IP)); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := NewSQLiteStore(Config{SQLitePath: path})
	if err != nil {
		t.Fatalf("opening a database from before profiles: %v", err)
	}
	defer s.Close()
	if s.Find("host1") == nil {
		t.Fatal("old manifest lost")
	}
	if err := s.PutProfile(manifest.Profile{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetProfile("p"); err != nil {
		t.Fatalf("old manifest must not count as a user: %v", err)
	}
}

func TestDiskStore_RestoresProfileWithRelativeLocalDir(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewDiskStore(Config{DiskPath: dir, RootPath: "/srv"})
	p, err := manifest.ProfileFromYaml([]byte("id: p\nmounts:\n  - path: /f\n    localDir: files\n"), "/srv")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutProfile(p); err != nil {
		t.Fatal(err)
	}
	m := testManifest(t, "h", "192.168.1.10", "aa:bb:cc:dd:ee:ff")
	m.Profile = "p"
	if err := s.PutManifest(m); err != nil {
		t.Fatal(err)
	}
	s2, err := NewDiskStore(Config{DiskPath: dir}) // restarted without --root
	if err != nil {
		t.Fatal(err)
	}
	if s2.FindProfile("p") == nil || s2.Find("h") == nil {
		t.Fatalf("lost on restore: profiles %v, manifest %v", s2.GetAllProfiles(), s2.Find("h"))
	}
}

func TestLoadFromDirectory_ProfilesNotADirectory(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ProfilesDir), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "h.yml"), []byte("id: h\nipv4: 192.168.1.10/24\n"), 0o644)
	s, _ := NewMemoryStore(Config{})
	if err := s.LoadFromDirectory(dir, "/srv"); err != nil {
		t.Fatalf("a file named profiles must not stop the import: %v", err)
	}
	if s.Find("h") == nil {
		t.Fatal("manifest not loaded")
	}
}

func TestDiskStore_RestoresProfileWithUnknownKey(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewDiskStore(Config{DiskPath: dir})
	if err := s.PutProfile(manifest.Profile{ID: "p", Domain: "d"}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(dir, ProfilesDir, "p.yml"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("futureField: 1\n")
	f.Close()
	s2, err := NewDiskStore(Config{DiskPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	if p := s2.FindProfile("p"); p == nil || p.Domain != "d" {
		t.Fatalf("profile with an unknown key lost on restore: %+v", p)
	}
}

func TestDiskStore_WritesLeaveNoTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewDiskStore(Config{DiskPath: dir})
	for i := 0; i < 3; i++ {
		if err := s.PutProfile(manifest.Profile{ID: "p"}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutManifest(testManifest(t, "h", "192.168.1.10", "aa:bb:cc:dd:ee:ff")); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{dir, filepath.Join(dir, ProfilesDir)} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if e.Type().IsRegular() && filepath.Ext(e.Name()) != ".yml" {
				t.Errorf("left behind: %s", filepath.Join(d, e.Name()))
			}
		}
		if fi, _ := os.Stat(filepath.Join(d, map[bool]string{true: "h.yml", false: "p.yml"}[d == dir])); fi == nil || fi.Mode().Perm() != 0o644&^umask {
			t.Errorf("file mode in %s: %v", d, fi)
		}
	}
}

func TestDiskStore_LongID(t *testing.T) {
	s, _ := NewDiskStore(Config{DiskPath: t.TempDir()})
	id := strings.Repeat("p", 250) // "<id>.yml" is 254 bytes, within the usual 255
	if err := s.PutProfile(manifest.Profile{ID: id}); err != nil {
		t.Fatal(err)
	}
}
