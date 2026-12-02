package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/storage"
)

const testTranscript = "projects/-home-user-proj/session.jsonl"

func line(uuid, parent, ts string) string {
	p := "null"
	if parent != "" {
		p = `"` + parent + `"`
	}
	return `{"uuid":"` + uuid + `","parentUuid":` + p + `,"type":"user","timestamp":"` + ts + `"}` + "\n"
}

// uploadAsOtherDevice stores content for relPath the way another device's
// push would.
func uploadAsOtherDevice(t *testing.T, env *testEnv, relPath, content string) {
	t.Helper()
	enc, err := env.syncer.encryptor.Encrypt([]byte(content))
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	if err := env.store.Upload(context.Background(), env.syncer.remoteKey(relPath), enc); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
}

func conflictCopies(t *testing.T, env *testEnv, relPath string) []string {
	t.Helper()
	dir := filepath.Join(env.claudeDir, filepath.Dir(relPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(relPath)+".conflict.") {
			out = append(out, e.Name())
		}
	}
	return out
}

func mustPush(t *testing.T, env *testEnv) *SyncResult {
	t.Helper()
	r, err := env.syncer.Push(context.Background())
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	return r
}

func mustPull(t *testing.T, env *testEnv) *SyncResult {
	t.Helper()
	r, err := env.syncer.Pull(context.Background())
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	return r
}

func isModified(t *testing.T, env *testEnv, relPath string) bool {
	t.Helper()
	changes, err := env.syncer.Status(context.Background())
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	for _, c := range changes {
		if c.Path == relPath && (c.Action == "modify" || c.Action == "add") {
			return true
		}
	}
	return false
}

// A server whose LastModified reads later than this device's clock (R2 rounds
// up) made every file this device had just pushed look remotely changed, so a
// locally edited file got a .conflict copy of its own upload.
func TestPullIgnoresServerClockAheadOfDevice(t *testing.T) {
	env := setupTestEnv(t)
	env.store.clockAhead = 1500 * time.Millisecond

	writeFile(t, env.claudeDir, "CLAUDE.md", "# v1")
	writeFile(t, env.claudeDir, testTranscript, line("a", "", "2026-01-01T00:00:00Z"))
	mustPush(t, env)

	writeFile(t, env.claudeDir, "CLAUDE.md", "# v2 local edit")
	writeFile(t, env.claudeDir, testTranscript, line("a", "", "2026-01-01T00:00:00Z")+line("b", "a", "2026-01-01T00:00:01Z"))

	r := mustPull(t, env)
	if len(r.Conflicts) != 0 || len(r.Downloaded) != 0 {
		t.Fatalf("expected no conflicts or downloads, got conflicts=%v downloaded=%v", r.Conflicts, r.Downloaded)
	}
	if got := conflictCopies(t, env, "CLAUDE.md"); len(got) != 0 {
		t.Errorf("unexpected conflict copies: %v", got)
	}
	if got := readFile(t, env.claudeDir, "CLAUDE.md"); got != "# v2 local edit" {
		t.Errorf("local edit lost: %q", got)
	}
}

// Push used to hash the file after uploading it, so lines appended during the
// upload were recorded as uploaded and never sent.
func TestPushRecordsOnlyTheBytesItUploaded(t *testing.T) {
	env := setupTestEnv(t)
	first := line("a", "", "2026-01-01T00:00:00Z")
	writeFile(t, env.claudeDir, testTranscript, first)

	appended := false
	env.store.onUpload = func(key string) {
		if appended || !strings.Contains(key, "session.jsonl") {
			return
		}
		appended = true
		f, err := os.OpenFile(filepath.Join(env.claudeDir, testTranscript), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Errorf("open for append: %v", err)
			return
		}
		_, _ = f.WriteString(line("b", "a", "2026-01-01T00:00:01Z"))
		_ = f.Close()
	}
	mustPush(t, env)

	if !isModified(t, env, testTranscript) {
		t.Fatal("line appended during upload was recorded as uploaded")
	}
	mustPush(t, env)
	data, err := env.syncer.fetchDecoded(context.Background(), testTranscript, env.syncer.remoteKey(testTranscript))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(string(data), `"uuid":"b"`) {
		t.Errorf("second push did not upload the appended line: %q", data)
	}
}

// When the bucket held a shorter copy than the local transcript and local
// matched sync state, pull overwrote local with it and the session lost its
// last entries.
func TestPullNeverShrinksATranscript(t *testing.T) {
	env := setupTestEnv(t)
	full := line("a", "", "2026-01-01T00:00:00Z") + line("b", "a", "2026-01-01T00:00:01Z")
	writeFile(t, env.claudeDir, testTranscript, full)
	mustPush(t, env)

	uploadAsOtherDevice(t, env, testTranscript, line("a", "", "2026-01-01T00:00:00Z"))
	mustPull(t, env)

	if got := readFile(t, env.claudeDir, testTranscript); got != full {
		t.Fatalf("transcript shrank:\n got %q\nwant %q", got, full)
	}
	if !isModified(t, env, testTranscript) {
		t.Error("local transcript should be pushed to repair the shorter remote copy")
	}
}

