package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/secrets"
)

type fixture struct {
	t      *testing.T
	dir    string
	dbPath string
	box    *secrets.Box
	st     *Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	box, err := secrets.OpenBox(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatalf("OpenBox: %v", err)
	}
	f := &fixture{t: t, dir: dir, dbPath: filepath.Join(dir, "earnings.db"), box: box}
	f.reopen()
	return f
}

// reopen closes the store (if open) and opens it again on the same file.
func (f *fixture) reopen() {
	f.t.Helper()
	if f.st != nil {
		if err := f.st.Close(); err != nil {
			f.t.Fatalf("Close: %v", err)
		}
	}
	st, err := Open(f.dbPath, f.box)
	if err != nil {
		f.t.Fatalf("Open: %v", err)
	}
	f.st = st
	f.t.Cleanup(func() { st.Close() })
}

func mustConn(t *testing.T, st *Store, name, iface string) Connection {
	t.Helper()
	c, err := st.CreateConnection(context.Background(), name, iface, "")
	if err != nil {
		t.Fatalf("CreateConnection(%q, %q): %v", name, iface, err)
	}
	return c
}

func TestOpen_RequiresBox(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "x.db"), nil); err == nil {
		t.Fatal("Open accepted a nil box")
	}
}

func TestOpen_EnablesForeignKeysAndWAL(t *testing.T) {
	f := newFixture(t)
	var fk int
	if err := f.st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d, %v; want 1", fk, err)
	}
	var mode string
	if err := f.st.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
}

func TestOpen_MigrationsAreVersionedAndIdempotent(t *testing.T) {
	f := newFixture(t)
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	f.reopen() // runs the migrations again on an existing database
	got, err := f.st.ListConnections(context.Background())
	if err != nil || len(got) != 1 || got[0].ID != c.ID {
		t.Fatalf("data lost across reopen: %v, %v", got, err)
	}
	var v int
	if err := f.st.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("user_version = %d, %v; want %d", v, err, len(migrations))
	}
}

func TestOpen_RefusesNewerDatabase(t *testing.T) {
	f := newFixture(t)
	if _, err := f.st.db.Exec(`PRAGMA user_version = 9999`); err != nil {
		t.Fatal(err)
	}
	f.st.Close()
	f.st = nil
	if _, err := Open(f.dbPath, f.box); err == nil {
		t.Fatal("Open accepted a database written by a newer build")
	}
}

// withUmask22 pins the umask for a test so "world-readable by default" is the
// condition under test whatever the environment's umask is. Tests here do not
// run in parallel, so changing the process-wide value is safe.
func withUmask22(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
}

// assertOwnerOnly requires the database file and both WAL sidecars to exist and
// be 0600: the sidecars hold recent pages of settings (admin.hash), events and
// connections, so they are as sensitive as the main file.
func assertOwnerOnly(t *testing.T, dbPath string) {
	t.Helper()
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(p), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want 0600", filepath.Base(p), info.Mode().Perm())
		}
	}
}

func TestOpen_FreshDatabaseAndSidecarsAre0600(t *testing.T) {
	withUmask22(t)
	f := newFixture(t)
	if err := f.st.SetSetting(context.Background(), "theme", "violet"); err != nil {
		t.Fatal(err)
	}
	assertOwnerOnly(t, f.dbPath)
}

