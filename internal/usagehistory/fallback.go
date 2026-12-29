package usagehistory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	spillInterval = 30 * time.Second
	// closeTimeout bounds each disk step of a shutdown.
	closeTimeout = 5 * time.Second
)

// spillFile holds the unsaved batches of one recording session. It belongs on
// a different disk than the database.
type spillFile struct {
	Database  string    `json:"database"`
	Session   string    `json:"session"`
	StartedAt time.Time `json:"started_at"`
	Clean     bool      `json:"clean"`
	// Through is the time up to which the database and this file hold all usage.
	Through time.Time    `json:"through"`
	Batches []spillBatch `json:"batches"`
}

type spillBatch struct {
	Seq     int64       `json:"seq"`
	Through time.Time   `json:"through"`
	Lost    lostUsage   `json:"lost"`
	Rows    []spillRows `json:"rows"`
}

type spillRows struct {
	Key      rollupKey `json:"key"`
	Counters Counters  `json:"counters"`
}

func (s *Store) spillPath() string {
	return filepath.Join(s.fallbackDir, "usage-history-"+s.session+".json")
}

// guardFallback saves the buffer elsewhere while the database is failing. It
// runs apart from the writer, which may be stuck in a disk call.
func (s *Store) guardFallback() {
	ticker := time.NewTicker(spillInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			if s.Health().Status == HealthOK {
				continue
			}
			if errSpill := s.spill(false); errSpill != nil {
				log.WithError(errSpill).Error("usage history: cannot write the fallback file")
			}
		}
	}
}

// spill writes every unsaved batch to the fallback file.
func (s *Store) spill(clean bool) error {
	if s.fallbackDir == "" {
		return errors.New("no fallback directory is configured")
	}
	s.spillMu.Lock()
	defer s.spillMu.Unlock()
	file := spillFile{Database: s.path, Session: s.session, StartedAt: s.startedAt, Clean: clean, Through: s.now()}
	for _, b := range s.seal(true) {
		out := spillBatch{Seq: b.Seq, Through: b.Through, Lost: b.Lost, Rows: make([]spillRows, 0, len(b.Rows))}
		for key, counters := range b.Rows {
			out.Rows = append(out.Rows, spillRows{key, counters})
		}
		file.Batches = append(file.Batches, out)
	}
	if len(file.Batches) == 0 {
		return nil
	}
	data, errMarshal := json.Marshal(file)
	if errMarshal != nil {
		return fmt.Errorf("encode fallback file: %w", errMarshal)
	}
	if errMkdir := os.MkdirAll(s.fallbackDir, 0o700); errMkdir != nil {
		return fmt.Errorf("create fallback directory: %w", errMkdir)
	}
	if errWrite := writeFileSynced(s.spillPath(), data); errWrite != nil {
		return fmt.Errorf("write fallback file: %w", errWrite)
	}
	s.mu.Lock()
	s.spillSeq, s.spillThrough = file.Batches[len(file.Batches)-1].Seq, file.Through
	s.mu.Unlock()
	// The writer may have caught up in the meantime.
	return s.removeObsoleteSpill()
}

// removeObsoleteSpill deletes the fallback file once all its batches are saved.
// The caller holds spillMu, so the file cannot be replaced by a newer one.
func (s *Store) removeObsoleteSpill() error {
	s.mu.Lock()
	obsolete := s.spillSeq > 0 && (len(s.sealed) == 0 || s.sealed[0].Seq > s.spillSeq)
	if obsolete {
		s.spillSeq, s.spillThrough = 0, time.Time{}
	}
	s.mu.Unlock()
	if !obsolete {
		return nil
	}
	return removeIfExists(s.spillPath())
}

func removeIfExists(path string) error {
	if errRemove := os.Remove(path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		return errRemove
	}
	return nil
}

func writeFileSynced(path string, data []byte) error {
	tmp := path + ".tmp"
	file, errOpen := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if errOpen != nil {
		return errOpen
	}
	_, errWrite := file.Write(data)
	if errWrite == nil {
		errWrite = file.Sync()
	}
	if errWrite = errors.Join(errWrite, file.Close()); errWrite != nil {
		return errWrite
	}
	return os.Rename(tmp, path)
}

