package web

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	buildversion "github.com/guohuiyuan/go-novel-dl/internal/version"
)

// Registered by the Android shell before the HTTP server starts.
var androidUpdate *desktopInstaller

func ConfigureAndroidUpdate(filesDir string, open func(string) error) {
	androidUpdate = &desktopInstaller{
		archive:     androidUpdateAsset(runtime.GOARCH),
		cacheDir:    filepath.Join(filesDir, "updates"),
		openPackage: open,
	}
}

func androidUpdateAsset(arch string) string {
	switch arch {
	case "arm64":
		return "novel-dl_arm64-v8a.apk"
	case "amd64":
		return "novel-dl_x86_64.apk"
	}
	return "novel-dl.apk"
}

func currentDesktopInstaller() *desktopInstaller {
	if runtime.GOOS == "android" {
		return androidUpdate
	}
	launcher := os.Getenv("NOVEL_DL_DESKTOP_EXE")
	image := ""
	if mount := os.Getenv("APPDIR"); filepath.IsAbs(mount) && strings.HasPrefix(launcher, filepath.Clean(mount)+"/") {
		image = os.Getenv("APPIMAGE")
	}
	return launcherInstaller(runtime.GOOS, runtime.GOARCH, launcher, image)
}

func launcherInstaller(platform, arch, exe, image string) *desktopInstaller {
	if !filepath.IsAbs(exe) {
		return nil
	}
	name := filepath.Base(exe)
	const prefix = "go-novel-dl-desktop-"
	switch platform {
	case "windows":
		if strings.EqualFold(name, "novel-dl-desktop.exe") && (arch == "amd64" || arch == "386" || arch == "arm64") {
			return &desktopInstaller{exe: exe, archive: prefix + "windows-" + arch + ".zip"}
		}
	case "darwin":
		if name == "NovelDL" && (arch == "arm64" || arch == "amd64") {
			return systemInstaller(prefix + "macos-" + arch + ".pkg")
		}
	case "linux":
		if name != "novel-dl-desktop" || arch != "amd64" {
			return nil
		}
		stem := prefix + "linux-" + arch
		if image != "" {
			if !filepath.IsAbs(image) || !strings.HasSuffix(strings.ToLower(image), ".appimage") {
				return nil
			}
			return &desktopInstaller{exe: image, archive: stem + ".AppImage"}
		}
		if filepath.Dir(exe) == "/usr/bin" {
			if ext := linuxPackageType(exe); ext != "" {
				return systemInstaller(stem + ext)
			}
			return nil
		}
		return &desktopInstaller{exe: exe, archive: stem + ".tar.gz", entry: name}
	}
	return nil
}

// Check ownership, not just which package managers happen to be in PATH.
func linuxPackageType(exe string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "dpkg-query", "-S", exe).Run() == nil {
		return ".deb"
	}
	if exec.CommandContext(ctx, "rpm", "-qf", exe).Run() == nil {
		return ".rpm"
	}
	return ""
}

func systemInstaller(asset string) *desktopInstaller {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return &desktopInstaller{archive: asset, cacheDir: filepath.Join(cache, "novel-dl", "updates"), openPackage: openSystemPackage}
}

func openSystemPackage(path string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "/usr/bin/open"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, opener, path).Run(); err != nil {
		return fmt.Errorf("无法自动打开系统安装器，请手动打开已校验的安装包 %s", path)
	}
	return nil
}

func extractTarUpdate(archive, next, entry string) error {
	in, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	// Avoid extracting any other member (including links, icons and desktop files).
	tr := tar.NewReader(io.LimitReader(gz, 384<<20))
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if strings.TrimPrefix(h.Name, "./") != entry {
			continue
		}
		if found || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > 256<<20 {
			return errors.New("更新包中的程序文件无效")
		}
		found = true
		out, err := os.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
		if err != nil {
			return err
		}
		_, err = io.CopyN(out, tr, h.Size)
		if err = errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	if !found {
		return errors.New("更新包中未找到对应的程序文件")
	}
	return nil
}

func cliArchitecture() string {
	if runtime.GOARCH != "arm" {
		return runtime.GOARCH
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "GOARM" {
				return "armv" + strings.Split(s.Value, ",")[0]
			}
		}
	}
	return ""
}

func cliInstaller(platform, arch, exe string) *desktopInstaller {
	if !filepath.IsAbs(exe) {
		return nil
	}
	stem := "go-novel-dl_" + platform + "_" + arch
	switch platform {
	case "windows":
		if arch == "amd64" && strings.EqualFold(filepath.Base(exe), "novel-dl.exe") {
			return &desktopInstaller{exe: exe, archive: stem + ".zip"}
		}
	case "linux", "darwin":
		if filepath.Base(exe) != "novel-dl" {
			return nil
		}
		if platform == "linux" && filepath.Dir(exe) == "/usr/bin" {
			if ext := linuxPackageType(exe); ext != "" {
				return systemInstaller(stem + ext)
			}
			return nil
		}
		return &desktopInstaller{exe: exe, archive: stem + ".tar.gz", entry: "novel-dl"}
	}
	return nil
}

// UpdateCLI checks the official release again before applying a TUI confirmation.
// With checkOnly, no file is written and the second return value is the offered version.
func UpdateCLI(ctx context.Context, checkOnly bool, expected string) (string, string, error) {
	if os.Getenv("NOVEL_DL_CONTAINER") == "1" {
		return "", "", errors.New("请在宿主机的 Compose 目录执行 docker compose up -d --pull always --no-deps novel-dl")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	release, err := officialUpdateRelease(ctx)
	if err != nil {
		return "", "", err
	}
	version := strings.TrimPrefix(release.TagName, "v")
	if version == "" || release.TagName != "v"+version || (expected != "" && expected != version) {
		return "", "", errors.New("发布版本已变化或无效，请重新检查")
	}
	if compareVersions(version, buildversion.Version) <= 0 {
		return "已是最新版本 v" + buildversion.Version, "", nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	d := cliInstaller(runtime.GOOS, cliArchitecture(), exe)
	if d == nil {
		return "", "", errors.New("无法识别安装方式，请保留原始文件名或使用系统包管理器更新")
	}
	for _, asset := range release.Assets {
		if asset.Name != d.archive {
			continue
		}
		if checkOnly {
			return fmt.Sprintf("v%s → v%s (%s)", buildversion.Version, version, updateSize(asset.Size)), version, nil
		}
		if err := d.apply(ctx, asset, ""); err != nil {
			return "", "", err
		}
		if d.openPackage != nil {
			return "已打开安装包，请在系统安装器中完成更新", "", nil
		}
		return "已更新至 v" + version + "，下次启动生效", "", nil
	}
	return "", "", fmt.Errorf("官方尚未发布 %s", d.archive)
}
