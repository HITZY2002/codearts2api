package auth

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFileNameSanitizesTraversal(t *testing.T) {
	cases := []struct {
		userID string
		want   string
	}{
		{"", "codearts-unknown.json"},
		{".", "codearts-unknown.json"},
		{"..", "codearts-_.json"},
		{"../../etc/passwd", "codearts-____etc_passwd.json"},
		{`..\bad\id`, "codearts-__bad_id.json"},
		{"user-123", "codearts-user-123.json"},
	}
	for _, tc := range cases {
		a := &Auth{UserID: tc.userID}
		got := a.FileName()
		if got != tc.want {
			t.Fatalf("FileName(%q) = %q, want %q", tc.userID, got, tc.want)
		}
		if strings.Contains(got, "..") || strings.Contains(got, "/") || strings.Contains(got, `\`) {
			t.Fatalf("FileName(%q) leaked unsafe path component: %q", tc.userID, got)
		}
	}
}

func TestLoadDirSkipsCorruptAndEmptyTokenFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codearts-bad.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codearts-empty.json"), []byte(`{"user_id":"empty"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	good := &Auth{UserID: "u1", CloudDragonTok: "tok-1"}
	if err := SaveNew(dir, good); err != nil {
		t.Fatalf("SaveNew: %v", err)
	}

	got, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if len(got) != 1 || got[0].UserIDSnapshot() != "u1" {
		t.Fatalf("LoadDir = %+v, want single valid account u1", got)
	}
	if got[0].PathSnapshot() == "" {
		t.Fatalf("expected non-empty PathSnapshot")
	}
}

func TestAuthConcurrentSnapshotsAndSaveNew(t *testing.T) {
	dir := t.TempDir()
	a := &Auth{UserID: "u-race", CloudDragonTok: "tok"}
	if err := SaveNew(dir, a); err != nil {
		t.Fatalf("SaveNew: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = a.UserIDSnapshot()
			_ = a.PathSnapshot()
			_ = a.FileName()
			if i%2 == 0 {
				a.SetPath(filepath.Join(dir, "codearts-u-race.json"))
			}
		}(i)
	}
	wg.Wait()
}
