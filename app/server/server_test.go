package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// setupTestDir creates a temp directory with fake episode directories and files.
func setupTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	// create episode directories with recording files
	episodes := map[string][]string{
		"999": {"rt999_2025-01-01.mp3", "rt999_2025-01-02.mp3"},
		"998": {"rt998_2025-01-03.mp3"},
	}
	for ep, files := range episodes {
		epDir := filepath.Join(dir, ep)
		require.NoError(t, os.Mkdir(epDir, 0o750))
		for _, f := range files {
			require.NoError(t, os.WriteFile(filepath.Join(epDir, f), []byte("fake mp3 data for "+f), 0o600))
		}
	}

	return dir
}

func newTestServer(t *testing.T, dir string) *Server {
	t.Helper()
	return NewServer("0", dir, "", nil, nil, nil)
}

func newRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, http.NoBody)
	require.NoError(t, err)
	return req
}

// serveHTTP routes the request through the server's router, so path values and route matching work
func serveHTTP(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestIndexHandler(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) string
		contains []string
		excludes []string
		status   int
	}{
		{
			name:     "lists episodes and files",
			setup:    setupTestDir,
			contains: []string{"999", "998", "rt999_2025-01-01.mp3", "rt999_2025-01-02.mp3", "rt998_2025-01-03.mp3"},
			excludes: []string{"Start Recording"},
			status:   http.StatusOK,
		},
		{
			name: "empty directory shows no rows",
			setup: func(t *testing.T) string {
				t.Helper()
				return t.TempDir()
			},
			contains: []string{"no rows"},
			excludes: []string{"999"},
			status:   http.StatusOK,
		},
		{
			name: "non-existent directory returns error",
			setup: func(t *testing.T) string {
				t.Helper()
				return filepath.Join(t.TempDir(), "nonexistent")
			},
			status: http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			srv := newTestServer(t, dir)

			req := newRequest(t, "/")
			rec := httptest.NewRecorder()

			srv.IndexHandler(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			body := rec.Body.String()
			for _, s := range tc.contains {
				assert.Contains(t, body, s)
			}
			for _, s := range tc.excludes {
				assert.NotContains(t, body, s)
			}
		})
	}

	t.Run("shows Start Recording button when forceRecord is set", func(t *testing.T) {
		dir := setupTestDir(t)
		var flag atomic.Bool
		srv := NewServer("0", dir, "", &flag, nil, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "Start Recording")
	})

	t.Run("shows recording in progress status", func(t *testing.T) {
		dir := setupTestDir(t)
		var forceFlag atomic.Bool
		var recFlag atomic.Bool
		recFlag.Store(true)
		srv := NewServer("0", dir, "", &forceFlag, &recFlag, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Contains(t, body, "Recording in progress")
		assert.Contains(t, body, "disabled")
	})

	t.Run("shows record requested status", func(t *testing.T) {
		dir := setupTestDir(t)
		var forceFlag atomic.Bool
		forceFlag.Store(true)
		srv := NewServer("0", dir, "", &forceFlag, nil, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Contains(t, body, "Waiting for stream")
		assert.Contains(t, body, "disabled")
	})

	t.Run("shows password field when auth enabled", func(t *testing.T) {
		dir := setupTestDir(t)
		var flag atomic.Bool
		hash, hashErr := bcrypt.GenerateFromPassword([]byte("testpass"), bcrypt.MinCost)
		require.NoError(t, hashErr)
		srv := NewServer("0", dir, string(hash), &flag, nil, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, body, `type="password"`)
		assert.Contains(t, body, `name="password"`)
		assert.Contains(t, body, "Start Recording")
	})

	t.Run("no password field when auth disabled", func(t *testing.T) {
		dir := setupTestDir(t)
		var flag atomic.Bool
		srv := NewServer("0", dir, "", &flag, nil, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, body, "Start Recording")
		assert.NotContains(t, body, `type="password"`)
	})

	t.Run("non-root path returns 404", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := newTestServer(t, dir)

		req := newRequest(t, "/favicon.ico")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("shows schedule badge when in window", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := NewServer("0", dir, "", nil, nil, func() ScheduleStatus {
			return ScheduleStatus{InWindow: true, ShowStatus: "32m to show", ShowMinutes: 32}
		})

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, body, "window-badge")
		assert.Contains(t, body, "32m to show")
	})

	t.Run("shows show in progress badge", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := NewServer("0", dir, "", nil, nil, func() ScheduleStatus {
			return ScheduleStatus{InWindow: true, ShowStatus: "show in progress", ShowMinutes: 0}
		})

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, body, "show in progress")
		assert.NotContains(t, body, "<script>", "no countdown script when show already started")
	})

	t.Run("hides schedule badge when outside window", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := NewServer("0", dir, "", nil, nil, func() ScheduleStatus {
			return ScheduleStatus{}
		})

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, body, "window-badge")
	})

	t.Run("hides schedule badge when schedule disabled", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := NewServer("0", dir, "", nil, nil, nil)

		req := newRequest(t, "/")
		rec := httptest.NewRecorder()
		srv.IndexHandler(rec, req)

		body := rec.Body.String()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, body, "window-badge")
	})
}