func TestOpen_TightensExistingLooseFiles(t *testing.T) {
	withUmask22(t)
	f := newFixture(t)
	f.st.Close() // a clean close removes the sidecars; recreate what a crash leaves
	f.st = nil
	for _, p := range []string{f.dbPath, f.dbPath + "-wal", f.dbPath + "-shm"} {
		if _, err := os.Stat(p); err != nil {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.reopen()
	if err := f.st.SetSetting(context.Background(), "theme", "violet"); err != nil {
		t.Fatal(err)
	}
	assertOwnerOnly(t, f.dbPath)
}

// Review Focus 4: names are validated in the store, so no caller can skip it.
func TestCreateConnection_Validation(t *testing.T) {
	long := strings.Repeat("a", 33)
	tests := []struct {
		name    string
		connNam string
		iface   string
		gateway string
		field   string // "" means valid
	}{
		{"valid simple", "Fiber", "eth0.20", "", ""},
		{"valid with spaces dots dashes", "Pi fiber 2.0-a_b", "wlan0", "", ""},
		{"valid 32 chars", strings.Repeat("a", 32), "eth0", "", ""},
		{"valid 15-char iface", "A", strings.Repeat("e", 15), "", ""},
		{"valid underscore-led iface", "A", "_x", "", ""},
		{"valid vlan iface", "A", "eth0.20", "", ""},
		{"valid dashed iface", "A", "br-lan", "", ""},
		{"valid gateway", "A", "eth0", "192.168.1.1", ""},
		{"empty name", "", "eth0", "", "name"},
		{"33-char name", long, "eth0", "", "name"},
		{"leading dash name", "-x", "eth0", "", "name"},
		{"leading space name", " x", "eth0", "", "name"},
		{"unicode name", "café", "eth0", "", "name"},
		{"semicolon name", "a;b", "eth0", "", "name"},
		{"newline name", "a\nb", "eth0", "", "name"},
		{"trailing newline name", "abc\n", "eth0", "", "name"},
		{"empty iface", "A", "", "", "iface"},
		{"leading dash iface", "A", "-x", "", "iface"},
		{"dot iface", "A", ".", "", "iface"},
		{"dot dot iface", "A", "..", "", "iface"},
		{"16-char iface", "A", strings.Repeat("e", 16), "", "iface"},
		{"injection iface", "A", "eth0; drop", "", "iface"},
		{"quote iface", "A", `a"b`, "", "iface"},
		{"space iface", "A", "eth 0", "", "iface"},
		{"unicode iface", "A", "café", "", "iface"},
		{"trailing newline iface", "A", "eth0\n", "", "iface"},
		{"gateway not an address", "A", "eth0", "gw.local", "gatewayOverride"},
		{"gateway with option", "A", "eth0", "192.168.1.1 dev x", "gatewayOverride"},
		{"gateway ipv6", "A", "eth0", "fe80::1", "gatewayOverride"},
		{"gateway unspecified", "A", "eth0", "0.0.0.0", "gatewayOverride"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			c, err := f.st.CreateConnection(context.Background(), tt.connNam, tt.iface, tt.gateway)
			if tt.field == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if c.Name != tt.connNam || c.Iface != tt.iface || c.GatewayOverride != tt.gateway {
					t.Fatalf("stored %+v does not match the input", c)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			var inv *InvalidError
			if !errors.As(err, &inv) || inv.Field != tt.field {
				t.Fatalf("err = %v, want InvalidError for field %q", err, tt.field)
			}
			if list, _ := f.st.ListConnections(context.Background()); len(list) != 0 {
				t.Fatalf("an invalid connection was saved: %+v", list)
			}
		})
	}
}

func TestCreateConnection_Defaults(t *testing.T) {
	f := newFixture(t)
	before := time.Now().Add(-time.Second)
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	if c.ID == 0 || !c.Enabled || c.Slot != 1 || c.GatewayOverride != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.CreatedAt.Before(before) || c.CreatedAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("CreatedAt = %v", c.CreatedAt)
	}
	got, err := f.st.ListConnections(context.Background())
	if err != nil || len(got) != 1 || got[0] != c {
		t.Fatalf("List = %+v, %v; want [%+v]", got, err, c)
	}
}

func TestCreateConnection_DuplicatesConflict(t *testing.T) {
	f := newFixture(t)
	mustConn(t, f.st, "Fiber", "eth0.20")
	tests := []struct{ name, iface string }{
		{"Fiber", "eth0.30"},
		{"fiber", "eth0.30"}, // names compare case-insensitively
		{"Cable", "eth0.20"},
	}
	for _, tt := range tests {
		_, err := f.st.CreateConnection(context.Background(), tt.name, tt.iface, "")
		if !errors.Is(err, ErrConflict) {
			t.Errorf("Create(%q, %q) err = %v, want ErrConflict", tt.name, tt.iface, err)
		}
	}
	if list, _ := f.st.ListConnections(context.Background()); len(list) != 1 {
		t.Fatalf("a duplicate was saved: %+v", list)
	}
}

func TestCreateConnection_LowestFreeSlot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := mustConn(t, f.st, "A", "eth0.10")
	b := mustConn(t, f.st, "B", "eth0.20")
	c := mustConn(t, f.st, "C", "eth0.30")
	if a.Slot != 1 || b.Slot != 2 || c.Slot != 3 {
		t.Fatalf("slots = %d, %d, %d; want 1, 2, 3", a.Slot, b.Slot, c.Slot)
	}
	if err := f.st.DeleteConnection(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	d := mustConn(t, f.st, "D", "eth0.40")
	if d.Slot != 2 {
		t.Fatalf("after deleting slot 2 of 3, new slot = %d, want 2", d.Slot)
	}
	e := mustConn(t, f.st, "E", "eth0.50")
	if e.Slot != 4 {
		t.Fatalf("next slot = %d, want 4", e.Slot)
	}
}

func TestCreateConnection_SlotsRunOutAt250(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Seed 250 rows directly: the point is the cap, not 250 validated creates.
	tx, err := f.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 250; i++ {
		if _, err := tx.Exec(`INSERT INTO connections(name, iface, slot, created_at) VALUES (?, ?, ?, '2026-01-01T00:00:00Z')`,
			"c"+itoa(i), "if"+itoa(i), i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_, err = f.st.CreateConnection(ctx, "One more", "eth9", "")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict when all 250 slots are used", err)
	}
}

func itoa(i int) string {
	var b [8]byte
	n := len(b)
	for ; i > 0; i /= 10 {
		n--
		b[n] = byte('0' + i%10)
	}
	return string(b[n:])
}

func TestUpdateConnection(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	other := mustConn(t, f.st, "Cable", "eth0.30")

	name, off, gw := "Fiber 2", false, "10.0.0.1"
	got, err := f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{Name: &name, Enabled: &off, GatewayOverride: &gw})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	want := c
	want.Name, want.Enabled, want.GatewayOverride = name, false, gw
	if got != want {
		t.Fatalf("Update = %+v, want %+v", got, want)
	}

	// An empty patch changes nothing; an empty gateway clears the override.
	got, err = f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{})
	if err != nil || got != want {
		t.Fatalf("empty patch = %+v, %v; want %+v", got, err, want)
	}
	empty := ""
	got, err = f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{GatewayOverride: &empty})
	if err != nil || got.GatewayOverride != "" {
		t.Fatalf("clearing the override = %+v, %v", got, err)
	}

	bad := "eth0; drop"
	badName := "café"
	if _, err := f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{Name: &badName}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name err = %v, want ErrInvalid", err)
	}
	if _, err := f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{GatewayOverride: &bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad gateway err = %v, want ErrInvalid", err)
	}
	if _, err := f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{Name: &other.Name}); !errors.Is(err, ErrConflict) {
		t.Fatalf("renaming onto another connection err = %v, want ErrConflict", err)
	}
	if _, err := f.st.UpdateConnection(ctx, 9999, ConnectionPatch{Enabled: &off}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id err = %v, want ErrNotFound", err)
	}
	// A rejected patch applies nothing, not even its valid parts.
	on := true
	if _, err := f.st.UpdateConnection(ctx, c.ID, ConnectionPatch{Enabled: &on, Name: &badName}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	list, _ := f.st.ListConnections(ctx)
	if list[0].Enabled {
		t.Fatal("a rejected patch was partly applied")
	}
}

