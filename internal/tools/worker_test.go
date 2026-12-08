package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

func TestGetIntExported(t *testing.T) {
	params := map[string]any{"json": float64(7), "native": 9, "bad": "10"}
	if got := GetInt(params, "json", 1); got != 7 {
		t.Fatalf("GetInt float64 = %d, want 7", got)
	}
	if got := GetInt(params, "native", 1); got != 9 {
		t.Fatalf("GetInt int = %d, want 9", got)
	}
	if got := GetInt(params, "bad", 3); got != 3 {
		t.Fatalf("GetInt invalid = %d, want default 3", got)
	}
}

func dispatch(t *testing.T, reg *Registry, name, args string) *gollama.ToolResult {
	t.Helper()
	return reg.Dispatch(context.Background(), gollama.ToolCall{
		ID: "x", Type: "function",
		Function: gollama.ToolCallFunction{Name: name, Arguments: args},
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func workerReg(root string) *Registry {
	reg := New()
	reg.Add(Worker(&Workspace{Root: root})...)
	return reg
}

func TestFileToolsHonorDelegatedMutationScope(t *testing.T) {
	root := t.TempDir()
	ownership := workspacelease.NewService()
	workerToken := ownership.NewToken("session one implementer")
	lifetime, err := ownership.Acquire(root, workerToken)
	if err != nil {
		t.Fatal(err)
	}
	worker := New()
	worker.Add(Worker(&Workspace{Root: root, Ownership: ownership, MutationToken: workerToken, WriteWait: 50 * time.Millisecond})...)
	coordinator := New()
	coordinator.Add(Worker(&Workspace{Root: root, Ownership: ownership, MutationToken: ownership.NewToken("session two coordinator"), WriteWait: 50 * time.Millisecond})...)

	if got := dispatch(t, worker, "Write", `{"file_path":"owned","content":"worker"}`); got.IsError {
		t.Fatalf("worker could not reenter its own lease: %s", got.Content)
	}
	if got := dispatch(t, coordinator, "Edit", `{"file_path":"owned","old_string":"worker","new_string":"other"}`); !got.IsError || !strings.Contains(got.Content, "session one implementer") {
		t.Fatalf("file tool did not identify delegated owner: %+v", got)
	}
	lifetime.Release()
	if got := dispatch(t, coordinator, "Edit", `{"file_path":"owned","old_string":"worker","new_string":"other"}`); got.IsError {
		t.Fatalf("file tool remained blocked after worker termination: %s", got.Content)
	}
}

func TestFileToolsLeaseDestinationInExtraWriteRoot(t *testing.T) {
	primary := t.TempDir()
	extra := t.TempDir()
	if out, err := exec.Command("git", "-C", extra, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ownership := workspacelease.NewService()
	owner := ownership.NewToken("session two coordinator")
	lifetime, err := ownership.Acquire(extra, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer lifetime.Release()

	alias := filepath.Join(primary, "external")
	if err := os.Symlink(extra, alias); err != nil {
		t.Fatal(err)
	}
	first := New()
	first.Add(Worker(&Workspace{
		Root: primary, WriteRoots: []string{extra}, Ownership: ownership, WriteWait: 50 * time.Millisecond,
		MutationToken: ownership.NewToken("session one coordinator"),
	})...)
	destination := filepath.Join(alias, "new", "file.txt")
	got := dispatch(t, first, "Write", fmt.Sprintf(`{"file_path":%q,"content":"wrong"}`, destination))
	if !got.IsError || !strings.Contains(got.Content, owner.Owner()) {
		t.Fatalf("extra-root Write did not honor destination owner: %+v", got)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("refused destination was written: %v", err)
	}
}

func TestWriteReadEdit(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)

	if res := dispatch(t, reg, "Write", `{"file_path":"sub/a.txt","content":"hello world"}`); res.IsError {
		t.Fatalf("Write: %s", res.Content)
	}
	if got, err := os.ReadFile(filepath.Join(root, "sub/a.txt")); err != nil || string(got) != "hello world" {
		t.Fatalf("file = %q err=%v", got, err)
	}

	// Read returns cat -n format: a line number, a tab, then the content.
	res := dispatch(t, reg, "Read", `{"file_path":"sub/a.txt"}`)
	if res.IsError || !strings.Contains(res.Content, "\thello world") || !strings.Contains(res.Content, "     1\t") {
		t.Fatalf("Read = %q (err=%v)", res.Content, res.IsError)
	}

	// Edit accepts an absolute file_path within the workspace.
	abs := filepath.Join(root, "sub/a.txt")
	if res := dispatch(t, reg, "Edit", `{"file_path":"`+abs+`","old_string":"world","new_string":"there"}`); res.IsError {
		t.Fatalf("Edit: %s", res.Content)
	}
	got, _ := os.ReadFile(abs)
	if string(got) != "hello there" {
		t.Fatalf("after Edit = %q", got)
	}
}

func TestWritePoliciesRevisionsAndReceipts(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "existing.txt")
	original := []byte("old\ncontent\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	var writes []string
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, OnWrite: func(path string) string { writes = append(writes, path); return "" }})...)

	assertOriginal := func(label string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("%s changed existing file to %q (err=%v)", label, got, err)
		}
	}
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"omitted policy", `{"file_path":"existing.txt","content":"new"}`, "create policy refused"},
		{"missing revision", `{"file_path":"existing.txt","content":"new","policy":"overwrite"}`, "requires expected_revision"},
		{"invalid revision", `{"file_path":"existing.txt","content":"new","policy":"overwrite","expected_revision":"nope"}`, "requires expected_revision"},
		{"stale revision", `{"file_path":"existing.txt","content":"new","policy":"overwrite","expected_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, "revision conflict"},
		{"placeholder revision", `{"file_path":"existing.txt","content":"new","policy":"overwrite","expected_revision":"` + strings.Repeat("0", 64) + `"}`, "all-zero placeholder"},
		{"invalid policy", `{"file_path":"existing.txt","content":"new","policy":"replace"}`, "invalid arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := dispatch(t, reg, "Write", tc.args)
			if !res.IsError || !strings.Contains(res.Content, tc.want) {
				t.Fatalf("Write result = %q (err=%v), want %q", res.Content, res.IsError, tc.want)
			}
			assertOriginal(tc.name)
		})
	}
	if len(writes) != 0 {
		t.Fatalf("failed writes invoked OnWrite: %v", writes)
	}
	same := dispatch(t, reg, "Write", `{"file_path":"existing.txt","content":"old\ncontent\n","policy":"overwrite","expected_revision":"`+digestHex(original)+`"}`)
	if same.IsError || len(writes) != 0 {
		t.Fatalf("byte-identical overwrite: %q, OnWrite calls %v", same.Content, writes)
	}

	read := dispatch(t, reg, "Read", `{"file_path":"existing.txt","limit":1}`)
	originalRevision := digestHex(original)
	if read.IsError || !strings.Contains(read.Content, "projection_sha256") ||
		!strings.Contains(read.Content, "source_revision (full-content sha256): "+originalRevision) {
		t.Fatalf("Read did not expose distinct source revision: %q", read.Content)
	}

	res := dispatch(t, reg, "Write", fmt.Sprintf(
		`{"file_path":"existing.txt","content":"new\nvalue","policy":"overwrite","expected_revision":%q}`,
		originalRevision))
	if res.IsError || !strings.Contains(res.Content, "operation: overwrite") ||
		!strings.Contains(res.Content, "before: 12 bytes, 2 lines") ||
		!strings.Contains(res.Content, "after: 9 bytes, 2 lines") ||
		!strings.Contains(res.Content, "revision (full-content sha256): "+digestHex([]byte("new\nvalue"))) {
		t.Fatalf("overwrite receipt = %q (err=%v)", res.Content, res.IsError)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("overwrite mode = %v, want 0600", info.Mode())
	}
	if len(writes) != 1 || writes[0] != path {
		t.Fatalf("successful overwrite hooks = %v", writes)
	}

	res = dispatch(t, reg, "Write", `{"file_path":"empty.txt","content":""}`)
	if res.IsError || !strings.Contains(res.Content, "operation: create") ||
		!strings.Contains(res.Content, "before: absent") || !strings.Contains(res.Content, "after: 0 bytes, 0 lines") ||
		!strings.Contains(res.Content, digestHex(nil)) {
		t.Fatalf("empty create receipt = %q (err=%v)", res.Content, res.IsError)
	}
	if got, err := os.ReadFile(filepath.Join(root, "empty.txt")); err != nil || len(got) != 0 {
		t.Fatalf("empty create = %q (err=%v)", got, err)
	}
	res = dispatch(t, reg, "Write", `{"file_path":"empty.txt","content":"not empty"}`)
	if !res.IsError {
		t.Fatalf("duplicate create succeeded: %q", res.Content)
	}
	if got, err := os.ReadFile(filepath.Join(root, "empty.txt")); err != nil || len(got) != 0 {
		t.Fatalf("duplicate create changed empty file to %q (err=%v)", got, err)
	}
}

func TestWriteOverwriteStreamsLargeExistingFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.bin")
	const size = int64(16 * 1024 * 1024)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	before, revision, _, err := existingRevisionMetrics(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Bytes != size || before.Lines != 1 {
		t.Fatalf("large-file metrics = %+v", before)
	}

	res := dispatch(t, workerReg(root), "Write", fmt.Sprintf(
		`{"file_path":"large.bin","content":"small","policy":"overwrite","expected_revision":%q}`,
		revision))
	if res.IsError || !strings.Contains(res.Content, fmt.Sprintf("before: %d bytes, 1 lines", size)) {
		t.Fatalf("large overwrite = %q (err=%v)", res.Content, res.IsError)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "small" {
		t.Fatalf("large overwrite content = %q (err=%v)", got, err)
	}
}

func TestWriteCreateHonorsUmask(t *testing.T) {
	if os.Getenv("YCC_TEST_WRITE_UMASK") == "1" {
		syscall.Umask(0o077)
		root := t.TempDir()
		res := dispatch(t, workerReg(root), "Write", `{"file_path":"private.txt","content":"secret"}`)
		if res.IsError {
			t.Fatalf("Write: %s", res.Content)
		}
		info, err := os.Stat(filepath.Join(root, "private.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("created mode = %o, want 600 under umask 077", info.Mode().Perm())
		}
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestWriteCreateHonorsUmask$")
	cmd.Env = append(os.Environ(), "YCC_TEST_WRITE_UMASK=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("umask subprocess: %v\n%s", err, out)
	}
}

func TestEditReturnsBoundedChangedRegionReceipt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.txt")
	beforeRegion := strings.Repeat(strings.Repeat("b", 1000)+"\n", 100)
	afterRegion := strings.Repeat(strings.Repeat("a", 1000)+"\n", 120)
	before := "heading\ncontext\n" + beforeRegion + "tail\n"
	if err := os.WriteFile(path, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf(`{"file_path":"large.txt","old_string":%q,"new_string":%q}`, beforeRegion, afterRegion)
	res := dispatch(t, workerReg(root), "Edit", args)
	if res.IsError {
		t.Fatalf("Edit: %s", res.Content)
	}
	if len(res.Content) > maxMutationReceiptBytes || !strings.Contains(res.Content, "operation: edit") ||
		!strings.Contains(res.Content, "changed region: before lines 3-102 -> after lines 3-122") ||
		!strings.Contains(res.Content, "lines omitted") || !strings.Contains(res.Content, "[truncated]") ||
		!strings.Contains(res.Content, "revision (full-content sha256):") {
		t.Fatalf("bounded Edit receipt (%d bytes) = %q", len(res.Content), res.Content)
	}
	want := "heading\ncontext\n" + afterRegion + "tail\n"
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("Edit content mismatch (err=%v)", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("Edit mode = %v, want 0640", info.Mode())
	}
}

func TestReadOffsetLimit(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	dispatch(t, reg, "Write", `{"file_path":"n.txt","content":"l1\nl2\nl3\nl4\nl5"}`)
	res := dispatch(t, reg, "Read", `{"file_path":"n.txt","offset":2,"limit":2}`)
	if res.IsError || !strings.Contains(res.Content, "     2\tl2") || !strings.Contains(res.Content, "     3\tl3") {
		t.Fatalf("offset/limit Read = %q", res.Content)
	}
	if strings.Contains(res.Content, "l1") || strings.Contains(res.Content, "l4") {
		t.Fatalf("offset/limit returned out-of-window lines: %q", res.Content)
	}
}

func TestReadUTF8CRLFWindow(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "utf8.txt"), []byte("alpha\r\nβeta\r\n世界\r\nomega\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := dispatch(t, workerReg(root), "Read", `{"file_path":"utf8.txt","offset":2,"limit":2}`)
	if res.IsError {
		t.Fatalf("Read UTF-8/CRLF: %s", res.Content)
	}
	if !strings.HasPrefix(res.Content, "     2\tβeta\r\n     3\t世界\r\n") ||
		!strings.Contains(res.Content, "shown lines 2-3") || !strings.Contains(res.Content, "more: true") ||
		!strings.Contains(res.Content, "offset:4") {
		t.Fatalf("Read UTF-8/CRLF metadata = %q", res.Content)
	}
}

func TestReadUnterminatedLineAtExactBufferBoundary(t *testing.T) {
	root := t.TempDir()
	content := strings.Repeat("x", binarySampleBytes)
	if err := os.WriteFile(filepath.Join(root, "exact.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"exact.txt","limit":1}`)
	if res.IsError || !strings.HasPrefix(res.Content, "     1\t") || !strings.Contains(res.Content, "[line truncated]") {
		t.Fatalf("Read exact-buffer final line = %q (err=%v)", res.Content, res.IsError)
	}
	res = dispatch(t, reg, "Read", `{"file_path":"exact.txt","offset":2,"limit":1}`)
	if res.IsError || !strings.Contains(res.Content, "offset 2 is past end of file; 1 lines total") ||
		!strings.Contains(res.Content, "shown lines none") || !strings.Contains(res.Content, "more: false") {
		t.Fatalf("Read past exact-buffer final line = %q (err=%v)", res.Content, res.IsError)
	}
}