func TestHealthHandler(t *testing.T) {
	t.Run("healthy disk returns 200", func(t *testing.T) {
		dir := t.TempDir()
		srv := newTestServer(t, dir)
		srv.warnCapacity = 100 // any capacity is below threshold

		req := newRequest(t, "/health")
		rec := httptest.NewRecorder()

		srv.HealthHandler(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Body.String())
	})

	t.Run("disk above threshold returns 500", func(t *testing.T) {
		dir := t.TempDir()
		srv := newTestServer(t, dir)
		srv.warnCapacity = 0 // any capacity exceeds threshold

		req := newRequest(t, "/health")
		rec := httptest.NewRecorder()

		srv.HealthHandler(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Body.String(), "disk is")
	})

	t.Run("non-existent directory returns error", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nonexistent")
		srv := newTestServer(t, dir)

		req := newRequest(t, "/health")
		rec := httptest.NewRecorder()

		srv.HealthHandler(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestDownloadEpisodeHandler(t *testing.T) {
	tests := []struct {
		name          string
		episode       string
		expectedFiles []string
	}{
		{
			name:          "downloads episode as zip with all files",
			episode:       "999",
			expectedFiles: []string{"rt999_2025-01-01.mp3", "rt999_2025-01-02.mp3"},
		},
		{
			name:          "downloads single-file episode",
			episode:       "998",
			expectedFiles: []string{"rt998_2025-01-03.mp3"},
		},
	}

	dir := setupTestDir(t)
	srv := newTestServer(t, dir)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// distinct historical mtimes, so an entry stamped with time.Now or with another
			// entry's time fails the comparison below. read before the request, so the entries
			// can be checked without joining an archive-supplied name into a path
			wantMod := make(map[string]time.Time, len(tc.expectedFiles))
			for i, name := range tc.expectedFiles {
				stamp := time.Date(2019, 3, 14+i, 9, 26, 0, 0, time.UTC)
				require.NoError(t, os.Chtimes(filepath.Join(dir, tc.episode, name), stamp, stamp))
				wantMod[name] = stamp
			}

			req := newRequest(t, "/episode/"+tc.episode)
			rec := serveHTTP(srv, req)

			resp := rec.Result()
			defer resp.Body.Close() //nolint:errcheck

			assert.Equal(t, "application/zip", resp.Header.Get("Content-Type"))
			assert.Contains(t, resp.Header.Get("Content-Disposition"), tc.episode+".zip")

			// read and verify zip contents
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			zipReader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
			require.NoError(t, err)

			fileNames := make([]string, 0, len(zipReader.File))
			for _, f := range zipReader.File {
				fileNames = append(fileNames, f.Name)
				assert.Equal(t, zip.Deflate, f.Method, "entries carry a data descriptor, which streaming readers accept only for deflate")
				require.Contains(t, wantMod, f.Name)
				assert.WithinDuration(t, wantMod[f.Name], f.Modified, 2*time.Second,
					"entries should carry the source file's modification time, not the DOS epoch")

				// verify file content matches what we wrote
				rc, err := f.Open()
				require.NoError(t, err)
				content, err := io.ReadAll(rc)
				require.NoError(t, err)
				require.NoError(t, rc.Close())
				assert.Equal(t, "fake mp3 data for "+f.Name, string(content))
			}

			assert.ElementsMatch(t, tc.expectedFiles, fileNames)
		})
	}

	t.Run("non-existent episode returns 404", func(t *testing.T) {
		req := newRequest(t, "/episode/000")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("path traversal returns 400", func(t *testing.T) {
		req := newRequest(t, "/episode/..%2F..%2Fetc")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("missing recordings dir returns 404", func(t *testing.T) {
		missing := newTestServer(t, filepath.Join(t.TempDir(), "missing"))
		rec := serveHTTP(missing, newRequest(t, "/episode/999"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("regular file instead of directory returns 404", func(t *testing.T) {
		fileDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(fileDir, "notadir"), []byte("data"), 0o600))
		fileSrv := newTestServer(t, fileDir)

		req := newRequest(t, "/episode/notadir")
		rec := serveHTTP(fileSrv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

// failingWriter fails every write, standing in for a client that disconnects mid-download.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWriteFailed }

var errWriteFailed = errors.New("write failed")

func TestZipDir_ReportsWriteFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// random, so it does not compress down into the zip writer's buffer and the copy actually
	// reaches the failing writer
	payload := make([]byte, 64*1024)
	_, err := rand.Read(payload)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rt999_2025-01-01.mp3"), payload, 0o600))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	err = zipDir(newEpisodeArchive(failingWriter{}), root)
	require.Error(t, err, "a failed write must be reported instead of producing a short archive")
	require.ErrorIs(t, err, errWriteFailed)
	assert.Contains(t, err.Error(), "copy rt999_2025-01-01.mp3",
		"the failure should come from copying the file, not from creating the entry")
}

func TestZipDir_ReportsUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	require.NoError(t, os.Chmod(dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // needs traverse permission to be deleted

	err = zipDir(newEpisodeArchive(io.Discard), root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read dir")
}

func TestZipEpisode_ReportsMissingDir(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	err = zipEpisode(newEpisodeArchive(io.Discard), root, "missing")
	require.Error(t, err)
}

func TestDownloadEpisodeHandler_UnreadableDirReturns500(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	epDir := filepath.Join(dir, "999")
	require.NoError(t, os.Mkdir(epDir, 0o750))
	require.NoError(t, os.Chmod(epDir, 0o000))
	// restored so the temp dir can be removed: an empty directory still needs the execute bit
	t.Cleanup(func() { _ = os.Chmod(epDir, 0o700) }) //nolint:gosec // needs traverse permission to be deleted

	rec := serveHTTP(newTestServer(t, dir), newRequest(t, "/episode/999"))

	assert.Equal(t, http.StatusInternalServerError, rec.Code, "a failure before any output should not send 200")
	assert.Empty(t, rec.Header().Get("Content-Disposition"), "no attachment header on an error response")
}

// vanishingWriter removes a file from the episode directory the first time the handler writes,
// so the next entry fails to open after the response has already been committed.
type vanishingWriter struct {
	http.ResponseWriter
	remove string
	once   sync.Once
}

func (w *vanishingWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { _ = os.Remove(w.remove) })
	return w.ResponseWriter.Write(b) //nolint:wrapcheck // transparent pass-through
}

func TestDownloadEpisodeHandler_AbandonsArchiveOnFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	epDir := filepath.Join(dir, "999")
	require.NoError(t, os.Mkdir(epDir, 0o750))
	payload := make([]byte, 64*1024)
	_, err := rand.Read(payload)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(epDir, "rt999_2025-01-01.mp3"), payload, 0o600))
	second := filepath.Join(epDir, "rt999_2025-01-02.mp3")
	require.NoError(t, os.WriteFile(second, payload, 0o600))

	srv := newTestServer(t, dir)
	req := newRequest(t, "/episode/999")
	req.SetPathValue("folder", "999")
	rec := httptest.NewRecorder()

	srv.DownloadEpisodeHandler(&vanishingWriter{ResponseWriter: rec, remove: second}, req)

	// the failure lands after the first entry is on the wire, so the 200 is already committed
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.NotEmpty(t, rec.Body.Bytes(), "the first entry should have reached the client")

	// the archive is abandoned without a central directory, so it cannot be opened as a zip.
	// closing the writer here instead would hand over a valid archive missing the second file
	_, err = zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	require.Error(t, err, "an abandoned archive must not read as a valid zip")
}

func TestForceRecordHandler(t *testing.T) {
	t.Run("POST /record sets force flag and redirects to index", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, "", &flag, nil, nil)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
		require.NoError(t, err)

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusSeeOther, rec.Code)
		assert.Equal(t, "/", rec.Header().Get("Location"))
		assert.True(t, flag.Load(), "force record flag should be set after POST /record")
	})

	t.Run("route not registered when forceRecord is nil", func(t *testing.T) {
		dir := t.TempDir()
		srv := NewServer("0", dir, "", nil, nil, nil)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
		require.NoError(t, err)

		rec := serveHTTP(srv, req)
		assert.NotEqual(t, http.StatusOK, rec.Code, "POST /record should not succeed when forceRecord is nil")
	})
}

func TestCheckAuth(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("secret123"), bcrypt.MinCost)
	require.NoError(t, err)

	tests := []struct {
		name   string
		setup  func(t *testing.T) *http.Request
		expect bool
	}{
		{
			name: "correct password via form body",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				body := strings.NewReader(url.Values{"password": {"secret123"}}.Encode())
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", body)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				return req
			},
			expect: true,
		},
		{
			name: "correct password via basic auth",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
				require.NoError(t, err)
				req.SetBasicAuth("any", "secret123")
				return req
			},
			expect: true,
		},
		{
			name: "wrong password via form body",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				body := strings.NewReader(url.Values{"password": {"wrong"}}.Encode())
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", body)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				return req
			},
			expect: false,
		},
		{
			name: "wrong password via basic auth",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
				require.NoError(t, err)
				req.SetBasicAuth("any", "wrong")
				return req
			},
			expect: false,
		},
		{
			name: "correct password via query param is rejected",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record?password=secret123", http.NoBody)
				require.NoError(t, err)
				return req
			},
			expect: false,
		},
		{
			name: "no credentials",
			setup: func(t *testing.T) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
				require.NoError(t, err)
				return req
			},
			expect: false,
		},
	}

	dir := t.TempDir()
	var flag atomic.Bool
	srv := NewServer("0", dir, string(hash), &flag, nil, nil)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.setup(t)
			assert.Equal(t, tc.expect, srv.checkAuth(req))
		})
	}
}