func TestDeleteConnection(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := mustConn(t, f.st, "A", "eth0.10")
	b := mustConn(t, f.st, "B", "eth0.20")
	for _, c := range []Connection{a, b} {
		if _, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", "pi-"+c.Name, WantedRunning); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.DeleteConnection(ctx, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	devs, err := f.st.ListDevices(ctx)
	if err != nil || len(devs) != 1 || devs[0].ConnectionID != b.ID {
		t.Fatalf("devices after delete = %+v, %v; want only B's", devs, err)
	}
	if err := f.st.DeleteConnection(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err = %v, want ErrNotFound", err)
	}
}

func TestDevice_NameValidation(t *testing.T) {
	long := strings.Repeat("a", 33)
	tests := []struct {
		name  string
		input string
		ok    bool
	}{
		{"valid", "pi-fiber", true},
		{"valid dots underscore", "Pi_fiber.2", true},
		{"valid 32 chars", strings.Repeat("a", 32), true},
		{"empty", "", false},
		{"33 chars", long, false},
		{"200 chars", strings.Repeat("a", 200), false},
		{"space", "pi fiber", false},
		{"leading dash", "-x", false},
		{"leading dot", ".x", false},
		{"unicode", "café", false},
		{"semicolon", "a;b", false},
		{"trailing newline", "abc\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			c := mustConn(t, f.st, "Fiber", "eth0.20")
			d, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", tt.input, WantedRunning)
			if tt.ok {
				if err != nil || d.Name != tt.input {
					t.Fatalf("Upsert = %+v, %v; want ok", d, err)
				}
				return
			}
			var inv *InvalidError
			if !errors.Is(err, ErrInvalid) || !errors.As(err, &inv) || inv.Field != "name" {
				t.Fatalf("err = %v, want ErrInvalid on field name", err)
			}
			if devs, _ := f.st.ListDevices(ctx); len(devs) != 0 {
				t.Fatalf("an invalid device was saved: %+v", devs)
			}
		})
	}
}

