package harness

import (
	"bufio"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"

	"golang.org/x/sys/unix"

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

func openOperationLog(path string) (*os.File, os.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && info.Mode().IsRegular() {
		return file, info, nil
	}
	_ = file.Close()
	if err == nil {
		err = &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}

	return nil, nil, err
}

// SnapshotGroups folds the operation records through offset for inclusion
// in a checkpoint. Signalling always rechecks the group's identity against
// the OS, even when its record came from a checkpoint.
func SnapshotGroups(path string, offset int64) (map[string]OperationGroup, error) {
	f, _, err := openOperationLog(path)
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
	reader := bufio.NewReaderSize(r, 64<<10)
	var rec sessionRecordDTO
	for {
		line, err := groupRecord(reader)
		if errors.Is(err, io.EOF) {
			return latest, nil
		}
		if err != nil {
			return latest, fmt.Errorf("read operation groups: %w", err)
		}
		if len(line) == 0 || otherRecord(line) {
			continue
		}
		// Keep v1's wire semantics, including mixed-case and repeated
		// fields. A failed record is discarded wholesale, so we can
		// stop at the first error and skip v1's separate syntax pass.
		rec = sessionRecordDTO{}
		err = jsonv2.Unmarshal(line, &rec, json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))
		if err != nil || rec.Type != "operation" {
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
}

// The runner commits a record with its newline. An otherwise complete
// but unterminated JSON object cannot supersede the last durable status.
// Skip long canonical item records in chunks rather than buffering a
// multi-megabyte transcript line just to discard it.
func groupRecord(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == nil || errors.Is(err, io.EOF) && len(line) == 0 {
		return line, err
	}
	keep := !otherRecord(line)
	var all []byte
	for errors.Is(err, bufio.ErrBufferFull) {
		if keep {
			all = append(all, line...)
		}
		line, err = r.ReadSlice('\n')
	}
	if errors.Is(err, io.EOF) {
		return nil, io.ErrUnexpectedEOF
	}
	if err != nil || !keep {
		return nil, err
	}

	return append(all, line...), nil
}

// At startup we require the exact validated file. During shutdown our
// own appends may have grown it. A same-size rewrite is never an append.
func (cp Checkpoint) matchesLog(st os.FileInfo, starting bool) bool {
	if cp.File == nil || cp.Groups == nil || !os.SameFile(st, cp.File) ||
		cp.Offset <= 0 || cp.Offset > cp.File.Size() {
		return false
	}
	if st.Size() != cp.File.Size() {
		return !starting && st.Size() > cp.File.Size()
	}

	return st.ModTime().Equal(cp.File.ModTime())
}

// scanSession checks the supplied snapshot before skipping a byte. During
// this run the session lock permits only its own appends. A replacement,
// truncation or lost boundary always goes back to a complete scan.
func scanSession(path string, prefix Checkpoint, starting bool) (map[string]OperationGroup, Checkpoint) {
	f, st, err := openOperationLog(path)
	if err != nil {
		return nil, Checkpoint{}
	}
	defer f.Close()
	if !prefix.matchesLog(st, starting) || !recordEnd(f, prefix.Offset) {
		prefix = Checkpoint{}
	}
	groups, err := scanGroups(io.NewSectionReader(f, prefix.Offset, st.Size()-prefix.Offset), prefix.Groups)
	if err != nil || !recordEnd(f, st.Size()) {
		return groups, Checkpoint{}
	}

	return groups, Checkpoint{File: st, Offset: st.Size(), Groups: groups, Data: prefix.Data}
}
