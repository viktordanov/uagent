package harness

import (
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCheckpointScanPreservesGroupIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	pgid, start := liveGroup(t)
	other, otherStart := liveGroup(t)
	prefix := strings.Join([]string{
		operationLine("pre", "running", pgid, start),
		operationLine("wrong", "running", other, "old-identity"),
		operationLine("late", "running", other, otherStart),
		itemLine(1, 1<<18),
	}, "\n") + "\n"
	tail := operationLine("pre", "completed", 0, "") + "\n" + operationLine("late", "running", 0, "") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(prefix+tail), 0o600))
	offset := int64(len(prefix))
	groups, err := SnapshotGroups(path, offset)
	require.NoError(t, err)
	file, err := os.Stat(path)
	require.NoError(t, err)
	ck := Checkpoint{File: file, Offset: offset, Groups: groups, Data: "restored"}
	got, checked := scanSession(path, ck, true)
	full, _ := scanSession(path, Checkpoint{}, true)
	require.True(t, maps.Equal(full, got))
	require.Equal(t, "restored", checked.Data)
	require.Equal(t, "running", groups["pre"].Status)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.ElementsMatch(t, []int{other}, verifiedGroups(got, log))
	appended := operationLine("late", "completed", 0, "") + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Empty(t, liveOperationGroups(path, log, checked))
	_, changed := scanSession(path, ck, true)
	require.Nil(t, changed.Data)
}

func TestCheckpointScanFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	before := operationLine("pre", "running", 512, "fake") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	file, err := os.Stat(path)
	require.NoError(t, err)
	offset := int64(len(before))
	_, err = SnapshotGroups(path, offset-2)
	require.Error(t, err)
	ck := Checkpoint{File: file, Offset: offset - 2, Groups: map[string]OperationGroup{}, Data: "stale"}
	latest, checked := scanSession(path, ck, true)
	require.Nil(t, checked.Data)
	require.Equal(t, 512, latest["pre"].PGID)
	ck.Offset = offset
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	latest, checked = scanSession(path, ck, true)
	require.Nil(t, checked.Data)
	require.Equal(t, 512, latest["pre"].PGID)
}

func BenchmarkCheckpointGroups(b *testing.B) {
	var raw strings.Builder
	for i := range 2000 {
		raw.WriteString(itemLine(i, 20<<10) + "\n")
		if i%10 == 0 {
			id := fmt.Sprintf("op-%d", i)
			raw.WriteString(operationLine(id, "running", 4242, "boot/1") + "\n")
			raw.WriteString(operationLine(id, "completed", 0, "") + "\n")
		}
	}
	offset := int64(raw.Len())
	raw.WriteString(itemLine(2001, 1000) + "\n")
	path := filepath.Join(b.TempDir(), "session.jsonl")
	require.NoError(b, os.WriteFile(path, []byte(raw.String()), 0o600))
	file, err := os.Stat(path)
	require.NoError(b, err)
	groups, err := SnapshotGroups(path, offset)
	require.NoError(b, err)
	ck := Checkpoint{File: file, Offset: offset, Groups: groups}
	b.ReportAllocs()
	for b.Loop() {
		scanSession(path, ck, true)
	}
}

func TestCheckpointScanIgnoresUncommittedOperation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	prefix := operationLine("cmd", "running", 321, "synthetic") + "\n"
	completed := operationLine("cmd", "completed", 0, "")
	require.NoError(t, os.WriteFile(path, []byte(prefix+completed), 0600))
	offset := int64(len(prefix))
	groups, err := SnapshotGroups(path, offset)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	for _, cp := range []Checkpoint{{}, {File: info, Offset: offset, Groups: groups, Data: "cached"}} {
		latest, checked := scanSession(path, cp, true)
		require.Equal(t, "running", latest["cmd"].Status, "the final marker lacks its commit newline")
		require.Equal(t, 321, latest["cmd"].PGID)
		require.Nil(t, checked.Data)
	}
	require.NoError(t, os.WriteFile(path, []byte(prefix+completed+"\n"), 0600))
	latest, _ := scanSession(path, Checkpoint{}, true)
	require.Equal(t, "completed", latest["cmd"].Status)
}