func TestReadHugeFileOnlyReadsWindow(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "huge.txt")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "first\n" + strings.Repeat("x", binarySampleBytes)
	if _, err := f.WriteString(prefix); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(512 * 1024 * 1024); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	res := dispatch(t, workerReg(root), "Read", `{"file_path":"huge.txt","limit":1}`)
	if res.IsError || !strings.HasPrefix(res.Content, "     1\tfirst\n") ||
		!strings.Contains(res.Content, "shown lines 1-1") || !strings.Contains(res.Content, "more: true") {
		t.Fatalf("Read huge window = %q (err=%v)", res.Content, res.IsError)
	}
}

func TestReadLongLineAndSourceLimit(t *testing.T) {
	root := t.TempDir()
	long := strings.Repeat("界", maxReadLineBytes) + "\nnext\n"
	if err := os.WriteFile(filepath.Join(root, "long.txt"), []byte(long), 0o644); err != nil {
		t.Fatal(err)
	}
	res := dispatch(t, workerReg(root), "Read", `{"file_path":"long.txt","limit":2}`)
	if res.IsError || !strings.Contains(res.Content, "[line truncated]") || !strings.Contains(res.Content, "     2\tnext") {
		t.Fatalf("Read long line = %q (err=%v)", res.Content, res.IsError)
	}
	if !utf8.ValidString(res.Content) {
		t.Fatalf("Read split UTF-8 in long line: %q", res.Content)
	}

	path := filepath.Join(root, "scan.txt")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("a", 64*1024)
	for written := 0; written <= maxReadSourceBytes; written += len(chunk) {
		if _, err := f.WriteString(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res = dispatch(t, reg, "Read", `{"file_path":"scan.txt","offset":1,"limit":1}`)
	if res.IsError || !strings.Contains(res.Content, "shown lines 1-1") || !strings.Contains(res.Content, "total lines unknown") ||
		!strings.Contains(res.Content, "Next byte range") || !strings.Contains(res.Content, "skip=8388608") || strings.Contains(res.Content, "Next: Read") {
		t.Fatalf("Read giant first line source limit = %q (err=%v)", res.Content, res.IsError)
	}
	res = dispatch(t, reg, "Read", `{"file_path":"scan.txt","offset":2,"limit":1}`)
	if res.IsError || !strings.Contains(res.Content, "shown lines none") || !strings.Contains(res.Content, "total lines unknown") ||
		!strings.Contains(res.Content, "Next byte range") || strings.Contains(res.Content, "Next: Read") {
		t.Fatalf("Read offset beyond source limit = %q (err=%v)", res.Content, res.IsError)
	}
}

func TestReadBinaryReturnsMetadata(t *testing.T) {
	root := t.TempDir()
	data := []byte{0x7f, 'E', 'L', 'F', 0, 1, 2, 0xff}
	if err := os.WriteFile(filepath.Join(root, "program.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	res := dispatch(t, workerReg(root), "Read", `{"file_path":"program.bin"}`)
	if res.IsError || !strings.Contains(res.Content, "contains binary data") ||
		!strings.Contains(res.Content, "size 8 bytes") || !strings.Contains(res.Content, "detected type") ||
		!strings.Contains(res.Content, "xxd -l 256") {
		t.Fatalf("Read binary = %q (err=%v)", res.Content, res.IsError)
	}
	if strings.Contains(res.Content, string(data)) {
		t.Fatalf("Read returned binary payload: %q", res.Content)
	}
}

func TestReadRejectsSpecialFilesPromptly(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("FIFO not supported: %v", err)
	}
	reg := workerReg(root)
	done := make(chan *gollama.ToolResult, 1)
	go func() {
		done <- reg.Dispatch(context.Background(), gollama.ToolCall{
			ID: "fifo", Type: "function",
			Function: gollama.ToolCallFunction{Name: "Read", Arguments: `{"file_path":"pipe"}`},
		})
	}()
	select {
	case res := <-done:
		if !res.IsError || !strings.Contains(res.Content, "not a regular file") || !strings.Contains(res.Content, "Use Bash") {
			t.Fatalf("Read FIFO = %q (err=%v)", res.Content, res.IsError)
		}
	case <-time.After(time.Second):
		t.Fatal("Read blocked opening a FIFO")
	}

	res := dispatch(t, reg, "Read", `{"file_path":"`+os.DevNull+`"}`)
	if !res.IsError || !strings.Contains(res.Content, "not a regular file") {
		t.Fatalf("Read device = %q (err=%v)", res.Content, res.IsError)
	}
}

func TestReadHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := workerReg(root).Dispatch(ctx, gollama.ToolCall{
		ID: "cancel", Type: "function",
		Function: gollama.ToolCallFunction{Name: "Read", Arguments: `{"file_path":"file.txt"}`},
	})
	if !res.IsError || !strings.Contains(res.Content, context.Canceled.Error()) {
		t.Fatalf("canceled Read = %q (err=%v)", res.Content, res.IsError)
	}
}

func TestReadCancellationDuringRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	source := readerFunc(func(p []byte) (int, error) {
		calls++
		n := copy(p, "hello\n")
		cancel()
		return n, nil
	})
	res := readTextWindow(ctx, source, int64(len("hello\n")), "cancel.txt", 1, 1, "")
	if !res.IsError || !strings.Contains(res.Content, context.Canceled.Error()) {
		t.Fatalf("Read canceled during source read = %q (err=%v)", res.Content, res.IsError)
	}
	if calls != 1 {
		t.Fatalf("source Read calls = %d, want 1", calls)
	}
}

func TestEditUniqueMatch(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	dispatch(t, reg, "Write", `{"file_path":"a.txt","content":"x x x"}`)

	// A non-unique old_string is an error and must not modify the file.
	res := dispatch(t, reg, "Edit", `{"file_path":"a.txt","old_string":"x","new_string":"y"}`)
	if !res.IsError || !strings.Contains(res.Content, "not unique") || !strings.Contains(res.Content, "found 3 matches") {
		t.Fatalf("expected non-unique error, got %q (err=%v)", res.Content, res.IsError)
	}
	if !strings.Contains(res.Content, "context") {
		t.Fatalf("multi-match error should guide to add context, got %q", res.Content)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "x x x" {
		t.Fatalf("file should be unchanged after multi-match error, got %q", got)
	}

	// A zero-match old_string returns a clear not-found error.
	res = dispatch(t, reg, "Edit", `{"file_path":"a.txt","old_string":"zzz","new_string":"y"}`)
	if !res.IsError || !strings.Contains(res.Content, "not found") {
		t.Fatalf("expected not-found error, got %q (err=%v)", res.Content, res.IsError)
	}

	// A unique old_string succeeds and applies the replacement.
	dispatch(t, reg, "Write", `{"file_path":"b.txt","content":"foo bar baz"}`)
	res = dispatch(t, reg, "Edit", `{"file_path":"b.txt","old_string":"bar","new_string":"qux"}`)
	if res.IsError {
		t.Fatalf("unique Edit: %s", res.Content)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "b.txt")); string(got) != "foo qux baz" {
		t.Fatalf("after unique Edit = %q", got)
	}
}

func TestPathConfinement(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	// Reads are unrestricted, but writes stay confined to the workspace.
	res := dispatch(t, reg, "Write", `{"file_path":"../../etc/ycc-test-escape","content":"x"}`)
	if !res.IsError || !strings.Contains(res.Content, "outside the workspace") {
		t.Fatalf("expected confinement rejection, got %q (err=%v)", res.Content, res.IsError)
	}
}

func TestBash(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	res := dispatch(t, reg, "Bash", `{"command":"echo hi > out.txt && cat out.txt"}`)
	if res.IsError || !strings.Contains(res.Content, "hi") {
		t.Fatalf("bash = %q (err=%v)", res.Content, res.IsError)
	}
	if _, err := os.Stat(filepath.Join(root, "out.txt")); err != nil {
		t.Fatalf("bash ran outside workspace root: %v", err)
	}
}

func TestBashLargeOutputKeepsUTF8HeadTail(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	res := dispatch(t, reg, "Bash", `{"command":"python3 -c \"print('HEAD界'); print('x'*70000); print('TAIL診断')\"; printf 'terminal diagnostic\\n' >&2; exit 7"}`)
	if res.IsError {
		t.Fatalf("Bash: %s", res.Content)
	}
	if !utf8.ValidString(res.Content) || !strings.Contains(res.Content, "HEAD界") || !strings.Contains(res.Content, "TAIL診断") ||
		!strings.Contains(res.Content, "terminal diagnostic") || !strings.Contains(res.Content, "exit status 7") {
		t.Fatalf("bounded Bash did not preserve UTF-8 head/tail: %q", res.Content)
	}
	if !strings.Contains(res.Content, "omitted") || !strings.Contains(res.Content, "budget 65536 bytes/2000 lines") ||
		!strings.Contains(res.Content, "full output not retained: this agent has no session output directory") {
		t.Fatalf("bounded Bash without an output directory did not say the output is not retained: %q", res.Content)
	}
	if meta := OutputMetadataOf(res); meta == nil || !meta.Truncated || meta.OutputFile != "" || meta.CapturedBytes <= maxBashBytes {
		t.Fatalf("capture metadata = %+v", meta)
	}
}

// An over-budget foreground capture is written to a file in the session's
// output directory; the result names it, and Read windows into it.
func TestBashLargeOutputIsSavedToANamedFile(t *testing.T) {
	root := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "output")
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, OutputDir: outDir})...)
	res := dispatch(t, reg, "Bash", `{"command":"seq 1 5000 | sed 's/^/line /'"}`)
	path := between(res.Content, "full output: ", " (use Read")
	if res.IsError || filepath.Dir(path) != outDir {
		t.Fatalf("bounded Bash did not name an output file in %s: %q", outDir, res.Content)
	}
	meta := OutputMetadataOf(res)
	if meta == nil || !meta.Truncated || meta.OutputFile != path || meta.CaptureLost != "" {
		t.Fatalf("capture metadata = %+v", meta)
	}
	data, err := os.ReadFile(path)
	if err != nil || digestHex(data) != meta.SHA256 || !strings.Contains(res.Content, "sha256 "+meta.SHA256) {
		t.Fatalf("output file sha256 %s, capture %+v, err %v", digestHex(data), meta, err)
	}
	window := dispatch(t, reg, "Read", fmt.Sprintf(`{"file_path":%q,"offset":2500,"limit":3}`, path))
	if window.IsError {
		t.Fatalf("Read window: %s", window.Content)
	}
	for _, want := range []string{"line 2500", "line 2501", "line 2502"} {
		if !strings.Contains(window.Content, want) {
			t.Fatalf("Read window lacks %q: %q", want, window.Content)
		}
	}
	if strings.Contains(window.Content, "line 2503") || strings.Contains(window.Content, "line 2499\n") {
		t.Fatalf("Read window exceeds offset/limit: %q", window.Content)
	}
	if small := dispatch(t, reg, "Bash", `{"command":"echo short"}`); OutputMetadataOf(small).OutputFile != "" || strings.Contains(small.Content, "full output:") {
		t.Fatalf("an in-budget result named an output file: %q", small.Content)
	}
	if entries, _ := os.ReadDir(outDir); len(entries) != 1 {
		t.Fatalf("output dir holds %d files, want only the over-budget capture", len(entries))
	}
}

