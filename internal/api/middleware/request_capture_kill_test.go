package middleware

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

const captureHelperDir = "CAPTURE_HELPER_LOGS_DIR"

func captureRouter(logsDir string, handler gin.HandlerFunc) *gin.Engine {
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logging.NewFileRequestLogger(false, logsDir, "", 10)))
	router.POST("/v1/messages", handler)
	return router
}

func captures(t *testing.T, logsDir string) []string {
	t.Helper()
	found, errGlob := filepath.Glob(filepath.Join(logsDir, "request-captures-*", "request-log-parts-*", "*"))
	if errGlob != nil {
		t.Fatal(errGlob)
	}
	return found
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestCaptureHelperProcess is the server that the next test kills.
func TestCaptureHelperProcess(t *testing.T) {
	logsDir := os.Getenv(captureHelperDir)
	if logsDir == "" {
		t.Skip("only runs as a helper process")
	}
	server := httptest.NewServer(captureRouter(logsDir, func(c *gin.Context) {
		_, _ = io.Copy(io.Discard, c.Request.Body)
		select {} // The request never finishes.
	}))
	fmt.Println("listening " + server.URL)
	select {}
}

func TestKilledProcessLeavesNoCapturesBehind(t *testing.T) {
	logsDir := t.TempDir()
	helper := exec.Command(os.Args[0], "-test.run=^TestCaptureHelperProcess$")
	helper.Env = append(os.Environ(), captureHelperDir+"="+logsDir)
	output, errPipe := helper.StdoutPipe()
	if errPipe != nil {
		t.Fatal(errPipe)
	}
	if errStart := helper.Start(); errStart != nil {
		t.Fatal(errStart)
	}
	defer func() { _ = helper.Process.Kill() }()
	var url string
	for lines := bufio.NewScanner(output); url == "" && lines.Scan(); {
		url, _ = strings.CutPrefix(lines.Text(), "listening ")
		if !strings.HasPrefix(url, "http") {
			url = "" // Gin prints its own lines first.
		}
	}
	if url == "" {
		t.Fatal("the helper process did not start")
	}
	body := bytes.Repeat([]byte("x"), 2*int(maxErrorOnlyCapturedRequestBodyBytes))
	go func() {
		if resp, errPost := http.Post(url+"/v1/messages", "application/json", bytes.NewReader(body)); errPost == nil {
			_ = resp.Body.Close()
		}
	}()
	complete := func() bool {
		found := captures(t, logsDir)
		if len(found) != 1 {
			return false
		}
		info, errStat := os.Stat(found[0])
		return errStat == nil && info.Size() == int64(len(body))
	}
	eventually(t, "the capture", complete)

	// Another process that starts now must leave the live request alone.
	logging.NewFileRequestLogger(false, logsDir, "", 10)
	time.Sleep(200 * time.Millisecond)
	if !complete() {
		t.Fatal("the capture of a live request was removed")
	}

	if errKill := helper.Process.Kill(); errKill != nil {
		t.Fatal(errKill)
	}
	_ = helper.Wait()
	if !complete() {
		t.Fatal("the test needs a leftover capture")
	}
	logging.NewFileRequestLogger(false, logsDir, "", 10)
	eventually(t, "the cleanup", func() bool {
		entries, errRead := os.ReadDir(logsDir)
		return errRead == nil && len(entries) == 0
	})
}

func TestRequestSurvivesAnUnwritableLogDirectory(t *testing.T) {
	logsDir := filepath.Join(t.TempDir(), "logs")
	if errWrite := os.WriteFile(logsDir, nil, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	body := strings.Repeat("x", 2*int(maxErrorOnlyCapturedRequestBodyBytes))
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		router := captureRouter(logsDir, func(c *gin.Context) {
			received, errRead := io.ReadAll(c.Request.Body)
			if errRead != nil || string(received) != body {
				t.Errorf("handler received %d bytes, err = %v", len(received), errRead)
			}
			c.String(status, "answer")
		})
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if recorder.Code != status || recorder.Body.String() != "answer" {
			t.Fatalf("response = %d %q", recorder.Code, recorder.Body)
		}
	}
}