func TestForceRecordHandler_Auth(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("secret123"), bcrypt.MinCost)
	require.NoError(t, err)

	t.Run("returns 403 without credentials when auth enabled", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, string(hash), &flag, nil, nil)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
		require.NoError(t, err)

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.False(t, flag.Load(), "force record flag should not be set without credentials")
	})

	t.Run("returns 403 with wrong password when auth enabled", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, string(hash), &flag, nil, nil)

		body := strings.NewReader(url.Values{"password": {"wrong"}}.Encode())
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.False(t, flag.Load(), "force record flag should not be set with wrong password")
	})

	t.Run("redirects with correct password via form body", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, string(hash), &flag, nil, nil)

		body := strings.NewReader(url.Values{"password": {"secret123"}}.Encode())
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusSeeOther, rec.Code)
		assert.Equal(t, "/", rec.Header().Get("Location"))
		assert.True(t, flag.Load(), "force record flag should be set with correct password")
	})

	t.Run("redirects with correct password via basic auth", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, string(hash), &flag, nil, nil)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
		require.NoError(t, err)
		req.SetBasicAuth("any", "secret123")

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusSeeOther, rec.Code)
		assert.Equal(t, "/", rec.Header().Get("Location"))
		assert.True(t, flag.Load(), "force record flag should be set with correct basic auth")
	})

	t.Run("works without credentials when auth disabled", func(t *testing.T) {
		dir := t.TempDir()
		var flag atomic.Bool
		srv := NewServer("0", dir, "", &flag, nil, nil)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/record", http.NoBody)
		require.NoError(t, err)

		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusSeeOther, rec.Code)
		assert.Equal(t, "/", rec.Header().Get("Location"))
		assert.True(t, flag.Load(), "force record flag should be set without auth when disabled")
	})
}

