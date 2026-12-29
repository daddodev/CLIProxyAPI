package usagehistory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	last := file.Batches[len(file.Batches)-1].Seq
	s.mu.Lock()
	// The writer may have caught up in the meantime.
	obsolete := len(s.sealed) == 0 || s.sealed[0].Seq > last
	if !obsolete {
		s.spillSeq, s.spillThrough = last, file.Through
	}
	s.mu.Unlock()
	if obsolete {
		s.removeSpill()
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

// removeSpill deletes a fallback file whose batches are all saved. A file that
// survives is harmless: its batch numbers are already in the database.
func (s *Store) removeSpill() {
	errRemove := within(closeTimeout, func() error { return os.Remove(s.spillPath()) })
	if errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		log.WithError(errRemove).Warn("usage history: remove fallback file")
	}
}

// replayFallback saves what earlier sessions could not. A file that cannot be
// replayed stays in place for the next start and never stops new recording.
func (s *Store) replayFallback() {
	if s.fallbackDir == "" {
		return
	}
	paths, errGlob := filepath.Glob(filepath.Join(s.fallbackDir, "usage-history-*.json"))
	if errGlob != nil {
		log.WithError(errGlob).Error("usage history: list fallback files")
		return
	}
	for _, path := range paths {
		if path == s.spillPath() {
			continue
		}
		if errReplay := s.replayFile(path); errReplay != nil {
			log.WithError(errReplay).WithField("file", filepath.Base(path)).Error("usage history: fallback file not recovered")
		}
	}
}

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
	tx, errBegin := s.db.Begin()
	if errBegin != nil {
		return errBegin
	}
	defer func() { _ = tx.Rollback() }()
	if errSession := beginSession(tx, file.Session, file.StartedAt); errSession != nil {
		return errSession
	}
	// Transcripts may already have supplied the same requests, and rollups
	// cannot tell. Keep the file for a decision by hand.
	var recovered bool
	if errCheck := tx.QueryRow(`SELECT seq < ? AND EXISTS (SELECT 1 FROM usage_gaps WHERE kind = ? AND start <= ? AND end > seen)
		FROM usage_sessions WHERE id = ?`, file.Batches[len(file.Batches)-1].Seq, gapRecovered, file.Through.Unix(), file.Session).Scan(&recovered); errCheck != nil {
		return errCheck
	}
	if recovered {
		return errors.Join(errors.New("its period was already recovered from transcripts; kept as "+filepath.Base(path)+".skipped"), os.Rename(path, path+".skipped"))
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
	return os.Remove(path)
}
