package sqlitesnap

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func count(t *testing.T, path string) int {
	t.Helper()
	db, err := open(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM msgs").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A snapshot of a WAL database taken while a writer holds it open includes the
// committed rows still sitting in the -wal file.
func TestSnapshotOfLiveWALDatabase(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.db")
	w, err := open(live, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetMaxOpenConns(1)
	mustExec(t, w, "PRAGMA journal_mode=WAL")
	mustExec(t, w, "PRAGMA wal_autocheckpoint=0") // keep everything in the -wal
	mustExec(t, w, "CREATE TABLE msgs (id INTEGER PRIMARY KEY, body TEXT)")
	for i := range 100 {
		mustExec(t, w, "INSERT INTO msgs (body) VALUES (?)", i)
	}
	if fi, err := os.Stat(live + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("expected a non-empty -wal: %v", err)
	}

	snap := filepath.Join(dir, "snaps", "live.db")
	if err := Snapshot(live, snap); err != nil {
		t.Fatal(err)
	}
	if n := count(t, snap); n != 100 {
		t.Fatalf("snapshot has %d rows, want 100", n)
	}
	if _, err := os.Stat(snap + "-wal"); err == nil {
		t.Fatal("snapshot should be self-contained, found a -wal beside it")
	}

	fl, err := Fingerprint(live)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Fingerprint(snap)
	if err != nil {
		t.Fatal(err)
	}
	if fl != fs {
		t.Fatalf("same schema, different fingerprints: %s vs %s", fl, fs)
	}
	mustExec(t, w, "ALTER TABLE msgs ADD COLUMN created_at TEXT")
	if f2, _ := Fingerprint(live); f2 == fl {
		t.Fatal("fingerprint did not change after a migration")
	}
}

func TestInstallReplacesDatabaseAndDropsWAL(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, _ := open(src, false)
	mustExec(t, db, "CREATE TABLE msgs (id INTEGER PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO msgs DEFAULT VALUES")
	db.Close()

	dst := filepath.Join(dir, "data", "app.db")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	os.WriteFile(dst, []byte("old"), 0o600)
	os.WriteFile(dst+"-wal", []byte("stale"), 0o600)
	os.WriteFile(dst+"-shm", []byte("stale"), 0o600)

	if err := Install(src, dst); err != nil {
		t.Fatal(err)
	}
	if n := count(t, dst); n != 1 {
		t.Fatalf("installed db has %d rows", n)
	}
	for _, s := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(dst + s); err == nil {
			t.Fatalf("stale %s survived", s)
		}
	}
}