// The session's output files are bounded: the oldest are evicted, and a later
// result names the evicted files so no result points at a missing file unsaid.
func TestBashOutputFileRetentionReportsEviction(t *testing.T) {
	old := maxSessionOutputBytes
	maxSessionOutputBytes = 150 * 1024
	t.Cleanup(func() { maxSessionOutputBytes = old })
	outDir := filepath.Join(t.TempDir(), "output")
	reg := New()
	reg.Add(Worker(&Workspace{Root: t.TempDir(), OutputDir: outDir})...)
	big := `{"command":"head -c 100000 /dev/zero | tr '\\0' x"}`
	first := dispatch(t, reg, "Bash", big)
	firstPath := OutputMetadataOf(first).OutputFile
	if firstPath == "" {
		t.Fatalf("first capture has no output file: %q", first.Content)
	}
	second := dispatch(t, reg, "Bash", big)
	secondPath := OutputMetadataOf(second).OutputFile
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("retention kept %s beyond the bound: %v", firstPath, err)
	}
	if _, err := os.Stat(secondPath); err != nil {
		t.Fatalf("retention evicted the newest capture: %v", err)
	}
	if !strings.Contains(second.Content, "evicted by the session's output retention") || !strings.Contains(second.Content, firstPath) {
		t.Fatalf("eviction was not reported: %q", second.Content)
	}
	if third := dispatch(t, reg, "Bash", `{"command":"echo later"}`); strings.Contains(third.Content, "evicted") {
		t.Fatalf("eviction was reported twice: %q", third.Content)
	}
}

