package store

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// The audit log is the file its path names, whatever characters the path
// holds, with every pragma applied, and Open makes no other file. The
// driver hands SQLite the path inside a URI, where a '#' or '?' ends a
// file's name and %41 stands for "A". Unescaped, a '#' put the log in the
// file named by the part of the path before it, a '?' did that and lost
// busy_timeout too, %41 named another directory, and a path that starts
// with // didn't open.
func TestTheAuditLogIsAtThePathGiven(t *testing.T) {
	for _, c := range []struct{ name, dir string }{
		{"plain", "audit"},
		{"a hash", "a#b"},
		{"a question mark", "a?b"},
		{"a percent escape", "a%41b"},
		{"a percent sign", "100%"},
		{"a space", "a b"},
		{"a letter outside ASCII", "café"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, c.dir, "audit.db")
			checkAuditLog(t, dir, path, path)
		})
	}
	t.Run("an absolute path that starts with //", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "audit.db")
		checkAuditLog(t, dir, "/"+path, path)
	})
	t.Run("a relative path", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		checkAuditLog(t, dir, filepath.Join("a#b", "audit.db"), filepath.Join(dir, "a#b", "audit.db"))
	})
}

// checkAuditLog opens the audit log at path, stores a request in it and
// closes it. The file at want must then be a database in WAL mode that
// holds the request, and the only file under dir.
func checkAuditLog(t *testing.T, dir, path, want string) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const description = "lists the pods in the payments namespace"
	err = s.Insert(ctx, &Record{
		ID: protocol.NewID(), ReceivedAt: time.Now(), RemoteIP: "127.0.0.1", Host: "dev",
		Raw: []byte("{}"), SHA256: "x", Kind: "exec", Description: description, Code: "kubectl get pods",
		Status: protocol.StatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	for pragma, value := range map[string]string{"journal_mode": "wal", "busy_timeout": "5000", "synchronous": "1"} {
		var got string
		if qerr := s.db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); qerr != nil {
			t.Fatal(qerr)
		}
		if got != value {
			t.Errorf("PRAGMA %s is %s, not %s", pragma, got, value)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	// Every database starts with this header, and its bytes 18 and 19 are 2
	// in WAL mode. Closing the last connection wrote the WAL back.
	if len(data) < 100 || !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) || data[18] != 2 || data[19] != 2 {
		t.Errorf("%s is %d bytes, not a database in WAL mode", want, len(data))
	} else if !bytes.Contains(data, []byte(description)) {
		t.Errorf("%s doesn't hold the request", want)
	}

	var files []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() {
			files = append(files, p)
		}
		return walkErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{want}) {
		t.Errorf("the files under the test's directory are %q, not just %q", files, want)
	}
}