// A remote copy that only adds lines is applied by appending to the same file,
// so a session holding it open keeps writing to the file everyone reads.
func TestPullAppendsTranscriptTailInPlace(t *testing.T) {
	env := setupTestEnv(t)
	base := line("a", "", "2026-01-01T00:00:00Z")
	writeFile(t, env.claudeDir, testTranscript, base)
	mustPush(t, env)

	path := filepath.Join(env.claudeDir, testTranscript)
	before, _ := os.Stat(path)
	session, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = session.Close() }()

	uploadAsOtherDevice(t, env, testTranscript, base+line("b", "a", "2026-01-01T00:00:01Z"))
	r := mustPull(t, env)
	if len(r.Downloaded) != 1 {
		t.Fatalf("expected 1 download, got %v", r.Downloaded)
	}

	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("transcript was replaced by a new file")
	}
	if _, err := session.WriteString(line("c", "b", "2026-01-01T00:00:02Z")); err != nil {
		t.Fatalf("session append: %v", err)
	}
	got := readFile(t, env.claudeDir, testTranscript)
	for _, u := range []string{`"uuid":"a"`, `"uuid":"b"`, `"uuid":"c"`} {
		if !strings.Contains(got, u) {
			t.Errorf("missing %s in %q", u, got)
		}
	}
	if !isModified(t, env, testTranscript) {
		t.Error("the session's new line should still need pushing")
	}
}

// When both copies gained different lines, they're merged by uuid: every local
// line stays byte for byte and in order, remote-only lines are inserted by
// timestamp, and no .conflict copy is left behind.
func TestPullMergesDivergedTranscripts(t *testing.T) {
	env := setupTestEnv(t)
	a := line("a", "", "2026-01-01T00:00:00Z")
	writeFile(t, env.claudeDir, testTranscript, a)
	mustPush(t, env)

	local3 := line("l", "a", "2026-01-01T00:00:03Z")
	writeFile(t, env.claudeDir, testTranscript, a+local3)
	remote2 := line("r", "a", "2026-01-01T00:00:02Z")
	uploadAsOtherDevice(t, env, testTranscript, a+remote2)

	r := mustPull(t, env)
	if len(r.Conflicts) != 0 {
		t.Fatalf("expected a merge, got conflicts %v", r.Conflicts)
	}
	if got := conflictCopies(t, env, testTranscript); len(got) != 0 {
		t.Fatalf("unexpected conflict copies: %v", got)
	}
	if got, want := readFile(t, env.claudeDir, testTranscript), a+remote2+local3; got != want {
		t.Fatalf("merge result:\n got %q\nwant %q", got, want)
	}
	if !isModified(t, env, testTranscript) {
		t.Error("merged transcript should be pushed")
	}
	if r := mustPull(t, env); len(r.Downloaded) != 0 || len(r.Conflicts) != 0 {
		t.Errorf("second pull should be a no-op, got downloaded=%v conflicts=%v", r.Downloaded, r.Conflicts)
	}
}

// A remote line cut off mid-write that local doesn't hold in full can't be
// merged safely: local is kept and the remote copy is saved for review.
func TestPullKeepsConflictCopyForUnmergeableTranscript(t *testing.T) {
	env := setupTestEnv(t)
	a := line("a", "", "2026-01-01T00:00:00Z")
	writeFile(t, env.claudeDir, testTranscript, a)
	mustPush(t, env)

	writeFile(t, env.claudeDir, testTranscript, a+line("l", "a", "2026-01-01T00:00:03Z"))
	uploadAsOtherDevice(t, env, testTranscript, a+`{"uuid":"torn","ty`+"\n")

	mustPull(t, env)
	if got := conflictCopies(t, env, testTranscript); len(got) != 1 {
		t.Fatalf("expected one conflict copy, got %v", got)
	}
	if got := readFile(t, env.claudeDir, testTranscript); !strings.Contains(got, `"uuid":"l"`) {
		t.Errorf("local line lost: %q", got)
	}
}

// Conflict copies used to be recorded in sync state, so resolving them showed
// up as pending deletions, and every later pull saved another copy.
func TestConflictCopyIsNotTrackedAndNotRepeated(t *testing.T) {
	env := setupTestEnv(t)
	writeFile(t, env.claudeDir, "CLAUDE.md", "# v1")
	mustPush(t, env)

	writeFile(t, env.claudeDir, "CLAUDE.md", "# local v2")
	uploadAsOtherDevice(t, env, "CLAUDE.md", "# remote v2")

	r := mustPull(t, env)
	if len(r.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %v", r.Conflicts)
	}
	copies := conflictCopies(t, env, "CLAUDE.md")
	if len(copies) != 1 {
		t.Fatalf("expected one conflict copy, got %v", copies)
	}
	if env.syncer.state.GetFile(copies[0]) != nil {
		t.Error("conflict copy is tracked in sync state")
	}

	if r := mustPull(t, env); len(r.Conflicts) != 0 {
		t.Errorf("second pull saved the same remote again: %v", r.Conflicts)
	}
}

// State written before remote metadata existed adopts the server's ETag on
// the first pull that finds the file unchanged.
func TestPullAdoptsRemoteETagForLegacyState(t *testing.T) {
	env := setupTestEnv(t)
	writeFile(t, env.claudeDir, "CLAUDE.md", "# v1")
	mustPush(t, env)

	legacy := env.syncer.state.Files["CLAUDE.md"]
	legacy.RemoteETag, legacy.RemoteModTime, legacy.RemoteSize = "", time.Time{}, 0

	mustPull(t, env)
	if env.syncer.state.GetFile("CLAUDE.md").RemoteETag == "" {
		t.Error("remote ETag was not adopted")
	}
}

func TestRemoteChanged(t *testing.T) {
	cases := []struct {
		name string
		etag string
		st   FileState
		want bool
	}{
		{"same etag", `"abc"`, FileState{RemoteETag: "abc"}, false},
		{"different etag", `"abd"`, FileState{RemoteETag: `"abc"`}, true},
		{"weak etag prefix ignored", `W/"abc"`, FileState{RemoteETag: `"abc"`}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obj := storage.ObjectInfo{ETag: c.etag}
			if got := remoteChanged(obj, &c.st); got != c.want {
				t.Errorf("remoteChanged = %v, want %v", got, c.want)
			}
		})
	}
}