func TestCommandPreviewTrimsSplitUTF8Boundaries(t *testing.T) {
	capture := newCommandCapture()
	_, _ = capture.Write([]byte(strings.Repeat("ab界", maxBashContentBytes/2)))
	res := commandResult(&Workspace{}, capture)
	if !utf8.ValidString(res.Content) || !strings.Contains(res.Content, "showing command head and tail") {
		t.Fatalf("command projection split UTF-8: %q", res.Content)
	}
}

func TestCommandPreviewManyShortLinesPreservesTerminalDiagnostic(t *testing.T) {
	capture := newCommandCapture()
	var output strings.Builder
	output.WriteString("HEAD\n")
	output.WriteString(strings.Repeat("x\n", 2998))
	output.WriteString("FINAL DIAGNOSTIC\n")
	_, _ = capture.Write([]byte(output.String()))
	res := commandResult(&Workspace{}, capture)
	if !strings.Contains(res.Content, "HEAD") || !strings.Contains(res.Content, "FINAL DIAGNOSTIC") {
		t.Fatalf("line-bounded preview lost useful head/tail output: %q", res.Content)
	}
	if !strings.Contains(res.Content, "omitted 2000 source bytes/1000 lines") {
		t.Fatalf("line-bounded preview source omission counts = %q", res.Content)
	}
}

