package web

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUpdateTargets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
	app := filepath.Join(dir, "novel-dl-desktop")
	mac := filepath.Join(dir, "NovelDL")
	cli := filepath.Join(dir, "novel-dl")
	image := filepath.Join(dir, "reader.AppImage")
	tests := map[string]*desktopInstaller{
		"go-novel-dl-desktop-linux-amd64.AppImage": launcherInstaller("linux", "amd64", app, image),
		"go-novel-dl-desktop-linux-amd64.tar.gz":   launcherInstaller("linux", "amd64", app, ""),
		"go-novel-dl-desktop-macos-arm64.pkg":      launcherInstaller("darwin", "arm64", mac, ""),
		"go-novel-dl-desktop-macos-amd64.pkg":      launcherInstaller("darwin", "amd64", mac, ""),
		"go-novel-dl_linux_armv7.tar.gz":           cliInstaller("linux", "armv7", cli),
		"go-novel-dl_darwin_arm64.tar.gz":          cliInstaller("darwin", "arm64", cli),
		"go-novel-dl_windows_amd64.zip":            cliInstaller("windows", "amd64", cli+".exe"),
	}
	for _, arch := range []string{"amd64", "386", "arm64"} {
		tests["go-novel-dl-desktop-windows-"+arch+".zip"] = launcherInstaller("windows", arch, app+".exe", "")
	}
	for want, d := range tests {
		if d == nil || d.archive != want {
			t.Errorf("wrong selection for %s", want)
		}
	}
	if launcherInstaller("linux", "arm64", app, image) != nil || launcherInstaller("linux", "amd64", cli, "") != nil {
		t.Fatal("unsupported platform offered update")
	}
	for arch, asset := range map[string]string{"arm64": "novel-dl_arm64-v8a.apk", "amd64": "novel-dl_x86_64.apk", "386": "novel-dl.apk", "arm": "novel-dl.apk"} {
		if androidUpdateAsset(arch) != asset {
			t.Errorf("wrong APK for %s", arch)
		}
	}
}

func TestUpdateArchives(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "novel-dl.exe")
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, name := range []string{"README.md", "LICENSE", "novel-dl.exe"} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "archive")
	if err := os.WriteFile(archive, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := extractUpdate(archive, target); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "novel-dl.exe" {
		t.Fatal("wrong zip payload")
	}
	if _, err := os.Stat(filepath.Join(dir, "LICENSE")); !os.IsNotExist(err) {
		t.Fatal("extracted metadata")
	}

	for _, kind := range []byte{tar.TypeReg, tar.TypeSymlink} {
		buf.Reset()
		gz := gzip.NewWriter(&buf)
		w := tar.NewWriter(gz)
		d := launcherInstaller("linux", "amd64", filepath.Join(dir, "novel-dl-desktop"), "")
		header := &tar.Header{Name: "novel-dl-desktop", Typeflag: kind, Mode: 0755}
		if kind == tar.TypeReg {
			header.Size = 3
		} else {
			header.Linkname = "../foreign"
		}
		if err := w.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := io.WriteString(w, "new"); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		next := filepath.Join(t.TempDir(), "next")
		err := extractTarUpdate(archive, next, d.entry)
		if kind == tar.TypeSymlink {
			if err == nil {
				t.Fatal("accepted a link")
			}
		} else if err != nil {
			t.Fatal(err)
		} else if b, err := os.ReadFile(next); err != nil || string(b) != "new" {
			t.Fatal("wrong tar payload")
		}
	}
}

func TestUpdateHandoffAndAppImage(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("official package")
	previous := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = previous })
	downloads := 0
	http.DefaultClient = &http.Client{Transport: updateTransport(func(r *http.Request) (*http.Response, error) {
		downloads++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(payload))}, nil
	})}
	asset := githubAsset{Name: "novel-dl.apk", Size: int64(len(payload)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(payload)), BrowserDownloadURL: officialRepoURL + "/releases/download/v2.0.0/novel-dl.apk"}
	opened := 0
	d := &desktopInstaller{archive: asset.Name, cacheDir: dir, openPackage: func(path string) error {
		if !verifiedPackage(path, asset) {
			t.Fatal("installer given an unverified package")
		}
		opened++
		return nil
	}}
	for i := 0; i < 2; i++ {
		if err := d.apply(context.Background(), asset, ""); err != nil {
			t.Fatal(err)
		}
	}
	if opened != 2 || downloads != 1 || d.progress.Load() != 100 {
		t.Fatal("verified retry should reuse the APK")
	}
	if err := os.WriteFile(filepath.Join(dir, asset.Name), bytes.Repeat([]byte{'x'}, len(payload)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.apply(context.Background(), asset, ""); err != nil || downloads != 2 {
		t.Fatal("failed to replace corrupted cache", err)
	}
	image := filepath.Join(dir, "player.AppImage")
	if err := os.WriteFile(image, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	app := launcherInstaller("linux", "amd64", filepath.Join(dir, "novel-dl-desktop"), image)
	asset.Name = app.archive
	asset.BrowserDownloadURL = officialRepoURL + "/releases/download/v2.0.0/" + asset.Name
	if err := app.apply(context.Background(), asset, ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(image)
	if err != nil || !verifiedPackage(image, asset) || (runtime.GOOS != "windows" && info.Mode()&0111 == 0) {
		t.Fatal("AppImage not correctly replaced")
	}
}