func TestCheckpointScanLongRecords(t *testing.T) {
	// A continuation of an item may look like an operation. Consume the
	// whole line. A real operation with its identity in a later chunk is kept.
	first := operationLine("first", "running", 42, "synthetic")
	long := operationLine("next", "running", 43, strings.Repeat("x", 130<<10))
	item := itemLine(5, 2<<20)
	text := first + "\n" + item + "\n" + long + "\n"
	got, err := scanGroups(strings.NewReader(text), nil)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, 42, got["first"].PGID)
	require.Equal(t, 43, got["next"].PGID)
	require.Len(t, got["next"].Start, 130<<10)
	for _, tail := range []string{long, item, strings.Repeat("x", 64<<10)} {
		got, err := scanGroups(strings.NewReader(first+"\n"+tail), nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Len(t, got, 1)
	}
}

func TestCheckpointScanRejectsReplacedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	before := operationLine("pre", "running", 512, "fake") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	_, ck := scanSession(path, Checkpoint{}, true)
	require.NotNil(t, ck.File)
	ck.Data = "stale"
	changed := operationLine("pre", "running", 731, "fake") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o600))
	newTime := ck.File.ModTime().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, newTime, newTime))
	for _, starting := range []bool{false, true} {
		got, checked := scanSession(path, ck, starting)
		require.Equal(t, 731, got["pre"].PGID)
		require.Nil(t, checked.Data)
	}
	saved := path + ".saved"
	require.NoError(t, os.Rename(path, saved))
	require.NoError(t, os.Symlink(saved, path))
	got, checked := scanSession(path, ck, true)
	require.Empty(t, got)
	require.Nil(t, checked.Data)
	_, err := SnapshotGroups(path, ck.Offset)
	require.Error(t, err)
}

func TestCheckpointScanRejectsPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	ready := make(chan error, 1)
	go func() {
		_, err := SnapshotGroups(path, 1)
		ready <- err
	}()
	select {
	case err := <-ready:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		if f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("reading operations blocked on a named pipe")
	}
}

func TestCheckpointScanEscapedRecordType(t *testing.T) {
	line := operationLine("op", "running", 11, "test")
	escaped := strings.Replace(line, "operation", `oper\u0061tion`, 1)
	got, err := scanGroups(strings.NewReader(escaped+"\n"), nil)
	require.NoError(t, err)
	require.Equal(t, 11, got["op"].PGID)
}

func TestScanGroupsAcceptsLegacyRecordsAndResetsBetweenLines(t *testing.T) {
	log := strings.Join([]string{
		operationLine("cmd", "running", 42, "original"),
		`{"TYPE":"operation","DATA":{"operation":{"ID":"cmd","status":"unknown","Status":"failed","State":{"processgroupid":43,"ProcessGroupStart":"new"}}}}`,
		`{"type":"operation","data":{"Operation":{"ID":"other","Status":"running"}}}`,
		operationLine("cmd", "running", 55, "bad") + "garbage",
		`{"type":"operation","data":{"Operation":{"ID":"cmd","State":{"ProcessGroupID":"55"}}}}`,
		`{"type":"operation","data":{"Operation":{"ID":"cmd","Status":null,"status":"completed"}}}`,
		operationLine("last", "running", 47, "ok"),
		"",
	}, "\n")
	got, err := scanGroups(strings.NewReader(log), nil)
	require.NoError(t, err)
	require.Equal(t, map[string]OperationGroup{
		"cmd":  {Status: "completed", PGID: 43, Start: "new"},
		"last": {Status: "running", PGID: 47, Start: "ok"},
	}, got)
}