func TestCommandPreviewInvalidHeadExpansionPreservesFinalDiagnostic(t *testing.T) {
	capture := newCommandCapture()
	data := append(bytes.Repeat([]byte{0xff}, 35*1024), []byte("FINAL DIAGNOSTIC\n")...)
	_, _ = capture.Write(data)
	_, head, tail, totalBytes, totalLines, _, _ := capture.snapshot()
	preview := commandPreview(head, tail, totalBytes, totalLines)
	if !utf8.ValidString(preview) || !strings.Contains(preview, "FINAL DIAGNOSTIC") {
		t.Fatalf("replacement-expanded head incorrectly removed diagnostic tail: %q", preview)
	}
	if !strings.Contains(preview, "omitted 14427 source bytes/0 lines") {
		t.Fatalf("replacement-expanded preview source accounting = %q", preview)
	}
}

func TestCommandResultNormalizesShortInvalidUTF8WithoutDuplicatingIt(t *testing.T) {
	capture := newCommandCapture()
	_, _ = capture.Write([]byte{'o', 'k', 0xff, '!'})
	res := commandResult(&Workspace{}, capture)
	if !utf8.ValidString(res.Content) || !strings.HasPrefix(res.Content, "ok�!") || strings.Contains(res.Content, "omitted") {
		t.Fatalf("short invalid UTF-8 was not normalized directly: %q", res.Content)
	}
}

func TestCommandPreviewBoundsInvalidUTF8AndCountsSourceBytes(t *testing.T) {
	capture := newCommandCapture()
	data := bytes.Repeat([]byte{0xff, 'x'}, maxBashContentBytes/2)
	_, _ = capture.Write(data)
	res := commandResult(&Workspace{}, capture)
	if !utf8.ValidString(res.Content) || len(res.Content) > maxBashBytes || !strings.Contains(res.Content, "source bytes") {
		t.Fatalf("invalid UTF-8 projection was not safely bounded: bytes=%d valid=%t result=%q", len(res.Content), utf8.ValidString(res.Content), res.Content)
	}
	if strings.Contains(res.Content, "omitted 0 source bytes") {
		t.Fatalf("replacement-expanded text was incorrectly counted as all source bytes shown: %q", res.Content)
	}
}

func TestCommandCaptureStorageLimitIsExplicit(t *testing.T) {
	capture := newCommandCapture()
	chunk := []byte(strings.Repeat("界", 1024))
	for written := 0; written <= maxCapturedCommandBytes; written += len(chunk) {
		_, _ = capture.Write(chunk)
	}
	res := commandResult(&Workspace{OutputDir: t.TempDir()}, capture)
	meta := OutputMetadataOf(res)
	if meta.CaptureLost == "" || !strings.Contains(res.Content, "first 4194304 bytes of output: "+meta.OutputFile) || !utf8.ValidString(res.Content) {
		t.Fatalf("oversize capture did not report loss safely: meta=%+v result=%q", meta, res.Content)
	}
	if info, err := os.Stat(meta.OutputFile); err != nil || info.Size() != maxCapturedCommandBytes {
		t.Fatalf("oversize capture file = %v, %v; want its first %d bytes", info, err, maxCapturedCommandBytes)
	}
}

func TestBashCustomForegroundTimeout(t *testing.T) {
	reg := workerReg(t.TempDir())
	start := time.Now()
	res := dispatch(t, reg, "Bash", `{"command":"sleep 2","timeout_s":1}`)
	if res.IsError || !strings.Contains(res.Content, "command timed out after 1s") {
		t.Fatalf("bash timeout = %q (err=%v)", res.Content, res.IsError)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("custom timeout took too long: %s", elapsed)
	}
}

