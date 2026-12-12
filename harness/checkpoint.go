package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"

	"github.com/viktordanov/uagent/core"
)

// CheckpointBackend can restore a validated, durable session prefix under
// the session lock. A miss returns the zero Checkpoint. Implementations
// must bind Data and Groups to the same log identity and prefix contents.
type CheckpointBackend interface {
	PrepareCheckpoint(ctx context.Context, req core.Request, sessionsDir string) Checkpoint
}

// Checkpoint lets one validation serve the orphan scan and the backend.
// File describes the whole file at validation. Offset is the byte just
// after the checkpointed prefix, ending in a newline.
type Checkpoint struct {
	File   os.FileInfo
	Offset int64
	Groups map[string]OperationGroup
	Data   any
}

// OperationGroup holds the last process identity and status recorded for
// an operation. A later update need not include its process identity.
type OperationGroup struct {
	Status string
	PGID   int
	Start  string
}

// SnapshotGroups folds the operation records through offset for inclusion
// in a checkpoint. Signalling always rechecks the group's identity against
// the OS, even when its record came from a checkpoint.
func SnapshotGroups(path string, offset int64) (map[string]OperationGroup, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open operations: %w", err)
	}
	defer f.Close()
	if !recordEnd(f, offset) {
		return nil, errors.New("invalid operations boundary")
	}

	return scanGroups(io.NewSectionReader(f, 0, offset), nil)
}

func recordEnd(f *os.File, offset int64) bool {
	var last [1]byte
	if offset <= 0 {
		return false
	}
	_, err := f.ReadAt(last[:], offset-1)
	return err == nil && last[0] == '\n'
}

func scanGroups(r io.Reader, prefix map[string]OperationGroup) (map[string]OperationGroup, error) {
	latest := maps.Clone(prefix)
	if latest == nil {
		latest = map[string]OperationGroup{}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), math.MaxInt)
	for sc.Scan() {
		line := sc.Bytes()
		var rec sessionRecordDTO
		if otherRecord(line) || json.Unmarshal(line, &rec) != nil || rec.Type != "operation" {
			continue
		}
		op := rec.Data.Operation
		state := latest[op.ID]
		if op.State.ProcessGroupID != 0 {
			state.PGID, state.Start = op.State.ProcessGroupID, op.State.ProcessGroupStart
		}
		if state.PGID != 0 {
			state.Status = op.Status
			latest[op.ID] = state
		}
	}
	if err := sc.Err(); err != nil {
		return latest, fmt.Errorf("read operation groups: %w", err)
	}

	return latest, nil
}

// scanSession checks the supplied snapshot before skipping a byte. During
// this run the session lock permits only its own appends. A replacement,
// truncation or lost boundary always goes back to a complete scan.
func scanSession(path string, prefix Checkpoint, starting bool) (map[string]OperationGroup, Checkpoint) {
	f, err := os.Open(path)
	if err != nil {
		return nil, Checkpoint{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		groups, _ := scanGroups(f, nil)
		return groups, Checkpoint{}
	}
	if prefix.File == nil || prefix.Groups == nil || !os.SameFile(st, prefix.File) || st.Size() < prefix.Offset ||
		(starting && (st.Size() != prefix.File.Size() || !st.ModTime().Equal(prefix.File.ModTime()))) ||
		!recordEnd(f, prefix.Offset) {
		prefix = Checkpoint{}
	}
	groups, err := scanGroups(io.NewSectionReader(f, prefix.Offset, st.Size()-prefix.Offset), prefix.Groups)
	if err != nil || !recordEnd(f, st.Size()) {
		return groups, Checkpoint{}
	}

	return groups, Checkpoint{File: st, Offset: st.Size(), Groups: groups, Data: prefix.Data}
}