func TestDevice_UpsertListDelete(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustConn(t, f.st, "Fiber", "eth0.20")

	d, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", "pi-fiber", WantedRunning)
	if err != nil || d.ID == 0 || d.ConnectionID != c.ID || d.Provider != "honeygain" || d.Wanted != WantedRunning {
		t.Fatalf("Upsert = %+v, %v", d, err)
	}
	again, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", "pi-fiber2", WantedPaused)
	if err != nil || again.ID != d.ID || again.Name != "pi-fiber2" || again.Wanted != WantedPaused {
		t.Fatalf("second Upsert = %+v, %v; want the same row updated", again, err)
	}
	devs, err := f.st.ListDevices(ctx)
	if err != nil || len(devs) != 1 || devs[0] != again {
		t.Fatalf("ListDevices = %+v, %v; want [%+v]", devs, err, again)
	}

	if _, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", "x", Wanted("sleeping")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad wanted err = %v, want ErrInvalid", err)
	}
	if _, err := f.st.UpsertDevice(ctx, c.ID, "Honey Gain", "x", WantedRunning); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad provider err = %v, want ErrInvalid", err)
	}
	if _, err := f.st.UpsertDevice(ctx, 9999, "honeygain", "x", WantedRunning); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing connection err = %v, want ErrNotFound", err)
	}

	if err := f.st.DeleteDevice(ctx, c.ID, "honeygain"); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}
	if err := f.st.DeleteDevice(ctx, c.ID, "honeygain"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteDevice err = %v, want ErrNotFound", err)
	}
	if devs, _ := f.st.ListDevices(ctx); len(devs) != 0 {
		t.Fatalf("devices left: %+v", devs)
	}
}

func TestAccount_SealedAtRest(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const password = `p@ss w"ord'-X-7Hq29zLm`
	const email = "owner@example.com"
	const marker = "plaintext-control-marker-81f3"

	if _, err := f.st.GetAccount(ctx, "honeygain"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAccount before save err = %v, want ErrNotFound", err)
	}
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": email, "password": password}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	// A positive control: a value that is stored in the clear must be findable
	// by the scan below, otherwise the scan proves nothing.
	if err := f.st.SetSetting(ctx, "control.marker", marker); err != nil {
		t.Fatal(err)
	}

	got, err := f.st.GetAccount(ctx, "honeygain")
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if got.Provider != "honeygain" || got.Fields["email"] != email || got.Fields["password"] != password || got.TermsAcceptedAt != nil {
		t.Fatalf("GetAccount = %+v", got)
	}

	f.st.Close() // checkpoints the WAL into the main file
	f.st = nil
	var raw []byte
	for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		raw = append(raw, b...)
	}
	if !bytes.Contains(raw, []byte(marker)) {
		t.Fatal("control marker not found in the database bytes: the scan is not looking at the data")
	}
	for _, secret := range []string{password, email, "p@ss", "password"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("database file contains %q in plaintext", secret)
		}
	}
}

func TestAccount_ReopenAndWrongKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": "a@b.c", "password": "pw"}); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	got, err := f.st.GetAccount(ctx, "honeygain")
	if err != nil || got.Fields["password"] != "pw" {
		t.Fatalf("after reopen = %+v, %v", got, err)
	}

	other, err := secrets.OpenBox(filepath.Join(t.TempDir(), "otherkey"))
	if err != nil {
		t.Fatal(err)
	}
	f.st.Close()
	f.st, err = Open(f.dbPath, other)
	if err != nil {
		t.Fatal(err)
	}
	defer f.st.Close()
	if _, err := f.st.GetAccount(ctx, "honeygain"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a different key read the account: %v", err)
	}
}

