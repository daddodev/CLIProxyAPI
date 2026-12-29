package logging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

const (
	// maxCaptureBytes limits what all unfinished captures may hold on disk.
	// Captures only serve logs, so a request beyond it proceeds without one.
	maxCaptureBytes = 512 << 20
	// captureRunPrefix names the directory with one process's captures. The
	// process holds a lock on "<directory>.lock" for as long as it lives.
	captureRunPrefix = "request-captures-"
	// capturePartsPrefix names one capture. Versions without a run directory
	// put these directly into the log directory.
	capturePartsPrefix = "request-log-parts-"
	// unlockedCaptureAge is how long a capture without a run directory must be
	// untouched before it counts as left behind.
	unlockedCaptureAge = time.Hour
	// looseBodyAge is the same for the temporary files of streaming request
	// logs. A request body file is not touched again while its request runs.
	looseBodyAge = 24 * time.Hour
)

// ErrCaptureLimit reports that a capture was dropped to bound disk use.
var ErrCaptureLimit = errors.New("request captures already use their disk limit")

var captureBytes atomic.Int64

func reserveCaptureBytes(n int64) error {
	if captureBytes.Add(n) > maxCaptureBytes {
		captureBytes.Add(-n)
		return ErrCaptureLimit
	}
	return nil
}

// captureRun is a directory with open captures of this process.
type captureRun struct {
	dir string
	// lock marks the directory as live. The system releases it when the process
	// ends, however it ends.
	lock *flock.Flock
	open int
}

var (
	captureRunsMu sync.Mutex
	captureRuns   = make(map[string]*captureRun)
)

// openCaptureDir creates a directory for one capture below logsDir. The run
// directory is locked before it exists, so no other process can mistake it for
// a leftover. closeCaptureDir removes both once they are no longer needed.
func openCaptureDir(logsDir, prefix string) (string, error) {
	logsDir = filepath.Clean(logsDir)
	captureRunsMu.Lock()
	defer captureRunsMu.Unlock()
	run := captureRuns[logsDir]
	if run == nil {
		run = &captureRun{dir: filepath.Join(logsDir, captureRunPrefix+uuid.NewString())}
		run.lock = flock.New(run.dir + ".lock")
		if locked, errLock := run.lock.TryLock(); errLock != nil || !locked {
			return "", errors.Join(errors.New("lock request captures"), errLock)
		}
		captureRuns[logsDir] = run
	}
	run.open++
	dir, errCreate := "", os.MkdirAll(run.dir, 0o755)
	if errCreate == nil {
		dir, errCreate = os.MkdirTemp(run.dir, capturePartsPrefix+prefix+"-*")
	}
	if errCreate != nil {
		return "", errors.Join(errCreate, run.releaseLocked(logsDir))
	}
	return dir, nil
}

// closeCaptureDir removes a directory made by openCaptureDir.
func closeCaptureDir(logsDir, dir string) error {
	errRemove := os.RemoveAll(dir)
	logsDir = filepath.Clean(logsDir)
	captureRunsMu.Lock()
	defer captureRunsMu.Unlock()
	if run := captureRuns[logsDir]; run != nil {
		errRemove = errors.Join(errRemove, run.releaseLocked(logsDir))
	}
	return errRemove
}

func (r *captureRun) releaseLocked(logsDir string) error {
	if r.open--; r.open > 0 {
		return nil
	}
	delete(captureRuns, logsDir)
	return r.remove()
}

// remove deletes the directory before it gives up the lock. The lock file goes
// last, because Windows does not delete open files.
func (r *captureRun) remove() error {
	errRemove := errors.Join(os.RemoveAll(r.dir), r.lock.Unlock())
	if errLockFile := os.Remove(r.lock.Path()); errLockFile != nil && !os.IsNotExist(errLockFile) {
		errRemove = errors.Join(errRemove, errLockFile)
	}
	return errRemove
}

// cleanCaptures removes leftovers at startup, and once more when those that
// looked too recent have aged.
func cleanCaptures(logsDir string) {
	if removeOrphanedCaptures(logsDir) {
		time.Sleep(unlockedCaptureAge)
		removeOrphanedCaptures(logsDir)
	}
}

// removeOrphanedCaptures deletes what processes that ended in the middle of a
// request left behind. Captures of a live process, this one included, stay. It
// reports whether it left something because it was too recent to judge.
func removeOrphanedCaptures(logsDir string) (undecided bool) {
	entries, errRead := os.ReadDir(logsDir)
	if errRead != nil {
		if !os.IsNotExist(errRead) {
			log.WithError(errRead).Warn("failed to look for leftover request captures")
		}
		return false
	}
	removed := 0
	for _, entry := range entries {
		path := filepath.Join(logsDir, entry.Name())
		var errRemove error
		switch {
		case !entry.IsDir():
			loose := strings.HasSuffix(entry.Name(), ".tmp") &&
				(strings.HasPrefix(entry.Name(), "request-body-") || strings.HasPrefix(entry.Name(), "response-body-"))
			if info, errInfo := entry.Info(); !loose || errInfo != nil || time.Since(info.ModTime()) < looseBodyAge {
				continue
			}
			errRemove = os.Remove(path)
		case strings.HasPrefix(entry.Name(), captureRunPrefix):
			orphan := captureRun{dir: path, lock: flock.New(path + ".lock")}
			if locked, errLock := orphan.lock.TryLock(); errLock != nil || !locked {
				continue
			}
			errRemove = orphan.remove()
		case strings.HasPrefix(entry.Name(), capturePartsPrefix):
			if info, errInfo := entry.Info(); errInfo != nil || time.Since(info.ModTime()) < unlockedCaptureAge {
				undecided = true
				continue
			}
			errRemove = os.RemoveAll(path)
		default:
			continue
		}
		if errRemove != nil {
			log.WithError(errRemove).Warn("failed to remove leftover request captures")
			continue
		}
		removed++
	}
	if removed > 0 {
		log.Infof("removed %d leftover request captures", removed)
	}
	return undecided
}