// TestBashSurvivesEscapedGrandchild guards the hang where a command's grandchild
// escapes the process group via setsid and inherits the tool's stdout pipe, so
// CombinedOutput's read never reaches EOF and blocks long past the shell's exit
// (golang/go#23019). The shell returns immediately; the backgrounded setsid sleep
// keeps the pipe's write end open. With WaitDelay the dispatch must return
// promptly anyway rather than waiting out the grandchild.
func TestBashSurvivesEscapedGrandchild(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the bash tool's WaitDelay")
	}
	reg := workerReg(t.TempDir())
	done := make(chan *gollama.ToolResult, 1)
	go func() {
		// `setsid sleep 30 &` runs sleep in a new session (so the timeout's
		// process-group kill can't reach it) while inheriting the tool's stdout
		// pipe; the shell exits right after `echo`.
		done <- dispatch(t, reg, "Bash", `{"command":"setsid sleep 30 & echo started"}`)
	}()
	select {
	case res := <-done:
		if res.IsError || !strings.Contains(res.Content, "started") {
			t.Fatalf("bash = %q (err=%v)", res.Content, res.IsError)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("Bash dispatch hung on a grandchild holding the output pipe open")
	}
}

func TestFinishIsControl(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	res := dispatch(t, reg, "finish", `{"report":"done","handoff_jobs":[{"job_id":"job_2","purpose":"watch deploy"}]}`)
	ctrl := ControlOf(res)
	if ctrl == nil || !ctrl.Stop || ctrl.Report != "done" || len(ctrl.HandoffJobs) != 1 ||
		ctrl.HandoffJobs[0].ID != "job_2" || ctrl.HandoffJobs[0].Purpose != "watch deploy" {
		t.Fatalf("finish control = %+v", ctrl)
	}
	res = dispatch(t, reg, "finish", `{"report":"done","handoff_jobs":[{"job_id":"job_2","purpose":""}]}`)
	if !res.IsError || ControlOf(res) != nil {
		t.Fatalf("invalid watcher handoff stopped the run: %+v", res)
	}
}

func TestRequestIntegrationIsControl(t *testing.T) {
	reg := New()
	reg.Add(RequestIntegration())
	res := dispatch(t, reg, "request_integration", `{"report":"rebased and green"}`)
	ctrl := ControlOf(res)
	if ctrl == nil || !ctrl.Stop || ctrl.Blocked || ctrl.Report != "rebased and green" {
		t.Fatalf("request_integration control = %+v", ctrl)
	}
}

func TestUnknownTool(t *testing.T) {
	reg := workerReg(t.TempDir())
	res := dispatch(t, reg, "nope", `{}`)
	if !res.IsError {
		t.Fatal("expected error for unknown tool")
	}
}

func TestReportBlockedIsControl(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)

	// report_blocked with a reason stops the loop and marks the run blocked.
	res := dispatch(t, reg, "report_blocked", `{"reason":"which auth scheme?"}`)
	ctrl := ControlOf(res)
	if ctrl == nil || !ctrl.Stop || !ctrl.Blocked || ctrl.Report != "which auth scheme?" {
		t.Fatalf("report_blocked control = %+v", ctrl)
	}

	// Missing/empty reason is an error result, not a control stop.
	res = dispatch(t, reg, "report_blocked", `{}`)
	if !res.IsError || ControlOf(res) != nil {
		t.Fatalf("report_blocked without reason = %q (err=%v, ctrl=%+v)", res.Content, res.IsError, ControlOf(res))
	}
}

// 1x1 transparent PNG.
var tinyPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
	0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
}

func TestReadImageReturnsContentBlock(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "pic.png"), tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"pic.png"}`)
	if res.IsError {
		t.Fatalf("Read image: %s", res.Content)
	}
	if len(res.Images) != 1 {
		t.Fatalf("expected 1 image, got %d", len(res.Images))
	}
	if got, err := base64.StdEncoding.DecodeString(res.Images[0]); err != nil || len(got) != len(tinyPNG) {
		t.Fatalf("image payload roundtrip failed: err=%v len=%d", err, len(got))
	}
	if !strings.Contains(res.Content, "image/png") {
		t.Fatalf("expected media-type note in content, got %q", res.Content)
	}
}

func TestReadPDFReturnsDocument(t *testing.T) {
	root := t.TempDir()
	// Minimal PDF header is enough; the tool only base64-encodes the bytes.
	if err := os.WriteFile(filepath.Join(root, "doc.pdf"), []byte("%PDF-1.4\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"doc.pdf"}`)
	if res.IsError {
		t.Fatalf("Read pdf: %s", res.Content)
	}
	if len(res.Documents) != 1 || res.Documents[0].MediaType != "application/pdf" {
		t.Fatalf("expected 1 pdf document, got %+v", res.Documents)
	}
	if res.Documents[0].Base64 == "" {
		t.Fatal("expected base64 document payload")
	}
}

func TestReadOversizeMediaErrors(t *testing.T) {
	root := t.TempDir()
	big := make([]byte, maxMediaBytes+1)
	copy(big, tinyPNG)
	if err := os.WriteFile(filepath.Join(root, "huge.png"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"huge.png"}`)
	if !res.IsError || len(res.Images) != 0 {
		t.Fatalf("expected oversize error, got err=%v images=%d", res.IsError, len(res.Images))
	}
}

// TestReadDirectoryLists confirms Read on a directory returns its immediate
// entries (not an error) and marks subdirectories with a trailing '/'.
func TestReadDirectoryLists(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"."}`)
	if res.IsError {
		t.Fatalf("Read dir: %s", res.Content)
	}
	if !strings.Contains(res.Content, "subdir/") {
		t.Fatalf("expected subdir marked with trailing slash, got %q", res.Content)
	}
	if !strings.Contains(res.Content, "file.txt") || strings.Contains(res.Content, "file.txt/") {
		t.Fatalf("expected plain file entry, got %q", res.Content)
	}
}

// TestReadDirectoryTruncates confirms a directory with more than maxDirEntries
// entries is truncated with a clear indicator.
func TestReadDirectoryTruncates(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "big")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxDirEntries+5; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg := workerReg(root)
	res := dispatch(t, reg, "Read", `{"file_path":"big"}`)
	if res.IsError {
		t.Fatalf("Read big dir: %s", res.Content)
	}
	if !strings.Contains(res.Content, "[listing truncated after at most 1000 entries]") {
		t.Fatalf("expected bounded truncation indicator, got %q", res.Content)
	}
}