func TestAccount_TermsAndOverwrite(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC)

	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": "a@b.c", "password": "one"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.AcceptTerms(ctx, "honeygain", at); err != nil {
		t.Fatalf("AcceptTerms: %v", err)
	}
	// Saving new credentials replaces the fields but keeps the owner's tick.
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": "a@b.c", "password": "two"}); err != nil {
		t.Fatal(err)
	}
	got, err := f.st.GetAccount(ctx, "honeygain")
	if err != nil {
		t.Fatal(err)
	}
	if got.Fields["password"] != "two" {
		t.Fatalf("password = %q, want two", got.Fields["password"])
	}
	if got.TermsAcceptedAt == nil || !got.TermsAcceptedAt.Equal(at) {
		t.Fatalf("TermsAcceptedAt = %v, want %v", got.TermsAcceptedAt, at)
	}
}

func TestAccount_TermsBeforeCredentials(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC)
	if err := f.st.AcceptTerms(ctx, "honeygain", at); err != nil {
		t.Fatalf("AcceptTerms: %v", err)
	}
	got, err := f.st.GetAccount(ctx, "honeygain")
	if err != nil || got.TermsAcceptedAt == nil || len(got.Fields) != 0 {
		t.Fatalf("GetAccount = %+v, %v; want terms set and no fields", got, err)
	}
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": "a@b.c", "password": "pw"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.st.GetAccount(ctx, "honeygain")
	if got.TermsAcceptedAt == nil || got.Fields["email"] != "a@b.c" {
		t.Fatalf("GetAccount = %+v", got)
	}
}

func TestAccount_Validation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.st.SaveAccount(ctx, "Honey Gain", map[string]string{"email": "a"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad provider err = %v, want ErrInvalid", err)
	}
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"": "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty field key err = %v, want ErrInvalid", err)
	}
	if err := f.st.AcceptTerms(ctx, "../x", time.Now()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("AcceptTerms bad provider err = %v, want ErrInvalid", err)
	}
	if _, err := f.st.GetAccount(ctx, "../x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("GetAccount bad provider err = %v, want ErrInvalid", err)
	}
}

func TestEvents_AddAndRecent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	if err := f.st.AddEvent(ctx, "info", &c.ID, "first"); err != nil {
		t.Fatalf("AddEvent: %v", err)
	}
	if err := f.st.AddEvent(ctx, "error", nil, "second"); err != nil {
		t.Fatal(err)
	}
	evs, err := f.st.RecentEvents(ctx, 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("RecentEvents = %+v, %v", evs, err)
	}
	if evs[0].Message != "second" || evs[0].Level != "error" || evs[0].ConnectionID != nil {
		t.Fatalf("newest event = %+v", evs[0])
	}
	if evs[1].Message != "first" || evs[1].ConnectionID == nil || *evs[1].ConnectionID != c.ID {
		t.Fatalf("older event = %+v", evs[1])
	}
	if evs[0].ID <= evs[1].ID || evs[0].At.IsZero() || time.Since(evs[0].At) > time.Minute {
		t.Fatalf("event ids/times wrong: %+v", evs)
	}
	one, err := f.st.RecentEvents(ctx, 1)
	if err != nil || len(one) != 1 || one[0].Message != "second" {
		t.Fatalf("RecentEvents(1) = %+v, %v", one, err)
	}
}

