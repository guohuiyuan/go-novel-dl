package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	buildversion "github.com/guohuiyuan/go-novel-dl/internal/version"
)

func updateZIP(t *testing.T, name string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	file, err := w.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(file, "new executable"); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type updateTransport func(*http.Request) (*http.Response, error)

func (f updateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstallOfficialUpdate(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "novel-dl-desktop.exe")
	if err := os.WriteFile(exe, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	d := launcherInstaller("windows", "amd64", exe, "")
	router := gin.New()
	router.POST("/api/version/install", d.install)
	const origin = "http://127.0.0.1:37888"
	post := func(version, from, remote string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", origin+"/api/version/install?version="+version, nil)
		req.RemoteAddr = remote
		req.Header.Set("Origin", from)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("got %d, want %d: %s", resp.Code, want, resp.Body)
		}
	}
	const local = "127.0.0.1:5555"
	const version = "99.0.0"
	assetURL := officialRepoURL + "/releases/download/v" + version + "/" + d.archive
	pkg := updateZIP(t, filepath.Base(exe))
	payload := pkg
	directUnavailable := false
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = updateTransport(func(req *http.Request) (*http.Response, error) {
		var body []byte
		switch req.URL.String() {
		case "https://api.github.com/repos/guohuiyuan/go-novel-dl/releases/latest":
			body, _ = json.Marshal(githubReleaseResponse{TagName: "v" + version, Assets: []githubAsset{{
				Name: d.archive, BrowserDownloadURL: assetURL, Size: int64(len(pkg)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(pkg)),
			}}})
		case assetURL:
			if directUnavailable {
				return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
			}
			body = payload
		case updateMirrorURL + "/" + assetURL:
			body = payload
		default:
			t.Fatalf("unexpected request to %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	post(version, "https://example.org", local, 403)
	post(version, origin, "192.168.1.2:8888", 403)
	post(buildversion.Version, origin, local, 400)
	post("98.0.0", origin, local, 409)
	d.mu.Lock()
	post(version, origin, local, 409)
	d.mu.Unlock()
	payload = bytes.Repeat([]byte("x"), len(pkg))
	post(version, origin, local, 500)
	payload = pkg[:len(pkg)-1]
	post(version, origin, local, 500)
	pkg = updateZIP(t, "../"+filepath.Base(exe))
	payload = pkg
	post(version, origin, local, 500)
	if data, err := os.ReadFile(exe); err != nil || string(data) != "old" {
		t.Fatal("failed update changed original executable")
	}
	pkg = updateZIP(t, filepath.Base(exe))
	payload = pkg
	directUnavailable = true
	post(version, origin, local, 200)
	post(version, origin, local, 409)
	for path, want := range map[string]string{exe: "new executable", exe + ".noveldl-previous": "old"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Errorf("unexpected %s after update: %q, %v", path, data, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("temporary files left behind: %v, %v", entries, err)
	}
}

func TestUpdateRollbackOnSwapFailure(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "app.exe")
	if err := os.WriteFile(exe, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := replaceDesktopExecutable(exe, filepath.Join(dir, "missing.exe")); err == nil || !strings.Contains(err.Error(), "已恢复") {
		t.Fatalf("expected rollback, got %v", err)
	}
	if data, err := os.ReadFile(exe); err != nil || string(data) != "old" {
		t.Fatal("rollback failed")
	}
}

func TestUpdateActions(t *testing.T) {
	t.Setenv("NOVEL_DL_DESKTOP_EXE", "")
	t.Setenv("NOVEL_DL_CONTAINER", "")
	d := launcherInstaller("windows", "arm64", filepath.Join(t.TempDir(), "novel-dl-desktop.exe"), "")
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:37888/novel/api/version/check", nil)
	req.RemoteAddr = "127.0.0.1:4040"
	check := func(installer *desktopInstaller, latest, want string) {
		t.Helper()
		result := buildVersionResult("1.0.9", versionMirror{}, githubReleaseResponse{TagName: "v" + latest, Assets: []githubAsset{{Name: d.archive, Size: 123}}})
		installer.addActions(&result, req)
		if result.Mode != want {
			t.Errorf("got %q, want %q", result.Mode, want)
		}
	}
	check(d, "1.0.9", "")
	check(d, "1.0.9-rc.1", "")
	check(d, "1.0.9+build", "")
	check(d, "invalid", "")
	check(d, "1.0.10", "replace")
	req.Header.Set("X-Forwarded-For", "192.168.1.1")
	check(d, "1.0.10", "")
	req.Header.Del("X-Forwarded-For")
	d.installed.Store(true)
	check(d, "1.0.10", "restart")
	check(nil, "1.0.10", "cli")
	t.Setenv("NOVEL_DL_CONTAINER", "1")
	check(nil, "1.0.10", "compose")
}