// File writes hold the worktree only for the write itself: a write that meets
// another scope's short section (a commit, a merge) waits for it instead of
// failing, and each write is claimed for the writer's attribution scope.
func TestFileWritesWaitForSectionAndClaimForScope(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ownership := workspacelease.NewService()
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, Ownership: ownership,
		MutationToken: ownership.NewScopedToken("s_writer", "session writer coordinator")})...)

	section, err := ownership.Acquire(root, ownership.NewToken("other session commit"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		section.Release()
	}()
	if got := dispatch(t, reg, "Write", `{"file_path":"pkg/a.go","content":"package pkg\n"}`); got.IsError {
		t.Fatalf("Write did not wait out a short section: %s", got.Content)
	}
	if got := dispatch(t, reg, "Edit", `{"file_path":"pkg/a.go","old_string":"pkg","new_string":"pkga"}`); got.IsError {
		t.Fatalf("Edit: %s", got.Content)
	}
	if err := os.WriteFile(filepath.Join(root, "theirs.go"), []byte("package theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := dispatch(t, reg, "Edit", `{"file_path":"theirs.go","old_string":"absent","new_string":"x"}`); !got.IsError {
		t.Fatal("Edit of a missing string succeeded")
	}
	claims := ownership.Claims(root)
	if got := claims["pkg/a.go"]; len(got) != 1 || got[0] != "s_writer" {
		t.Fatalf("claims = %v", claims)
	}
	if _, claimed := claims["theirs.go"]; claimed {
		t.Fatalf("a failed Edit claimed another writer's file: %v", claims)
	}
	if lease, err := ownership.Acquire(root, ownership.NewToken("probe")); err != nil {
		t.Fatalf("write retained the worktree after returning: %v", err)
	} else {
		lease.Release()
	}
}

// Shell commands cannot be intercepted, so their writes are attributed by
// bracketing snapshots: a file a command creates or changes is claimed for the
// command's scope, while a path another scope already claims is left to it
// (with an overlap claim).
func TestShellWritesAreClaimedForTheirScope(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ownership := workspacelease.NewService()
	other := ownership.NewScopedToken("s_other", "other session")
	ownership.RecordWrite(filepath.Join(root, "theirs.txt"), root, other)
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, Ownership: ownership,
		MutationToken: ownership.NewScopedToken("s_shell", "shell session")})...)
	if got := dispatch(t, reg, "Bash", `{"command":"echo gen > generated.txt && echo x > theirs.txt"}`); got.IsError {
		t.Fatalf("Bash: %s", got.Content)
	}
	claims := ownership.Claims(root)
	if got := claims["generated.txt"]; len(got) != 1 || got[0] != "s_shell" {
		t.Fatalf("generated.txt claims = %v", claims)
	}
	// theirs.txt stays s_other's; the shell session records only an overlap
	// claim, which keeps it out of its own changeset but shows s_other that
	// another session changed it.
	if mine, foreign := ownership.Split(root, "s_shell"); mine["theirs.txt"] || !foreign["theirs.txt"] {
		t.Fatalf("theirs.txt for s_shell: mine=%v foreign=%v", mine, foreign)
	}
	if mine, foreign := ownership.Split(root, "s_other"); !mine["theirs.txt"] || !foreign["theirs.txt"] {
		t.Fatalf("theirs.txt for s_other: mine=%v foreign=%v", mine, foreign)
	}
}

// A write to a path another scope already claims reports the overlap in the
// writer's tool result: directly for file tools, and for a shell when the other
// claim predates the command.
func TestOverlappingWritesReportNotices(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ownership := workspacelease.NewService()
	var got []workspacelease.Overlap
	ownership.SetOverlapNotifier(func(o workspacelease.Overlap) string {
		got = append(got, o)
		return "NOTICE " + o.Path
	})
	other := ownership.NewScopedToken("s_other", "other session")
	for _, name := range []string{"edited.txt", "shelled.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("theirs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ownership.RecordWrite(filepath.Join(root, name), root, other)
	}
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, Ownership: ownership,
		MutationToken: ownership.NewScopedToken("s_me", "my session")})...)
	if res := dispatch(t, reg, "Edit", `{"file_path":"edited.txt","old_string":"theirs","new_string":"mine"}`); res.IsError || !strings.Contains(res.Content, "NOTICE edited.txt") {
		t.Fatalf("Edit result lacks the overlap notice: %s", res.Content)
	}
	if res := dispatch(t, reg, "Bash", `{"command":"echo mine > shelled.txt && echo new > fresh.txt"}`); res.IsError || !strings.Contains(res.Content, "NOTICE shelled.txt") || strings.Contains(res.Content, "fresh.txt") {
		t.Fatalf("Bash result overlap notices wrong: %s", res.Content)
	}
	want := []workspacelease.Overlap{
		{Path: "edited.txt", Writer: "s_me", Others: []string{"s_other"}},
		{Path: "shelled.txt", Writer: "s_me", Others: []string{"s_other"}},
	}
	for i := range got {
		got[i].Worktree = ""
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overlaps = %+v, want %+v", got, want)
	}
}

