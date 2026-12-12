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

	"github.com/stretchr/testify/require"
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
