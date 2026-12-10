package graft

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockKeepsThePinWhenRecordingPortedCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), LockFile)
	pin := "# The PHP app.\nrepository = \"https://github.com/acme/shop\"\nbranch     = \"main\"\ncommit     = \"3f2a9c1e\"\n"
	if err := os.WriteFile(path, []byte(pin+"\n[ported]\n'App\\Jobs\\Old' = \"aa\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lock, err := ReadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if lock.Repository != "https://github.com/acme/shop" || lock.Commit != "3f2a9c1e" || lock.Ported[`App\Jobs\Old`] != "aa" {
		t.Fatalf("read %+v", lock)
	}

	lock.Ported = map[string]string{`App\Http\Controllers\PostController::store`: "bb", `App\Jobs\SendInvoice`: "cc"}
	if err := lock.Write(path); err != nil {
		t.Fatal(err)
	}
	again, err := ReadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Commit != "3f2a9c1e" || len(again.Ported) != 2 || again.Ported[`App\Http\Controllers\PostController::store`] != "bb" {
		t.Fatalf("after writing, read %+v", again)
	}
	written, _ := os.ReadFile(path)
	if got := string(written[:len(pin)]); got != pin {
		t.Fatalf("the pin changed:\n%s", got)
	}
}

func TestPatternMatchesRoutesAcrossFrameworks(t *testing.T) {
	for _, pair := range [][2]string{{"posts/{post}", "/posts/{id}"}, {"/", "/"}, {"users/{user?}/edit", "/users/{id}/edit"}} {
		if pattern(pair[0]) != pattern(pair[1]) {
			t.Errorf("%q and %q should match: %q, %q", pair[0], pair[1], pattern(pair[0]), pattern(pair[1]))
		}
	}
	if pattern("/posts/{post}") == pattern("/posts") {
		t.Error("/posts/{post} and /posts should differ")
	}
}