// A claimant's shell rewrites its own file while another session's read-only
// shell starts and finishes inside that window (before the claimant's shell
// ends and renews its claim): the read-only shell records no
// overlap and sends no notice naming itself as the writer. A later shell write
// while no other session's shell runs settles an unattributed path on it.
func TestConcurrentShellOfClaimantIsNotBlamedOnReadOnlyShell(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	syncDir := t.TempDir()
	ownership := workspacelease.NewService()
	var overlaps []workspacelease.Overlap
	var mu sync.Mutex
	ownership.SetOverlapNotifier(func(o workspacelease.Overlap) string {
		mu.Lock()
		defer mu.Unlock()
		overlaps = append(overlaps, o)
		return "NOTICE " + o.Path
	})
	session := func(scope string) *Registry {
		reg := New()
		reg.Add(Worker(&Workspace{Root: root, Ownership: ownership,
			MutationToken: ownership.NewScopedToken(scope, scope)})...)
		return reg
	}
	owner, reader := session("s_owner"), session("s_reader")
	if res := dispatch(t, owner, "Write", `{"file_path":"owned.go","content":"package owned\n"}`); res.IsError {
		t.Fatalf("Write: %s", res.Content)
	}
	done := make(chan *gollama.ToolResult, 1)
	go func() {
		done <- dispatch(t, owner, "Bash", fmt.Sprintf(`{"command":%q}`, fmt.Sprintf(
			"touch %[1]s/started; while test ! -f %[1]s/reading; do sleep 0.02; done; echo 'package owned // v2' > owned.go; touch %[1]s/written; "+
				"while test ! -f %[1]s/read; do sleep 0.02; done", syncDir)))
	}()
	waitForFile(t, filepath.Join(syncDir, "started"))
	res := dispatch(t, reader, "Bash", fmt.Sprintf(`{"command":%q}`, fmt.Sprintf(
		"touch %[1]s/reading; while test ! -f %[1]s/written; do sleep 0.02; done; cat owned.go", syncDir)))
	if err := os.WriteFile(filepath.Join(syncDir, "read"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res.IsError || strings.Contains(res.Content, "NOTICE") || strings.Contains(res.Content, "[shell attribution]") {
		t.Fatalf("read-only Bash result: %s", res.Content)
	}
	if res := <-done; res.IsError || strings.Contains(res.Content, "NOTICE") {
		t.Fatalf("owner Bash result: %s", res.Content)
	}
	if len(overlaps) != 0 {
		t.Fatalf("overlaps recorded: %+v", overlaps)
	}
	if got := ownership.ClaimDetails(root)["owned.go"]; len(got) != 1 || got[0].Scope != "s_owner" || !got[0].Definite() {
		t.Fatalf("owned.go claims = %+v", got)
	}

	// An unattributed path is claimed definitely by the scope whose shell
	// writes it while no other session's shell runs.
	ownership.RecordUnattributed(root, []string{"gen.txt"})
	if res := dispatch(t, owner, "Bash", `{"command":"echo gen > gen.txt"}`); res.IsError || strings.Contains(res.Content, "[shell attribution]") {
		t.Fatalf("lone Bash: %s", res.Content)
	}
	if got := ownership.ClaimDetails(root)["gen.txt"]; len(got) != 1 || got[0].Scope != "s_owner" || !got[0].Definite() || ownership.Unattributed(root)["gen.txt"] {
		t.Fatalf("gen.txt claims after the lone write = %+v (unattributed %v)", got, ownership.Unattributed(root))
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

// A shell that rewrites, switches or stashes a HEAD that other live sessions
// share is told so in its result, naming them; fast-forward commits, read-only
// stash commands, quoted text, and a tree nobody else works in pass without a
// warning.
func TestSharedHeadRewritesAreSurfaced(t *testing.T) {
	env := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid"}
	sh := func(t *testing.T, dir, script string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
	}
	repo := func(t *testing.T) (string, string) {
		root := t.TempDir()
		sh(t, root, "git init -q -b main && echo a > a.txt && git add a.txt && git commit -qm one && echo b > a.txt && git commit -qam two")
		key, err := workspacelease.Canonical(root)
		if err != nil {
			t.Fatal(err)
		}
		return root, key
	}
	root, rootKey := repo(t)
	ownership := workspacelease.NewService()
	peers := map[string][]string{}
	ownership.SetSharedHeadPeers(func(worktree, scope string) []string {
		if scope != "s_me" {
			t.Errorf("peers asked for scope %q", scope)
		}
		return peers[worktree]
	})
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, Env: env, Ownership: ownership,
		MutationToken: ownership.NewScopedToken("s_me", "my session")})...)
	run := func(command string) string {
		t.Helper()
		res := dispatch(t, reg, "Bash", fmt.Sprintf(`{"command":%q}`, command))
		if res.IsError || strings.Contains(res.Content, "[exit:") {
			t.Fatalf("Bash %q: %s", command, res.Content)
		}
		return res.Content
	}
	// Nobody else works here: even an amend passes silently.
	if out := run("git commit -q --amend -m two-again"); strings.Contains(out, "[shared HEAD]") {
		t.Fatalf("warned with no other session: %s", out)
	}
	peers[rootKey] = []string{"s_other (working on 0001)"}
	other, otherKey := repo(t)
	check := func(command string, want ...string) {
		t.Helper()
		out := run(command)
		if testing.Verbose() {
			t.Logf("%q:\n%s", command, out)
		}
		if len(want) == 0 {
			if strings.Contains(out, "[shared HEAD]") {
				t.Errorf("%q warned: %s", command, out)
			}
			return
		}
		if !strings.Contains(out, "[shared HEAD]") {
			t.Errorf("%q did not warn: %s", command, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%q result lacks %q: %s", command, w, out)
			}
		}
	}
	mine := "this worktree: s_other (working on 0001)"
	check("echo c > a.txt && git commit -qam three")
	check("git commit -q --amend -m three-again", "While this command ran, branch main was rewritten (", mine)
	check("git reset -q --hard HEAD~1", "branch main was rewritten (", mine)
	check("echo d > a.txt && git stash -q && git stash pop -q", "This command runs git stash.", mine)
	check("git stash list && git -C . stash show || true")
	check("printf '%s\\n' 'git stash pop' \"git reset --hard\"")
	check("git stash -q", "the stash changed", mine)
	check("git stash pop -q", "the stash changed", mine)
	check("git checkout -q -b side", "HEAD moved from branch main (", mine)
	check("git checkout -q --detach", "to detached ", mine)
	check("git commit -q --allow-empty -m detached-tip")
	check("git checkout -q --detach HEAD~1", "detached HEAD moved from ", mine)
	check("git checkout -q -- a.txt && git switch -q --orphan fresh", "to branch fresh (no commits)", mine)
	check("git checkout -q main", "HEAD moved from branch fresh (no commits) to branch main (", mine)
	// Commands aimed at another worktree are watched there, and blame only it.
	peers[otherKey] = []string{"s_there"}
	delete(peers, rootKey)
	there := "share the HEAD, index and stash of "
	check("git -C '"+other+"' reset -q --hard HEAD~1", "branch main was rewritten (", there, "s_there")
	// Speculative directories from relative cds do not crowd out a named target.
	check("cd x; cd y; cd z; git status; git -C '"+other+"' commit -q --amend -m amended", "branch main was rewritten (", there, "s_there")
	check("cd "+other+" && echo e > a.txt && git stash -q && git stash pop -q", "This command may run git stash here", "s_there")
	peers[rootKey], peers[otherKey] = []string{"s_other"}, nil
	check("(cd "+other+"); echo g > a.txt && git stash -q && git stash pop -q", "This command may run git stash here", "s_other")
	// From outside any git worktree, targeted worktrees are still watched.
	plain := t.TempDir()
	outside := New()
	outside.Add(Worker(&Workspace{Root: plain, Env: env, Ownership: ownership,
		MutationToken: ownership.NewScopedToken("s_me", "my session")})...)
	res := dispatch(t, outside, "Bash", fmt.Sprintf(`{"command":%q}`, "git -C "+root+" reset -q --hard HEAD~1"))
	if res.IsError || !strings.Contains(res.Content, "branch main was rewritten (") || !strings.Contains(res.Content, "of "+root+": s_other") {
		t.Errorf("reset from outside a worktree: %s", res.Content)
	}
	check("echo f > " + other + "/a.txt && git -C " + other + " stash -q && git -C " + other + " stash pop -q")
}