func TestGETEndpoints_WithAuthEnabled(t *testing.T) {
	dir := setupTestDir(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("secret123"), bcrypt.MinCost)
	require.NoError(t, err)

	var forceFlag atomic.Bool
	var recFlag atomic.Bool
	srv := NewServer("0", dir, string(hash), &forceFlag, &recFlag, nil)
	srv.warnCapacity = 100

	t.Run("index page accessible without credentials", func(t *testing.T) {
		req := newRequest(t, "/")
		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "Stream Recorder")
	})

	t.Run("health endpoint accessible without credentials", func(t *testing.T) {
		req := newRequest(t, "/health")
		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("episode download accessible without credentials", func(t *testing.T) {
		req := newRequest(t, "/episode/999")
		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/zip", rec.Header().Get("Content-Type"))
	})

	t.Run("file download accessible without credentials", func(t *testing.T) {
		req := newRequest(t, "/episode/999/rt999_2025-01-01.mp3")
		rec := serveHTTP(srv, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("live stream endpoint accessible without credentials", func(t *testing.T) {
		req := newRequest(t, "/live/test.mp3")
		rec := serveHTTP(srv, req)
		// 404 because not recording, but NOT 403 - auth is not checked
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Contains(t, rec.Body.String(), "not recording")
	})
}

func TestDownloadFileHandler(t *testing.T) {
	dir := setupTestDir(t)
	srv := newTestServer(t, dir)

	t.Run("serves file inline by default", func(t *testing.T) {
		req := newRequest(t, "/episode/999/rt999_2025-01-01.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, rec.Header().Get("Content-Disposition"), "attachment")
		assert.Contains(t, rec.Body.String(), "fake mp3 data for rt999_2025-01-01.mp3")
	})

	t.Run("forces download with ?download query param", func(t *testing.T) {
		req := newRequest(t, "/episode/999/rt999_2025-01-01.mp3?download")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Disposition"), "attachment")
	})

	t.Run("non-existent file returns 404", func(t *testing.T) {
		req := newRequest(t, "/episode/999/nonexistent.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("path traversal in file returns 400", func(t *testing.T) {
		req := newRequest(t, "/episode/999/..%2F..%2Fetc")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("path traversal in folder returns 400", func(t *testing.T) {
		req := newRequest(t, "/episode/..%2F999/file.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("directory inside an episode returns 404", func(t *testing.T) {
		require.NoError(t, os.Mkdir(filepath.Join(dir, "999", "sub"), 0o750))
		rec := serveHTTP(srv, newRequest(t, "/episode/999/sub"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("missing recordings dir returns 404", func(t *testing.T) {
		missing := newTestServer(t, filepath.Join(t.TempDir(), "missing"))
		rec := serveHTTP(missing, newRequest(t, "/episode/999/rt999_2025-01-01.mp3"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func TestDownloadHandlers_StayInsideRecordingsDir(t *testing.T) {
	const secret = "outside the recordings dir"
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.mp3"), []byte(secret), 0o600))

	dir := setupTestDir(t)
	// an episode directory that is a link to a directory elsewhere
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "777")))
	// a file inside a real episode that links out of the recordings dir
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret.mp3"), filepath.Join(dir, "999", "leak.mp3")))
	// a link that stays inside the recordings dir
	require.NoError(t, os.Symlink(filepath.Join("..", "998", "rt998_2025-01-03.mp3"), filepath.Join(dir, "999", "alias.mp3")))
	srv := newTestServer(t, dir)

	t.Run("file linking out of the recordings dir returns 404", func(t *testing.T) {
		rec := serveHTTP(srv, newRequest(t, "/episode/999/leak.mp3"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), secret)
	})

	t.Run("file under an episode link out of the recordings dir returns 404", func(t *testing.T) {
		rec := serveHTTP(srv, newRequest(t, "/episode/777/secret.mp3"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), secret)
	})

	t.Run("link inside the recordings dir is still served", func(t *testing.T) {
		rec := serveHTTP(srv, newRequest(t, "/episode/999/alias.mp3"))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "fake mp3 data for rt998_2025-01-03.mp3", rec.Body.String())
	})

	t.Run("episode link out of the recordings dir returns 404", func(t *testing.T) {
		rec := serveHTTP(srv, newRequest(t, "/episode/777"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), secret)
	})

	t.Run("episode archive leaves out linked files", func(t *testing.T) {
		rec := serveHTTP(srv, newRequest(t, "/episode/999"))
		require.Equal(t, http.StatusOK, rec.Code)

		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		require.NoError(t, err)
		names := make([]string, 0, len(zr.File))
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		assert.ElementsMatch(t, []string{"rt999_2025-01-01.mp3", "rt999_2025-01-02.mp3"}, names)
	})
}

func TestLiveStreamHandler(t *testing.T) {
	t.Run("returns 404 when not recording", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := newTestServer(t, dir)

		req := newRequest(t, "/live/test.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("returns 404 when recording flag set but no files", func(t *testing.T) {
		dir := t.TempDir()
		var recording atomic.Bool
		recording.Store(true)
		srv := NewServer("0", dir, "", nil, &recording, nil)

		req := newRequest(t, "/live/test.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("streams audio when recording then stops", func(t *testing.T) {
		dir := setupTestDir(t)
		var recording atomic.Bool
		recording.Store(true)
		srv := NewServer("0", dir, "", nil, &recording, nil)

		// stop recording after a short delay so tailFile exits
		go func() {
			time.Sleep(400 * time.Millisecond)
			recording.Store(false)
		}()

		req := newRequest(t, "/live/test.mp3")
		rec := serveHTTP(srv, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "audio/mpeg", rec.Header().Get("Content-Type"))
		assert.Equal(t, "no-cache, no-store", rec.Header().Get("Cache-Control"))
	})
}

func TestActiveFileInfo(t *testing.T) {
	t.Run("returns empty when no episodes", func(t *testing.T) {
		dir := t.TempDir()
		srv := newTestServer(t, dir)

		name, path := srv.activeFileInfo()
		assert.Empty(t, name)
		assert.Empty(t, path)
	})

	t.Run("returns last file of last episode", func(t *testing.T) {
		dir := setupTestDir(t)
		srv := newTestServer(t, dir)

		name, filePath := srv.activeFileInfo()
		assert.Equal(t, "999", name)
		assert.Contains(t, filePath, "999")
		assert.Contains(t, filePath, ".mp3")
	})
}

func TestValidPathSegment(t *testing.T) {
	tests := []struct {
		input string
		valid bool
	}{
		{"episode1", true},
		{"file.mp3", true},
		{"", false},
		{".", false},
		{"..", false},
		{"../etc", false},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.valid, validPathSegment(tc.input))
		})
	}
}

func TestIsSubPath(t *testing.T) {
	tests := []struct {
		base, target string
		want         bool
	}{
		{"/data", "/data/episode1", true},
		{"/data", "/data/episode1/file.mp3", true},
		{"/data", "/data", false},               // base itself is not "under" base
		{"/data", "/data2/file", false},         // sibling directory
		{"/data", "/other/file", false},         // completely different path
		{"/data", "/data/../etc/passwd", false}, // traversal cleaned by filepath.Clean
		{"data", "data/episode1", true},         // relative paths
		{"data", "data/ep/file.mp3", true},
		{"./", "999", true},          // default --dir value with clean join
		{"./", "999/file.mp3", true}, // nested under default dir
	}
	for _, tc := range tests {
		t.Run(tc.base+"_"+tc.target, func(t *testing.T) {
			assert.Equal(t, tc.want, isSubPath(tc.base, tc.target))
		})
	}
}

func TestListEpisodes(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) string
		expected []episode
		wantErr  bool
	}{
		{
			name: "lists episodes with files",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := t.TempDir()
				epDir := filepath.Join(dir, "999")
				require.NoError(t, os.Mkdir(epDir, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(epDir, "a.mp3"), []byte("data"), 0o600))
				return dir
			},
			expected: []episode{{Name: "999", Files: []fileInfo{{Name: "a.mp3", Size: "0KB", Duration: "0s"}}}},
		},
		{
			name: "skips regular files in root",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("data"), 0o600))
				epDir := filepath.Join(dir, "999")
				require.NoError(t, os.Mkdir(epDir, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(epDir, "a.mp3"), []byte("data"), 0o600))
				return dir
			},
			expected: []episode{{Name: "999", Files: []fileInfo{{Name: "a.mp3", Size: "0KB", Duration: "0s"}}}},
		},
		{
			name: "empty directory returns empty slice",
			setup: func(t *testing.T) string {
				t.Helper()
				return t.TempDir()
			},
			expected: []episode{},
		},
		{
			name: "non-existent directory returns error",
			setup: func(t *testing.T) string {
				t.Helper()
				return filepath.Join(t.TempDir(), "nonexistent")
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			episodes, err := listEpisodes(dir)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, episodes)
		})
	}
}