// replayFallback saves what earlier sessions could not. A file that cannot be
// replayed stays in place for the next start and never stops new recording.
func (s *Store) replayFallback() {
	if s.fallbackDir == "" {
		return
	}
	pattern := filepath.Join(s.fallbackDir, "usage-history-*")
	paths, errGlob := filepath.Glob(pattern + ".json")
	claimed, errClaimed := filepath.Glob(pattern + claimedSuffix)
	if errGlob = errors.Join(errGlob, errClaimed); errGlob != nil {
		log.WithError(errGlob).Error("usage history: list fallback files")
		return
	}
	for _, path := range append(claimed, paths...) {
		if path == s.spillPath() {
			continue
		}
		if errReplay := s.replayFile(path); errReplay != nil {
			log.WithError(errReplay).WithField("file", filepath.Base(path)).Error("usage history: fallback file not recovered")
		}
	}
}

// claimedSuffix marks a file that is being replayed. The next start picks up a
// claimed file whose replay did not finish.
const claimedSuffix = ".claimed"

func (s *Store) replayFile(path string) error {
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		return errRead
	}
	var file spillFile
	if errJSON := json.Unmarshal(data, &file); errJSON != nil {
		return errJSON
	}
	if file.Database != s.path {
		return fmt.Errorf("it belongs to the database %s", file.Database)
	}
	if file.Session == "" || len(file.Batches) == 0 {
		return errors.New("it has no session or no usage")
	}
	removable := true
	if !strings.HasSuffix(path, claimedSuffix) {
		// Its process may still run and write a newer file under the same name.
		// Move this one away, and read it again in case that just happened.
		claimed := strings.TrimSuffix(path, ".json") + "." + s.session + claimedSuffix
		errClaim := os.Rename(path, claimed)
		if errClaim == nil {
			return s.replayFile(claimed)
		}
		// A read-only directory can still be replayed. The file then has to stay,
		// and its batch numbers keep the next start from counting it again.
		log.WithError(errClaim).Warn("usage history: replaying a fallback file that cannot be moved")
		removable = false
	}
	tx, errBegin := s.db.Begin()
	if errBegin != nil {
		return errBegin
	}
	defer func() { _ = tx.Rollback() }()
	if errSession := beginSession(tx, file.Session, file.StartedAt); errSession != nil {
		return errSession
	}
	// Transcripts may already have supplied the same requests, and rollups
	// cannot tell. An interrupted import leaves rows without a recovered gap.
	var recovered bool
	through := file.Through.Unix()
	if errCheck := tx.QueryRow(`SELECT seq < ? AND (
			EXISTS (SELECT 1 FROM usage_gaps WHERE kind = ? AND start <= ? AND end > seen)
			OR EXISTS (SELECT 1 FROM usage_minute WHERE auth_index = ? AND bucket <= ? AND bucket + 60 > seen)
			OR EXISTS (SELECT 1 FROM usage_hour WHERE auth_index = ? AND bucket <= ? AND bucket + 3600 > seen))
		FROM usage_sessions WHERE id = ?`, file.Batches[len(file.Batches)-1].Seq, gapRecovered, through,
		importedAuthIndex, through, importedAuthIndex, through, file.Session).Scan(&recovered); errCheck != nil {
		return errCheck
	}
	if recovered {
		// Keep the session, whose unsaved time stays missing, and the file.
		if errCommit := tx.Commit(); errCommit != nil {
			return errCommit
		}
		skipped := path + ".skipped"
		return errors.Join(errors.New("transcripts were already imported for its period; kept as "+filepath.Base(skipped)), os.Rename(path, skipped))
	}
	var requests int64
	for _, saved := range file.Batches {
		b := batch{Seq: saved.Seq, Through: saved.Through, Lost: saved.Lost, Rows: make(map[rollupKey]Counters, len(saved.Rows))}
		for _, row := range saved.Rows {
			b.Rows[row.Key] = row.Counters
			requests += row.Counters.Requests
		}
		if errApply := applyBatch(tx, file.Session, &b); errApply != nil {
			return errApply
		}
	}
	if _, errSeen := tx.Exec(`UPDATE usage_sessions SET seen = MAX(seen, ?), clean = MAX(clean, ?) WHERE id = ?`, file.Through.Unix(), file.Clean, file.Session); errSeen != nil {
		return errSeen
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return errCommit
	}
	log.WithField("requests", requests).Info("usage history: recovered usage from a fallback file")
	if !removable {
		return nil
	}
	return removeIfExists(path)
}
