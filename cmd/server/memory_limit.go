package main

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	log "github.com/sirupsen/logrus"
)

// containerMemoryShare is the part of a container's memory limit the Go runtime
// may use before it collects garbage more eagerly. The rest is left for file
// buffers and memory outside the runtime.
const containerMemoryShare = 0.85

// applyContainerMemoryLimit tells the Go runtime about the memory limit of its
// container. Without it, garbage may grow as large as the live data, and the
// kernel kills the process although most of its memory could be freed. An
// explicit GOMEMLIMIT wins.
func applyContainerMemoryLimit(cgroupRoot, cgroupFile string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	limit, ok := containerMemoryLimit(cgroupRoot, cgroupFile)
	if !ok {
		return
	}
	target := int64(float64(limit) * containerMemoryShare)
	debug.SetMemoryLimit(target)
	log.Infof("memory: container limit %d MiB, Go memory limit %d MiB", limit>>20, target>>20)
}

// containerMemoryLimit reads the cgroup v2 limit of this process.
func containerMemoryLimit(cgroupRoot, cgroupFile string) (int64, bool) {
	data, errRead := os.ReadFile(cgroupFile)
	if errRead != nil {
		return 0, false
	}
	for line := range strings.Lines(string(data)) {
		path, found := strings.CutPrefix(strings.TrimSpace(line), "0::")
		if !found {
			continue
		}
		raw, errLimit := os.ReadFile(filepath.Join(cgroupRoot, path, "memory.max"))
		if errLimit != nil {
			return 0, false
		}
		// "max" means unlimited and does not parse.
		limit, errParse := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		return limit, errParse == nil && limit > 0 && limit < math.MaxInt64
	}
	return 0, false
}