func TestEvents_SurviveConnectionDelete(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	if err := f.st.DeleteConnection(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	// "Connection removed" is logged after the row is gone.
	if err := f.st.AddEvent(ctx, "info", &c.ID, "removed Fiber"); err != nil {
		t.Fatalf("AddEvent for a removed connection: %v", err)
	}
}

func TestEvents_PrunedToNewest1000(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Seed 998 rows in one transaction (a thousand separate commits are slow
	// under -race), then add the last seven through AddEvent, which prunes.
	tx, err := f.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 998; i++ {
		if _, err := tx.Exec(`INSERT INTO events(at, level, message) VALUES ('2026-01-01T00:00:00Z', 'info', ?)`, "event "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 999; i <= 1005; i++ {
		if err := f.st.AddEvent(ctx, "info", nil, "event "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := f.st.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil || n != 1000 {
		t.Fatalf("stored events = %d, %v; want 1000", n, err)
	}
	evs, err := f.st.RecentEvents(ctx, 5000)
	if err != nil || len(evs) != 1000 {
		t.Fatalf("RecentEvents = %d events, %v; want 1000", len(evs), err)
	}
	if evs[0].Message != "event 1005" || evs[999].Message != "event 6" {
		t.Fatalf("kept %q .. %q; want event 1005 .. event 6", evs[0].Message, evs[999].Message)
	}
}

func TestEvents_Validation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.st.AddEvent(ctx, "", nil, "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty level err = %v, want ErrInvalid", err)
	}
	long := strings.Repeat("é", 2000)
	if err := f.st.AddEvent(ctx, "info", nil, long); err != nil {
		t.Fatal(err)
	}
	evs, _ := f.st.RecentEvents(ctx, 1)
	if len(evs[0].Message) > maxEventMessage || !strings.HasPrefix(long, evs[0].Message) {
		t.Fatalf("long message not truncated cleanly: %d bytes", len(evs[0].Message))
	}
}

func TestSettings(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if v, ok, err := f.st.GetSetting(ctx, "theme"); err != nil || ok || v != "" {
		t.Fatalf("missing setting = %q, %v, %v", v, ok, err)
	}
	if err := f.st.SetSetting(ctx, "theme", "violet"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetSetting(ctx, "theme", "ocean"); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := f.st.GetSetting(ctx, "theme"); err != nil || !ok || v != "ocean" {
		t.Fatalf("setting = %q, %v, %v; want ocean", v, ok, err)
	}
	if err := f.st.SetSetting(ctx, "", "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty key err = %v, want ErrInvalid", err)
	}
	if err := f.st.SetSetting(ctx, "Bad Key", "x"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad key err = %v, want ErrInvalid", err)
	}
}

func TestIPCheckURL(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if got := f.st.IPCheckURL(ctx); got != "https://api.ipify.org" {
		t.Fatalf("default = %q", got)
	}
	if err := f.st.SetSetting(ctx, "ipcheck.url", "https://ifconfig.example/ip"); err != nil {
		t.Fatal(err)
	}
	if got := f.st.IPCheckURL(ctx); got != "https://ifconfig.example/ip" {
		t.Fatalf("configured = %q", got)
	}
	for _, bad := range []string{"ftp://x/y", "api.ipify.org", "https://", "javascript:alert(1)", "https://a b/c", "file:///etc/passwd"} {
		if err := f.st.SetSetting(ctx, "ipcheck.url", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("SetSetting(ipcheck.url, %q) err = %v, want ErrInvalid", bad, err)
		}
	}
	if got := f.st.IPCheckURL(ctx); got != "https://ifconfig.example/ip" {
		t.Fatalf("a rejected value changed the setting: %q", got)
	}
	// An empty value means "back to the default".
	if err := f.st.SetSetting(ctx, "ipcheck.url", ""); err != nil {
		t.Fatalf("clearing: %v", err)
	}
	if got := f.st.IPCheckURL(ctx); got != "https://api.ipify.org" {
		t.Fatalf("after clearing = %q, want the default", got)
	}
}

// Later tasks store the admin hash, the IP-echo URL and the Honeygain account
// under these exact names; the validators must keep accepting them.
func TestNamesLaterTasksUse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.st.SetSetting(ctx, "admin.hash", "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"); err != nil {
		t.Fatalf("SetSetting(admin.hash): %v", err)
	}
	if err := f.st.SetSetting(ctx, "ipcheck.url", "https://api.ipify.org"); err != nil {
		t.Fatalf("SetSetting(ipcheck.url): %v", err)
	}
	if err := f.st.SaveAccount(ctx, "honeygain", map[string]string{"email": "a@b.c", "password": "pw"}); err != nil {
		t.Fatalf("SaveAccount(honeygain): %v", err)
	}
	c := mustConn(t, f.st, "Fiber", "eth0.20")
	if _, err := f.st.UpsertDevice(ctx, c.ID, "honeygain", "pi-fiber", WantedRunning); err != nil {
		t.Fatalf("UpsertDevice(honeygain): %v", err)
	}
}

func TestValidateDeviceName(t *testing.T) {
	for _, ok := range []string{"a", "pi-line1", "Pi.line_2", strings.Repeat("a", 32)} {
		if err := ValidateDeviceName(ok); err != nil {
			t.Errorf("ValidateDeviceName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "has space", "ünï", "-dash", ".dot", strings.Repeat("a", 33), "new\nline", "trailing\n"} {
		err := ValidateDeviceName(bad)
		var inv *InvalidError
		if !errors.As(err, &inv) || inv.Field != "name" {
			t.Errorf("ValidateDeviceName(%q) = %v, want an InvalidError for field name", bad, err)
		}
	}
}
