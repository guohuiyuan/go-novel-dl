package web

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goRuntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/guohuiyuan/go-novel-dl/internal/app"
	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/progress"
	"github.com/guohuiyuan/go-novel-dl/internal/site"
	"github.com/guohuiyuan/go-novel-dl/internal/textconv"
	"github.com/guohuiyuan/go-novel-dl/internal/ui"
)

//go:embed templates/*
var templateFS embed.FS

const RoutePrefix = "/novel"

const defaultWebPageSize = 50
const defaultWebChapterPageSize = 100
const maxWebChapterPageSize = 500

const (
	webBookDetailCacheTTL     = 10 * time.Minute
	webChapterContentCacheTTL = 30 * time.Minute
)

type Service struct {
	Config         *config.Config
	ConfigPath     string
	GeneralConfig  config.GeneralConfigRecord
	Runtime        *app.Runtime
	DefaultSources []site.SiteDescriptor
	AllSources     []site.SiteDescriptor
	Tasks          *DownloadTaskStore
	PageSize       int
	SiteWarnings   []SiteWarning
	SiteStats      []SiteStat
	ContentCache   *webContentCache
	DiscoveryCache *webDiscoveryCache
	cacheMu        sync.Mutex
}

type SiteWarning struct {
	SiteKey     string `json:"site_key"`
	Message     string `json:"message"`
	Level       string `json:"level"`
	ActionLabel string `json:"action_label,omitempty"`
	ActionLink  string `json:"action_link,omitempty"`
	Transient   bool   `json:"transient,omitempty"`
}

type SiteStat struct {
	SiteKey string   `json:"site_key"`
	Enabled []string `json:"enabled"`
}

type searchRequest struct {
	Keyword   string   `json:"keyword"`
	Tag       string   `json:"tag"`
	Scope     string   `json:"scope"`
	Sites     []string `json:"sites"`
	Limit     int      `json:"limit"`
	SiteLimit int      `json:"site_limit"`
	Page      int      `json:"page"`
	PageSize  int      `json:"page_size"`
	Exact     bool     `json:"exact"`
}

type downloadRequest struct {
	Site     string   `json:"site"`
	BookID   string   `json:"book_id"`
	Title    string   `json:"title,omitempty"`
	CoverURL string   `json:"cover_url,omitempty"`
	Formats  []string `json:"formats"`
	Target   string   `json:"target,omitempty"`
}

type bookDetailResponse struct {
	Book        model.Book          `json:"book"`
	ChapterPage chapterPageResponse `json:"chapter_page"`
}

type chapterPageResponse struct {
	Page     int  `json:"page"`
	PageSize int  `json:"page_size"`
	Total    int  `json:"total"`
	HasPrev  bool `json:"has_prev"`
	HasNext  bool `json:"has_next"`
}

type paginatedSearchResponse struct {
	app.HybridSearchResponse
	Page       int  `json:"page"`
	PageSize   int  `json:"page_size"`
	Total      int  `json:"total"`
	TotalExact bool `json:"total_exact"`
	HasPrev    bool `json:"has_prev"`
	HasNext    bool `json:"has_next"`
}

func Start(port string, shouldOpenBrowser bool, configPath string, cliPageSize int) error {
	if os.Getenv("NOVEL_DL_DESKTOP_EXE") != "" {
		return StartAt(net.JoinHostPort("127.0.0.1", port), false, configPath, cliPageSize)
	}
	return StartAt(":"+port, shouldOpenBrowser, configPath, cliPageSize)
}

// StartAt starts the Web UI on an explicit listen address. Desktop and mobile
// shells use this to keep the embedded server on loopback only.
func StartAt(address string, shouldOpenBrowser bool, configPath string, cliPageSize int) error {
	service, err := newService(configPath)
	if err != nil {
		return err
	}

	if cliPageSize > 0 {
		service.PageSize = cliPageSize
	}

	router := newRouter(service)
	url := "http://localhost" + routeListenAddress(address) + RoutePrefix
	if shouldOpenBrowser {
		go func() {
			time.Sleep(500 * time.Millisecond)
			_ = openBrowser(url)
		}()
	}

	fmt.Printf("Web started at %s\n", url)
	return router.Run(address)
}

func routeListenAddress(address string) string {
	address = strings.TrimSpace(address)
	if strings.HasPrefix(address, ":") {
		return address
	}
	if _, port, err := net.SplitHostPort(address); err == nil && port != "" {
		return ":" + port
	}
	return ""
}

func newService(configPath string) (*Service, error) {
	tasks := NewDownloadTaskStore()
	service, err := loadService(configPath, tasks)
	if err != nil {
		return nil, err
	}
	if _, err := tasks.HydrateFromConfig(); err != nil {
		fmt.Printf("warn: download task hydrate failed: %v\n", err)
	}
	return service, nil
}

func loadService(configPath string, tasks *DownloadTaskStore) (*Service, error) {
	console := ui.NewConsole(strings.NewReader(""), io.Discard, io.Discard)
	cfg, _, err := app.LoadOrInitConfig(console, configPath)
	if err != nil {
		return nil, err
	}

	runtime := app.NewRuntime(cfg, console)
	runtime.Progress = progress.NullReporter{}

	allSources := searchableSourceDescriptors(runtime.Registry.SiteDescriptors(runtime.AllSearchSites()))
	defaultSources := defaultAvailableDescriptors(allSources)
	sourceTags, err := config.EnsureSourceTags(sourceTagDefaults(allSources))
	if err != nil {
		return nil, fmt.Errorf("initialize source tags: %w", err)
	}
	applySourceTags(allSources, sourceTags)
	applySourceTags(defaultSources, sourceTags)

	pageSize := webPageSizeFromConfig(cfg)

	warnings := collectSiteWarnings(runtime)
	stats := collectSiteStats(runtime)
	generalConfig, _ := config.LoadGeneralConfig()

	return &Service{
		Config:         cfg,
		ConfigPath:     configPath,
		GeneralConfig:  generalConfig,
		Runtime:        runtime,
		DefaultSources: defaultSources,
		AllSources:     allSources,
		Tasks:          tasks,
		PageSize:       pageSize,
		SiteWarnings:   warnings,
		SiteStats:      stats,
		ContentCache:   newWebContentCache(),
		DiscoveryCache: newWebDiscoveryCache(),
	}, nil
}

// Each request keeps its configuration snapshot for its entire lifetime.
// Reloads publish a complete replacement while retaining active tasks.
type liveService struct {
	current atomic.Pointer[Service]
	mu      sync.Mutex
}

func (live *liveService) reload() error {
	live.mu.Lock()
	defer live.mu.Unlock()
	current := live.current.Load()
	next, err := loadService(current.ConfigPath, current.Tasks)
	if err == nil {
		live.current.Store(next)
	}
	return err
}

func (s *Service) contentCache() *webContentCache {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.ContentCache == nil {
		s.ContentCache = newWebContentCache()
	}
	return s.ContentCache
}

func (s *Service) resetContentCache() {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.ContentCache = newWebContentCache()
}

func collectSiteWarnings(runtime *app.Runtime) []SiteWarning {
	if runtime == nil || runtime.Registry == nil {
		return nil
	}
	available := descriptorKeySet(searchableSourceDescriptors(runtime.Registry.AllSiteDescriptors()))
	warnings := make([]SiteWarning, 0, 2)
	if _, ok := available["esjzone"]; ok {
		warnings = append(warnings, SiteWarning{
			SiteKey:     "esjzone",
			Message:     "临时提示：ESJ Zone 标签搜索偶发超时；遇到 context deadline exceeded 时可先取消该渠道、稍后重试，或在站点配置里添加可用镜像。",
			Level:       "info",
			ActionLabel: "配置站点",
			ActionLink:  "#site-config",
			Transient:   true,
		})
	}
	if _, ok := available["n8novel"]; ok {
		warnings = append(warnings, SiteWarning{
			SiteKey:   "n8novel",
			Message:   "临时提示：无限轻小说近期可能返回 403，已在搜索结果里按临时失败提示处理；可稍后重试或暂时取消该渠道。",
			Level:     "info",
			Transient: true,
		})
	}
	return warnings
}

func collectSiteStats(runtime *app.Runtime) []SiteStat {
	if runtime == nil || runtime.Config == nil || runtime.Registry == nil {
		return nil
	}
	descriptors := runtime.Registry.AllSiteDescriptors()
	stats := make([]SiteStat, 0, len(descriptors))
	for _, descriptor := range descriptors {
		resolved := runtime.Config.ResolveSiteConfig(descriptor.Key)
		fields := make([]string, 0, 6)
		if strings.TrimSpace(resolved.Username) != "" {
			fields = append(fields, "用户名")
		}
		if strings.TrimSpace(resolved.Password) != "" {
			fields = append(fields, "密码")
		}
		if strings.TrimSpace(resolved.Cookie) != "" {
			fields = append(fields, "Cookie")
		}
		if len(resolved.MirrorHosts) > 0 {
			fields = append(fields, "镜像")
		}
		if resolved.General.Workers > 0 {
			fields = append(fields, fmt.Sprintf("协程=%d", resolved.General.Workers))
		}
		if !resolved.General.Output.IncludePicture {
			fields = append(fields, "不抓图")
		}
		if len(fields) > 0 {
			stats = append(stats, SiteStat{
				SiteKey: descriptor.Key,
				Enabled: fields,
			})
		}
	}
	return stats
}

func disableWebAssetCache(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
}

func newRouter(initial *Service) *gin.Engine {
	var live liveService
	live.current.Store(initial)
	gin.SetMode(gin.ReleaseMode)
	router := gin.Default()
	router.SetTrustedProxies(nil)

	tmpl := template.Must(template.New("").Funcs(template.FuncMap{
		"toJSON": func(value any) template.JS {
			data, err := json.Marshal(value)
			if err != nil {
				return template.JS("null")
			}
			return template.JS(data)
		},
	}).ParseFS(templateFS, "templates/index.html"))
	router.SetHTMLTemplate(tmpl)

	router.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, RoutePrefix)
	})

	group := router.Group(RoutePrefix)
	group.GET("/", func(c *gin.Context) {
		service := live.current.Load()
		disableWebAssetCache(c)
		c.HTML(http.StatusOK, "index.html", gin.H{
			"Root":           RoutePrefix,
			"DefaultSources": service.DefaultSources,
			"AllSources":     service.AllSources,
			"PageSize":       service.PageSize,
			"SiteWarnings":   service.SiteWarnings,
			"SiteStats":      service.SiteStats,
			"GeneralConfig":  service.GeneralConfig,
			"Version":        currentVersionInfo(),
		})
	})
	group.GET("/style.css", func(c *gin.Context) {
		disableWebAssetCache(c)
		c.FileFromFS("templates/style.css", http.FS(templateFS))
	})
	group.GET("/icon-256.png", func(c *gin.Context) {
		c.FileFromFS("templates/icon-256.png", http.FS(templateFS))
	})
	group.GET("/app.js", func(c *gin.Context) {
		disableWebAssetCache(c)
		c.FileFromFS("templates/app.js", http.FS(templateFS))
	})
	group.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	group.GET("/api/meta", func(c *gin.Context) {
		service := live.current.Load()
		c.JSON(http.StatusOK, gin.H{
			"default_sources": service.DefaultSources,
			"all_sources":     service.AllSources,
			"site_warnings":   service.SiteWarnings,
			"site_stats":      service.SiteStats,
			"general_config":  service.GeneralConfig,
			"version":         currentVersionInfo(),
		})
	})
	group.GET("/api/version", func(c *gin.Context) {
		c.JSON(http.StatusOK, currentVersionInfo())
	})
	installer := currentDesktopInstaller()
	if installer != nil {
		group.POST("/api/version/install", installer.install)
		group.GET("/api/version/progress", installer.reportProgress)
	}
	group.POST("/api/version/check", func(c *gin.Context) {
		var req struct {
			Mirror string `json:"mirror"`
		}
		if c.Request.ContentLength > 0 {
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
				return
			}
		}
		result := checkLatestVersion(c.Request.Context(), req.Mirror)
		installer.addActions(&result, c.Request)
		c.JSON(http.StatusOK, result)
	})
	group.GET("/api/general-config", func(c *gin.Context) {
		record, err := config.LoadGeneralConfig()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": record})
	})
	group.PUT("/api/general-config", func(c *gin.Context) {
		var req config.GeneralConfigRecord
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		record, err := config.SaveGeneralConfig(req)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if err := live.reload(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": record})
	})
	group.GET("/api/site-configs", func(c *gin.Context) {
		configs, err := config.ListSiteCatalog()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"items":            configs,
			"param_supports":   config.SiteParameterSupports(),
			"managed_site_key": config.SiteCatalogSupportedKeys(),
		})
	})
	group.PUT("/api/site-configs/:site", func(c *gin.Context) {
		siteKey := strings.TrimSpace(c.Param("site"))
		if siteKey == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site is required"})
			return
		}

		var req struct {
			LoginRequired *bool    `json:"login_required"`
			WorkerLimit   *int     `json:"worker_limit"`
			FetchImages   *bool    `json:"fetch_images"`
			LocaleStyle   *string  `json:"locale_style"`
			Username      *string  `json:"username"`
			Password      *string  `json:"password"`
			Cookie        *string  `json:"cookie"`
			MirrorHosts   []string `json:"mirror_hosts"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}

		update := config.SiteCatalogUpdate{
			LoginRequired: req.LoginRequired,
			WorkerLimit:   req.WorkerLimit,
			FetchImages:   req.FetchImages,
			LocaleStyle:   req.LocaleStyle,
			Username:      req.Username,
			Password:      req.Password,
			Cookie:        req.Cookie,
		}
		if req.MirrorHosts != nil {
			mirrors := req.MirrorHosts
			update.MirrorHosts = &mirrors
		}

		item, err := config.UpsertSiteCatalog(siteKey, update)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := live.reload(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		service := live.current.Load()
		c.JSON(http.StatusOK, gin.H{
			"item":          item,
			"site_warnings": service.SiteWarnings,
			"site_stats":    service.SiteStats,
		})
	})
	group.GET("/api/source-tags", func(c *gin.Context) {
		items, err := config.ListSourceTags()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	})
	group.PUT("/api/source-tags/:site", func(c *gin.Context) {
		service := live.current.Load()
		siteKey := strings.ToLower(strings.TrimSpace(c.Param("site")))
		if !service.hasSource(siteKey) {
			c.JSON(http.StatusNotFound, gin.H{"error": "source is not available"})
			return
		}
		var req struct {
			Tags []string `json:"tags"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		item, err := config.UpdateSourceTags(siteKey, req.Tags)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := live.reload(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})
	group.GET("/api/books/detail", func(c *gin.Context) {
		service := live.current.Load()
		siteKey := strings.TrimSpace(c.Query("site"))
		bookID := strings.TrimSpace(c.Query("book_id"))
		if siteKey == "" || bookID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site and book_id are required"})
			return
		}

		if !siteSupportsDownload(service.Runtime.Registry, siteKey) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "selected site must support download"})
			return
		}

		page := queryPositiveInt(c, "chapter_page", 1)
		size := min(queryPositiveInt(c, "chapter_page_size", defaultWebChapterPageSize), maxWebChapterPageSize)
		if queryBool(c.Query("local")) {
			loadPage := service.Runtime.Library.LoadBookPage
			if queryBool(c.Query("catalog_only")) {
				loadPage = service.Runtime.Library.LoadCatalogPage
			}
			book, total, err := loadPage(siteKey, bookID, page, size)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "book has not been downloaded to server local storage"})
				return
			}
			style := service.Config.ResolveSiteConfig(siteKey).General.LocaleStyle
			book = textconv.NormalizeBookLocale(book, style)
			c.JSON(http.StatusOK, bookDetailResponse{*book, chapterPage(total, page, size)})
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), detailTimeoutForSite(siteKey))
		defer cancel()

		book, err := service.bookDetail(ctx, siteKey, bookID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		c.JSON(http.StatusOK, paginateBookDetail(book, page, size))
	})
	group.POST("/api/books/cache/export", func(c *gin.Context) { live.current.Load().exportBookCache(c) })
	group.POST("/api/books/cache/import", func(c *gin.Context) { live.current.Load().importBookCache(c) })
	group.GET("/api/books/cached", func(c *gin.Context) {
		service := live.current.Load()
		siteKey := strings.TrimSpace(c.Query("site"))
		bookID := strings.TrimSpace(c.Query("book_id"))
		if siteKey == "" || bookID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site and book_id are required"})
			return
		}
		cached, err := service.bookCachedStatus(siteKey, bookID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"cached": cached})
	})
	group.GET("/api/discovery/catalog", func(c *gin.Context) { live.current.Load().handleDiscoveryCatalog(c) })
	group.GET("/api/discovery/list", func(c *gin.Context) { live.current.Load().handleDiscoveryList(c) })
	group.GET("/api/discovery/trending", func(c *gin.Context) { live.current.Load().handleDiscoveryTrending(c) })
	group.POST("/api/search", func(c *gin.Context) {
		service := live.current.Load()
		var req searchRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		req.Keyword = strings.TrimSpace(req.Keyword)
		if req.Keyword == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "keyword is required"})
			return
		}

		if looksLikeWebURL(req.Keyword) {
			response, err := service.resolveURLSearch(c.Request.Context(), req.Keyword)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, response)
			return
		}

		sites := app.NormalizeSiteKeys(req.Sites)
		allowedSites := descriptorKeySet(service.AllSources)
		if len(sites) > 0 {
			sites = filterAllowedSites(sites, allowedSites)
			if len(sites) == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "selected sites must support search"})
				return
			}
		}
		if len(sites) == 0 {
			if strings.EqualFold(strings.TrimSpace(req.Scope), "all") {
				sites = descriptorKeys(service.AllSources)
			} else {
				sites = descriptorKeys(service.DefaultSources)
			}
		}
		if len(sites) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "no searchable sources available"})
			return
		}
		req.Tag = strings.TrimSpace(req.Tag)
		if req.Tag != "" && len(sites) != 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "tag search requires exactly one source"})
			return
		}
		page := clampPositive(req.Page, 1)
		pageSize := clampPositive(req.PageSize, service.PageSize)
		// Bound requests before passing them to providers that allocate by limit.
		const maxSearchWindow = 10000
		if pageSize <= 0 || page > maxSearchWindow/pageSize || max(req.SiteLimit, req.Limit) > maxSearchWindow+1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "search window exceeds 10000 results"})
			return
		}
		fetchLimit := page*pageSize + 1
		siteLimit := max(req.SiteLimit, fetchLimit)

		ctx, cancel := context.WithTimeout(c.Request.Context(), searchTimeoutForSites(sites))
		defer cancel()

		response, err := service.Runtime.HybridSearch(ctx, req.Keyword, app.HybridSearchOptions{
			Sites:        sites,
			OverallLimit: max(req.Limit, fetchLimit),
			PerSiteLimit: siteLimit,
			Exact:        req.Exact,
			Tag:          req.Tag,
		})
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		c.JSON(http.StatusOK, paginateSearchResponse(response, page, pageSize))
	})
	group.POST("/api/sources/speedtest", func(c *gin.Context) {
		service := live.current.Load()
		var req sourceSpeedRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		response := service.runSourceSpeedTest(c.Request.Context(), req)
		c.JSON(http.StatusOK, response)
	})
	group.POST("/api/download-tasks", func(c *gin.Context) {
		service := live.current.Load()
		var req downloadRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		req.Site = strings.TrimSpace(req.Site)
		req.BookID = strings.TrimSpace(req.BookID)
		req.Title = strings.TrimSpace(req.Title)
		req.CoverURL = strings.TrimSpace(req.CoverURL)
		if req.Site == "" || req.BookID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site and book_id are required"})
			return
		}

		target := normalizeWebTaskTarget(req.Target)
		req.Target = target
		formats := append([]string(nil), req.Formats...)
		if target == DownloadTaskTargetLocal || target == DownloadTaskTargetShelf {
			formats = nil
		}

		task := service.Tasks.Create(req.Site, req.BookID, DownloadTaskOptions{
			Title:    req.Title,
			CoverURL: req.CoverURL,
			Target:   target,
			Formats:  formats,
		})
		service.startDownloadTask(task.ID, req)

		c.JSON(http.StatusAccepted, gin.H{
			"task": task,
		})
	})
	group.GET("/api/download-tasks", func(c *gin.Context) {
		service := live.current.Load()
		c.JSON(http.StatusOK, gin.H{"tasks": service.Tasks.List()})
	})
	group.GET("/api/download-tasks/:id", func(c *gin.Context) {
		service := live.current.Load()
		task, ok := service.Tasks.Snapshot(c.Param("id"))
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"task": task})
	})
	group.DELETE("/api/download-tasks/:id", func(c *gin.Context) {
		service := live.current.Load()
		id := strings.TrimSpace(c.Param("id"))
		if !service.Tasks.Delete(id) {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"deleted": id})
	})
	group.GET("/api/download-file", func(c *gin.Context) {
		filePath := strings.TrimSpace(c.Query("path"))
		if filePath == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "path is required"})
			return
		}

		root, err := filepath.Abs(live.current.Load().Config.General.OutputDir)
		path, errPath := filepath.Abs(filePath)
		rel, errRel := filepath.Rel(root, path)
		ext := strings.ToLower(filepath.Ext(path))
		if err != nil || errPath != nil || errRel != nil || !filepath.IsLocal(rel) ||
			(ext != ".epub" && ext != ".txt" && ext != ".html" && !strings.HasSuffix(rel, cacheSuffix)) {
			c.JSON(http.StatusNotFound, gin.H{"error": "file not found"})
			return
		}
		f, err := os.OpenInRoot(root, rel)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "file not found"})
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			c.JSON(http.StatusNotFound, gin.H{"error": "file not found"})
			return
		}
		name := filepath.Base(rel)
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		http.ServeContent(c.Writer, c.Request, name, info.ModTime(), f)
	})
	group.GET("/api/chapter-content", func(c *gin.Context) {
		service := live.current.Load()
		siteKey := strings.TrimSpace(c.Query("site"))
		bookID := strings.TrimSpace(c.Query("book_id"))
		chapterID := strings.TrimSpace(c.Query("chapter_id"))
		chapterTitle := strings.TrimSpace(c.Query("title"))
		chapterURL := strings.TrimSpace(c.Query("url"))
		if siteKey == "" || bookID == "" || (chapterID == "" && chapterTitle == "" && chapterURL == "") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site, book_id, and chapter identity are required"})
			return
		}

		timeout := chapterContentTimeoutForSite(siteKey)
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()

		ch := model.Chapter{ID: chapterID, Title: chapterTitle, URL: chapterURL}
		if queryBool(c.Query("local")) {
			result, err := service.readStoredChapter(siteKey, bookID, ch)
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, os.ErrNotExist) {
				c.JSON(http.StatusNotFound, gin.H{"error": "chapter has not been downloaded to server local storage"})
				return
			}
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read local chapter"})
				return
			}
			resolved := service.Config.ResolveSiteConfig(siteKey)
			c.JSON(http.StatusOK, gin.H{"chapter": normalizeChapterForWeb(result, resolved.General.LocaleStyle)})
			return
		}

		result, err := service.chapterContent(ctx, siteKey, bookID, ch)
		if errors.Is(err, context.DeadlineExceeded) {
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": "chapter request timed out"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		c.JSON(http.StatusOK, gin.H{"chapter": result})
	})

	registerBookshelfRoutes(group, &live)

	return router
}

// parseBookshelfParentID extracts an optional parent_id from the request. The
// returned ok flag is true when the parameter was syntactically valid (or
// missing); false signals a 400 should be returned.
func parseBookshelfParentID(raw string) (*uint, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" || strings.EqualFold(raw, "null") || strings.EqualFold(raw, "root") {
		return nil, true
	}
	value, err := strconv.ParseUint(raw, 10, strconv.IntSize)
	if err != nil || value == 0 {
		return nil, false
	}
	parent := uint(value)
	return &parent, true
}

func parseBookshelfID(raw string) (uint, bool) {
	value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, strconv.IntSize)
	if err != nil || value == 0 {
		return 0, false
	}
	return uint(value), true
}

func normalizeWebTaskTarget(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DownloadTaskTargetExport, DownloadTaskTargetBrowser:
		return DownloadTaskTargetExport
	default:
		return DownloadTaskTargetLocal
	}
}

func registerBookshelfRoutes(group *gin.RouterGroup, live *liveService) {
	group.GET("/api/bookshelf/items", func(c *gin.Context) {
		parentID, ok := parseBookshelfParentID(c.Query("parent_id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid parent_id"})
			return
		}
		page := queryPositiveInt(c, "page", 1)
		pageSize := queryPositiveInt(c, "page_size", 0)
		items := make([]config.BookshelfItem, 0)
		total := 0
		bookTotal := 0
		var err error
		if pageSize > 0 {
			if pageSize > 200 {
				pageSize = 200
			}
			if page-1 > math.MaxInt/pageSize {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page"})
				return
			}
			offset := (page - 1) * pageSize
			items, total, err = config.ListBookshelfItemsPage(parentID, offset, pageSize)
		} else {
			// Legacy callers without paging still get the whole folder.
			items, err = config.ListBookshelfItems(parentID)
			total = len(items)
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		bookTotal, err = config.CountBookshelfBooks(parentID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		pages := 1
		if pageSize > 0 {
			if total == 0 {
				pages = 1
			} else {
				pages = (total + pageSize - 1) / pageSize
			}
		}
		var breadcrumb []config.BookshelfItem
		if parentID != nil {
			breadcrumb, err = config.BookshelfBreadcrumb(*parentID)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"items":      items,
			"breadcrumb": breadcrumb,
			"total":      total,
			"book_total": bookTotal,
			"page":       page,
			"page_size":  pageSize,
			"pages":      pages,
		})
	})

	group.POST("/api/bookshelf/folders", func(c *gin.Context) {
		var body struct {
			ParentID *uint  `json:"parent_id"`
			Name     string `json:"name"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		item, err := config.CreateBookshelfFolder(body.ParentID, body.Name)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})

	group.POST("/api/bookshelf/books", func(c *gin.Context) {
		var body struct {
			ParentID      *uint  `json:"parent_id"`
			Site          string `json:"site"`
			BookID        string `json:"book_id"`
			Title         string `json:"title"`
			Author        string `json:"author"`
			CoverURL      string `json:"cover_url"`
			Description   string `json:"description"`
			LatestChapter string `json:"latest_chapter"`
			SourceURL     string `json:"source_url"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		item, err := config.AddBookshelfBook(config.BookshelfBookInput{
			ParentID:      body.ParentID,
			Site:          body.Site,
			BookID:        body.BookID,
			Title:         body.Title,
			Author:        body.Author,
			CoverURL:      body.CoverURL,
			Description:   body.Description,
			LatestChapter: body.LatestChapter,
			SourceURL:     body.SourceURL,
		})
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})

	group.PATCH("/api/bookshelf/items/:id", func(c *gin.Context) {
		id, ok := parseBookshelfID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		var body struct {
			Name        *string `json:"name,omitempty"`
			ParentID    *uint   `json:"parent_id,omitempty"`
			ClearParent bool    `json:"clear_parent,omitempty"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		patch := config.BookshelfMutation{
			Name:        body.Name,
			ParentID:    body.ParentID,
			ClearParent: body.ClearParent,
		}
		item, err := config.UpdateBookshelfItem(id, patch)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})

	group.DELETE("/api/bookshelf/items/:id", func(c *gin.Context) {
		id, ok := parseBookshelfID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		if err := config.DeleteBookshelfItem(id); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"deleted": id})
	})

	group.POST("/api/bookshelf/items/:id/cache", func(c *gin.Context) {
		service := live.current.Load()
		id, ok := parseBookshelfID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		item, err := config.GetBookshelfItem(id)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "bookshelf item not found"})
			return
		}
		if item.Kind != config.BookshelfItemKindBook {
			c.JSON(http.StatusBadRequest, gin.H{"error": "only book items can be cached"})
			return
		}
		if strings.TrimSpace(item.Site) == "" || strings.TrimSpace(item.BookID) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bookshelf item is missing site/book_id"})
			return
		}
		task := service.Tasks.Create(item.Site, item.BookID, DownloadTaskOptions{
			Target: DownloadTaskTargetLocal,
		})
		service.startDownloadTask(task.ID, downloadRequest{
			Site:   item.Site,
			BookID: item.BookID,
			Target: DownloadTaskTargetLocal,
		})
		c.JSON(http.StatusAccepted, gin.H{"task": task})
	})

	group.POST("/api/bookshelf/items/:id/touch", func(c *gin.Context) {
		id, ok := parseBookshelfID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		item, err := config.TouchBookshelfItem(id)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})

	group.GET("/api/bookshelf/progress", func(c *gin.Context) {
		siteKey := strings.TrimSpace(c.Query("site"))
		bookID := strings.TrimSpace(c.Query("book_id"))
		if siteKey == "" || bookID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site and book_id are required"})
			return
		}
		item, ok, err := config.FindBookshelfProgress(siteKey, bookID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if !ok {
			c.JSON(http.StatusOK, gin.H{"item": nil})
			return
		}
		c.JSON(http.StatusOK, gin.H{"item": item})
	})

	group.POST("/api/bookshelf/progress", func(c *gin.Context) {
		var body struct {
			Site          string `json:"site"`
			BookID        string `json:"book_id"`
			ChapterID     string `json:"chapter_id"`
			ChapterIndex  int    `json:"chapter_index"`
			ChapterTitle  string `json:"chapter_title"`
			Page          int    `json:"page"`
			Title         string `json:"title"`
			Author        string `json:"author"`
			CoverURL      string `json:"cover_url"`
			Description   string `json:"description"`
			LatestChapter string `json:"latest_chapter"`
			SourceURL     string `json:"source_url"`
		}
		if err := c.BindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
			return
		}
		if strings.TrimSpace(body.Site) == "" || strings.TrimSpace(body.BookID) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "site and book_id are required"})
			return
		}
		item, _, err := config.UpdateBookshelfProgress(config.BookshelfProgressInput{
			Site:          body.Site,
			BookID:        body.BookID,
			ChapterID:     body.ChapterID,
			ChapterIndex:  body.ChapterIndex,
			ChapterTitle:  body.ChapterTitle,
			Page:          body.Page,
			Title:         body.Title,
			Author:        body.Author,
			CoverURL:      body.CoverURL,
			Description:   body.Description,
			LatestChapter: body.LatestChapter,
			SourceURL:     body.SourceURL,
		})
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"updated": true, "item": item})
	})

	group.GET("/api/bookshelf/history", func(c *gin.Context) {
		page := queryPositiveInt(c, "page", 1)
		pageSize := queryPositiveInt(c, "page_size", 0)
		limit := 0
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			if value, err := strconv.Atoi(raw); err == nil {
				limit = value
			}
		}
		items := make([]config.BookshelfItem, 0)
		total := 0
		var err error
		if pageSize > 0 {
			if pageSize > 200 {
				pageSize = 200
			}
			if page-1 > math.MaxInt/pageSize {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page"})
				return
			}
			offset := (page - 1) * pageSize
			items, total, err = config.ListBookshelfHistoryPage(offset, pageSize)
		} else {
			// Legacy callers pass limit; keep the same most-recent-first
			// truncation semantics while still reporting the true total.
			items, err = config.ListBookshelfHistory(limit)
			if err == nil {
				total, _ = config.CountBookshelfHistory()
				if total < len(items) {
					total = len(items)
				}
			}
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		pages := 1
		if pageSize > 0 {
			if total == 0 {
				pages = 1
			} else {
				pages = (total + pageSize - 1) / pageSize
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"items":     items,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
			"pages":     pages,
		})
	})
}

func looksLikeWebURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return strings.TrimSpace(parsed.Host) != ""
}

func (s *Service) resolveURLSearch(ctx context.Context, rawURL string) (paginatedSearchResponse, error) {
	resolved, ok := site.ResolveURL(s.Runtime.Registry, rawURL)
	if !ok || resolved == nil || strings.TrimSpace(resolved.SiteKey) == "" || strings.TrimSpace(resolved.BookID) == "" {
		return paginatedSearchResponse{}, fmt.Errorf("无法识别该链接，当前仅支持受支持站点的书籍详情或章节链接")
	}
	if !siteSupportsDownload(s.Runtime.Registry, resolved.SiteKey) {
		return paginatedSearchResponse{}, fmt.Errorf("该链接所属站点当前不支持 Web 下载")
	}
	detailCtx, cancel := context.WithTimeout(ctx, detailTimeoutForSite(resolved.SiteKey))
	defer cancel()
	book, err := s.bookDetail(detailCtx, resolved.SiteKey, resolved.BookID)
	if err != nil {
		return paginatedSearchResponse{}, err
	}

	itemURL := strings.TrimSpace(resolved.Canonical)
	if itemURL == "" {
		itemURL = strings.TrimSpace(book.SourceURL)
	}
	if itemURL == "" {
		itemURL = strings.TrimSpace(rawURL)
	}

	primary := model.SearchResult{
		Site:        resolved.SiteKey,
		BookID:      resolved.BookID,
		Title:       strings.TrimSpace(book.Title),
		Author:      strings.TrimSpace(book.Author),
		Description: strings.TrimSpace(book.Description),
		URL:         itemURL,
		CoverURL:    strings.TrimSpace(book.CoverURL),
	}
	if primary.Title == "" {
		primary.Title = resolved.BookID
	}
	if primary.Author == "" {
		primary.Author = "Unknown"
	}

	response := app.HybridSearchResponse{
		Keyword: rawURL,
		Sites:   []string{resolved.SiteKey},
		Results: []app.HybridSearchResult{{
			Key:           resolved.SiteKey + "|" + resolved.BookID,
			Title:         primary.Title,
			Author:        primary.Author,
			Description:   primary.Description,
			CoverURL:      primary.CoverURL,
			PreferredSite: resolved.SiteKey,
			Primary:       primary,
			Variants:      []model.SearchResult{primary},
			SourceCount:   1,
			Score:         1,
			Relevance:     1,
		}},
	}
	return paginateSearchResponse(response, 1, 1), nil
}

func (s *Service) startDownloadTask(taskID string, req downloadRequest) {
	go func() {
		defer s.resetContentCache()

		s.Tasks.MarkLoadingChapters(taskID, req.Site, req.BookID)

		runtime := s.newTaskRuntime(taskID)
		var result webExportResult
		var err error
		if req.Target == DownloadTaskTargetExport || req.Target == DownloadTaskTargetBrowser {
			result, err = s.runExportTask(taskID, runtime, req)
			if err == nil && len(result.Exported) == 0 {
				err = fmt.Errorf("export returned no result")
			}
		} else {
			result, err = downloadBook(runtime, req, true)
			if req.Title != "" {
				result.Title = req.Title
			}
			if req.CoverURL != "" {
				result.CoverURL = req.CoverURL
			}
		}
		if err != nil {
			s.Tasks.MarkFailed(taskID, err)
			return
		}
		if result.TotalChapters > 0 {
			if err := config.UpdateBookshelfCacheStats(req.Site, req.BookID, result.TotalChapters, result.CachedChapters); err != nil {
				fmt.Printf("warn: update bookshelf cache stats failed: %v\n", err)
			}
		}
		s.Tasks.MarkCompleted(taskID, result.Title, result.CoverURL, result.Exported)
	}()
}

type webExportResult struct {
	Title          string
	CoverURL       string
	TotalChapters  int
	CachedChapters int
	Exported       []string
}

// runExportTask prefers a complete local copy, then refreshes from the site,
// and finally falls back to whatever is already cached so transient site
// failures do not make a previously downloaded book impossible to export.
func (s *Service) runExportTask(taskID string, runtime *app.Runtime, req downloadRequest) (webExportResult, error) {
	book, _, loadErr := runtime.LoadStoredBook(req.Site, req.BookID, "")
	if loadErr != nil || len(book.Chapters) == 0 {
		return downloadBook(runtime, req, false)
	}
	result := exportResultFromBook(book, nil)
	if result.CachedChapters < result.TotalChapters {
		refreshed, err := downloadBook(runtime, req, false)
		if err == nil || result.CachedChapters == 0 {
			return refreshed, err
		}
	}
	s.Tasks.MarkExporting(taskID, result.CachedChapters, result.TotalChapters)
	cfg := runtime.Config.ResolveSiteConfig(req.Site).General
	paths, err := runtime.Exporter.Export(book, req.Site, cfg.Output, cfg.OutputDir, req.Formats)
	result.Exported = paths
	return result, err
}

func downloadBook(runtime *app.Runtime, req downloadRequest, skipExport bool) (webExportResult, error) {
	results, err := runtime.Download(context.Background(), req.Site, []model.BookRef{{BookID: req.BookID}}, req.Formats, skipExport)
	if err != nil {
		return webExportResult{}, err
	}
	if len(results) == 0 || results[0].Book == nil {
		return webExportResult{}, fmt.Errorf("download returned no result")
	}
	return exportResultFromBook(results[0].Book, results[0].Exported), nil
}

func exportResultFromBook(book *model.Book, exported []string) webExportResult {
	result := webExportResult{
		Title: book.Title, CoverURL: strings.TrimSpace(book.CoverURL),
		TotalChapters: len(book.Chapters), Exported: exported,
	}
	for _, ch := range book.Chapters {
		if strings.TrimSpace(ch.Content) != "" {
			result.CachedChapters++
		}
	}
	return result
}

func (s *Service) newTaskRuntime(taskID string) *app.Runtime {
	console := ui.NewConsole(strings.NewReader(""), io.Discard, io.Discard)
	runtime := app.NewRuntime(s.Config, console)
	runtime.Progress = &taskReporter{
		store:  s.Tasks,
		taskID: taskID,
	}
	return runtime
}

// bookCachedStatus 轻量查询本地缓存状态（不读取章节内容）。
func (s *Service) bookCachedStatus(siteKey, bookID string) (bool, error) {
	if s.Runtime == nil || s.Runtime.Library == nil {
		return false, fmt.Errorf("local library is not available")
	}
	return s.Runtime.Library.BookCached(siteKey, bookID)
}

func (s *Service) bookDetail(ctx context.Context, siteKey, bookID string) (*model.Book, error) {
	book, err := s.contentCache().books.load(ctx, contentKey{site: siteKey, book: bookID}, webBookDetailCacheTTL, func() (*model.Book, error) {
		return s.fetchBookDetail(ctx, siteKey, bookID)
	})
	return book.Clone(), err
}

func (s *Service) fetchBookDetail(ctx context.Context, siteKey, bookID string) (*model.Book, error) {
	resolved := s.Config.ResolveSiteConfig(siteKey)
	client, err := s.Runtime.Registry.Build(siteKey, resolved)
	if err != nil {
		return nil, err
	}

	book, err := client.DownloadPlan(ctx, model.BookRef{BookID: bookID})
	if err != nil {
		return nil, err
	}
	if book == nil {
		return nil, fmt.Errorf("download plan returned no book")
	}
	if strings.TrimSpace(book.Site) == "" {
		book.Site = siteKey
	}
	if strings.TrimSpace(book.ID) == "" {
		book.ID = bookID
	}
	book = textconv.NormalizeBookLocale(book, resolved.General.LocaleStyle)
	return book, nil
}

func (s *Service) chapterContent(ctx context.Context, siteKey, bookID string, chapter model.Chapter) (model.Chapter, error) {
	key := contentKey{siteKey, bookID, chapter.ID, chapter.URL, chapter.Title}
	return s.contentCache().chapters.load(ctx, key, webChapterContentCacheTTL, func() (model.Chapter, error) {
		return s.fetchChapterContent(ctx, siteKey, bookID, chapter)
	})
}

func (s *Service) fetchChapterContent(ctx context.Context, siteKey, bookID string, chapter model.Chapter) (model.Chapter, error) {
	resolved := s.Config.ResolveSiteConfig(siteKey)
	if cached, ok := s.lookupChapterInLibrary(siteKey, bookID, chapter); ok {
		return normalizeChapterForWeb(cached, resolved.General.LocaleStyle), nil
	}
	client, err := s.Runtime.Registry.Build(siteKey, resolved)
	if err != nil {
		return chapter, err
	}
	loaded, err := client.FetchChapter(ctx, bookID, chapter)
	if err != nil {
		return loaded, err
	}
	return normalizeChapterForWeb(loaded, resolved.General.LocaleStyle), nil
}

// lookupChapterInLibrary returns a chapter previously persisted into the local
// library (e.g. via a shelf-target download). Matching prefers the chapter ID;
// falling back to URL and title keeps it resilient to ID drift across sites.
func (s *Service) lookupChapterInLibrary(siteKey, bookID string, chapter model.Chapter) (model.Chapter, bool) {
	if s.Runtime == nil || s.Runtime.Library == nil {
		return model.Chapter{}, false
	}
	cached, err := s.readStoredChapter(siteKey, bookID, chapter)
	return cached, err == nil
}

func (s *Service) readStoredChapter(siteKey, bookID string, chapter model.Chapter) (model.Chapter, error) {
	cached, err := s.Runtime.Library.LookupChapter(siteKey, bookID, chapter)
	if err == nil && siteKey == "biquge345" {
		cached = site.CleanBiquge345Chapter(cached)
		if !cached.Downloaded {
			return model.Chapter{}, sql.ErrNoRows
		}
	}
	return cached, err
}

func normalizeChapterForWeb(chapter model.Chapter, localeStyle string) model.Chapter {
	chapter.Content = textconv.NormalizeParagraphs(textconv.CleanAdContent(chapter.Content))
	return textconv.NormalizeChapterLocale(chapter, localeStyle)
}

type taskReporter struct {
	store    *DownloadTaskStore
	taskID   string
	lastEmit time.Time
	lastDone int
}

func (r *taskReporter) OnBookStart(siteKey, bookID, title string, total int) {
	r.lastEmit = time.Time{}
	r.lastDone = 0
	r.store.MarkRunning(r.taskID, siteKey, bookID, title, total)
}

func (r *taskReporter) OnBookProgress(done, total int, chapterTitle string) {
	now := time.Now().UTC()
	if total > 0 && done < total {
		if !r.lastEmit.IsZero() && now.Sub(r.lastEmit) < 350*time.Millisecond && done-r.lastDone < 3 {
			return
		}
	}
	r.lastEmit = now
	r.lastDone = done
	r.store.MarkProgress(r.taskID, done, total, chapterTitle)
}

func (r *taskReporter) OnBookComplete(done, total int) {
	r.store.MarkExporting(r.taskID, done, total)
}

func openBrowser(url string) error {
	switch goRuntime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}

func searchableSourceDescriptors(items []site.SiteDescriptor) []site.SiteDescriptor {
	if len(items) == 0 {
		return nil
	}

	filtered := make([]site.SiteDescriptor, 0, len(items))
	for _, item := range items {
		if !item.Capabilities.Search {
			continue
		}
		if hideWebSource(item.Key) {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func sourceTagDefaults(items []site.SiteDescriptor) map[string][]string {
	defaults := make(map[string][]string, len(items))
	for _, item := range items {
		key := strings.ToLower(strings.TrimSpace(item.Key))
		if key == "" {
			continue
		}
		defaults[key] = append([]string(nil), item.Tags...)
	}
	return defaults
}

func applySourceTags(items []site.SiteDescriptor, tagsBySource map[string][]string) {
	for idx := range items {
		tags, ok := tagsBySource[strings.ToLower(strings.TrimSpace(items[idx].Key))]
		if !ok {
			continue
		}
		items[idx].Tags = append([]string(nil), tags...)
	}
}

func (s *Service) hasSource(siteKey string) bool {
	siteKey = strings.ToLower(strings.TrimSpace(siteKey))
	for _, item := range s.AllSources {
		if strings.EqualFold(item.Key, siteKey) {
			return true
		}
	}
	return false
}

// defaultAvailableDescriptors keeps only the descriptors whose key is in the
// curated default-available list, preserving the input ordering. Used to seed
// the UI's pre-selected channels on first visit.
func defaultAvailableDescriptors(items []site.SiteDescriptor) []site.SiteDescriptor {
	if len(items) == 0 {
		return nil
	}
	allowed := site.DefaultAvailableSiteSet()
	filtered := make([]site.SiteDescriptor, 0, len(allowed))
	for _, item := range items {
		if _, ok := allowed[item.Key]; !ok {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func siteSupportsDownload(registry *site.Registry, siteKey string) bool {
	if registry == nil {
		return false
	}
	descriptor, ok := registry.SiteDescriptor(siteKey)
	return ok && descriptor.Capabilities.Download
}

func descriptorKeys(items []site.SiteDescriptor) []string {
	if len(items) == 0 {
		return nil
	}

	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys
}

func descriptorKeySet(items []site.SiteDescriptor) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item.Key] = struct{}{}
	}
	return set
}

func filterAllowedSites(items []string, allowed map[string]struct{}) []string {
	if len(items) == 0 || len(allowed) == 0 {
		return nil
	}

	filtered := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := allowed[item]; !ok {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func paginateSearchResponse(response app.HybridSearchResponse, page, pageSize int) paginatedSearchResponse {
	page = clampPositive(page, 1)
	pageSize = clampPositive(pageSize, defaultWebPageSize)

	total := len(response.Results)
	offset := total
	if page-1 <= total/pageSize {
		offset = (page - 1) * pageSize
	}
	end := offset + min(pageSize, total-offset)
	hasNext := end < total
	response.Results = append([]app.HybridSearchResult{}, response.Results[offset:end]...)

	return paginatedSearchResponse{
		HybridSearchResponse: response,
		Page:                 page,
		PageSize:             pageSize,
		Total:                total,
		TotalExact:           !hasNext,
		HasPrev:              offset > 0,
		HasNext:              hasNext,
	}
}

func paginateBookDetail(book *model.Book, page, pageSize int) bookDetailResponse {
	if book == nil {
		return bookDetailResponse{}
	}
	size := min(clampPositive(pageSize, defaultWebChapterPageSize), maxWebChapterPageSize)
	info := chapterPage(len(book.Chapters), page, size)
	offset := (info.Page - 1) * size
	paged := *book
	paged.Tags = slices.Clone(book.Tags)
	paged.Chapters = append([]model.Chapter(nil), book.Chapters[offset:min(offset+size, info.Total)]...)
	return bookDetailResponse{paged, info}
}

func chapterPage(total, page, size int) chapterPageResponse {
	pages := 1 + max(total-1, 0)/size
	page = min(max(page, 1), pages)
	return chapterPageResponse{Page: page, PageSize: size, Total: total, HasPrev: page > 1, HasNext: page < pages}
}

func queryPositiveInt(c *gin.Context, key string, fallback int) int {
	if c == nil {
		return fallback
	}
	value, err := strconv.Atoi(strings.TrimSpace(c.Query(key)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func queryBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func webPageSizeFromConfig(cfg *config.Config) int {
	if cfg == nil || cfg.General.WebPageSize <= 0 {
		return defaultWebPageSize
	}
	return cfg.General.WebPageSize
}

func clampPositive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func searchTimeoutForSites(sites []string) time.Duration {
	timeout := 12 * time.Second
	for _, site := range sites {
		switch strings.ToLower(strings.TrimSpace(site)) {
		case "esjzone":
			timeout = max(timeout, 50*time.Second)
		case "fanqienovel":
			timeout = max(timeout, 60*time.Second)
		case "n8novel", "tongrenshe", "biquge5", "piaotia", "qbtr":
			timeout = max(timeout, 45*time.Second)
		case "tianyabooks", "linovelib":
			timeout = max(timeout, 3*time.Minute)
		case "aaatxt":
			timeout = max(timeout, 90*time.Second)
		}
	}
	return timeout
}

func detailTimeoutForSite(siteKey string) time.Duration {
	return searchTimeoutForSites([]string{siteKey})
}

func chapterContentTimeoutForSite(siteKey string) time.Duration {
	timeout := detailTimeoutForSite(siteKey)
	switch strings.ToLower(strings.TrimSpace(siteKey)) {
	case "alicesw":
		return 15 * time.Second
	default:
		if timeout < 30*time.Second {
			timeout = 30 * time.Second
		}
		return timeout
	}
}

func hideWebSource(siteKey string) bool {
	switch strings.ToLower(strings.TrimSpace(siteKey)) {
	case "tongrenshe":
		return true
	default:
		return false
	}
}

// sourceSpeedRequest is the body for /api/sources/speedtest. All fields are
// optional: when sites is empty every available downloadable source is tested,
// the keyword falls back to a generic Chinese probe, and the timeout uses a
// safe default tuned for slower mirrors.
type sourceSpeedRequest struct {
	Keyword          string   `json:"keyword"`
	Sites            []string `json:"sites"`
	PerSiteTimeoutMs int      `json:"per_site_timeout_ms"`
}

// sourceSpeedResult is the per-site outcome.
type sourceSpeedResult struct {
	Site      string `json:"site"`
	OK        bool   `json:"ok"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Count     int    `json:"count"`
	Samples   int    `json:"samples,omitempty"`
	Error     string `json:"error,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
}

// sourceSpeedResponse aggregates results across the tested sites.
type sourceSpeedResponse struct {
	Keyword string              `json:"keyword"`
	Results []sourceSpeedResult `json:"results"`
}

const (
	sourceSpeedDefaultKeyword     = "测试"
	sourceSpeedDefaultTimeout     = 8 * time.Second
	sourceSpeedMaxTimeout         = 30 * time.Second
	sourceSpeedSearchResultsLimit = 1

	// sourceSpeedFastSampleCutoff is the threshold below which the first
	// sample is trusted as-is. Sites slower than this earn a second probe so
	// that one-off network jitter does not dominate the reported latency.
	sourceSpeedFastSampleCutoff = 800 * time.Millisecond

	// sourceSpeedMaxParallelism caps how many sites are probed simultaneously.
	// With ~13 default sources and slower mirrors, an uncapped fan-out makes
	// every probe fight for the same bandwidth and skews the wall-clock
	// numbers upward. 8 keeps the test fast while leaving headroom.
	sourceSpeedMaxParallelism = 8
)

// siteSearcher is the minimum surface required by the speed probe. The
// production site.Site interface satisfies this; tests inject lightweight
// fakes without depending on the full Site contract.
type siteSearcher interface {
	Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error)
}

// speedProbe is the outcome of timing a single search call (possibly twice).
type speedProbe struct {
	Elapsed  time.Duration
	Count    int
	Samples  int
	TimedOut bool
	Err      error
}

// runSpeedProbe times one or two Search invocations against searcher and
// returns the best (minimum) elapsed time. A second sample is only taken when
// the first one succeeded but exceeded sourceSpeedFastSampleCutoff, so that
// slow-but-working mirrors don't get penalised for a single noisy first byte.
// Failed first probes are reported immediately; we never retry a failure.
func runSpeedProbe(parent context.Context, searcher siteSearcher, keyword string, timeout time.Duration) speedProbe {
	if timeout <= 0 {
		timeout = sourceSpeedDefaultTimeout
	}

	first := timedSearch(parent, searcher, keyword, timeout)
	probe := speedProbe{Elapsed: first.elapsed, Count: first.count, Samples: 1}
	if first.err != nil {
		probe.Err = first.err
		probe.TimedOut = first.timedOut
		return probe
	}

	if first.elapsed < sourceSpeedFastSampleCutoff {
		return probe
	}

	// Slow but successful → a second probe usually amortises DNS / TLS warmup.
	second := timedSearch(parent, searcher, keyword, timeout)
	probe.Samples = 2
	if second.err == nil && second.elapsed < probe.Elapsed {
		probe.Elapsed = second.elapsed
		probe.Count = second.count
	}
	return probe
}

type timedSearchOutcome struct {
	elapsed  time.Duration
	count    int
	err      error
	timedOut bool
}

// timedSearch issues a single bounded search and records elapsed wall time.
// timedOut is only set when our own deadline fired — a cancellation flowing in
// from the parent context (e.g. the HTTP request was abandoned) is not
// reported as a site-level timeout.
func timedSearch(parent context.Context, searcher siteSearcher, keyword string, timeout time.Duration) timedSearchOutcome {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	start := time.Now()
	items, err := searcher.Search(ctx, keyword, sourceSpeedSearchResultsLimit)
	elapsed := time.Since(start)

	out := timedSearchOutcome{elapsed: elapsed, count: len(items), err: err}
	if err != nil && parent.Err() == nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			out.timedOut = true
		}
	}
	return out
}

// runSourceSpeedTest fans out probes across the requested sites with a
// concurrency cap, so that simultaneous probes do not starve each other for
// bandwidth or sockets. The returned slice preserves the input order.
func (s *Service) runSourceSpeedTest(parent context.Context, req sourceSpeedRequest) sourceSpeedResponse {
	keyword := strings.TrimSpace(req.Keyword)
	if keyword == "" {
		keyword = sourceSpeedDefaultKeyword
	}

	allowed := descriptorKeySet(s.AllSources)
	sites := app.NormalizeSiteKeys(req.Sites)
	if len(sites) > 0 {
		sites = filterAllowedSites(sites, allowed)
	}
	if len(sites) == 0 {
		sites = descriptorKeys(s.AllSources)
	}
	if len(sites) == 0 {
		return sourceSpeedResponse{Keyword: keyword, Results: []sourceSpeedResult{}}
	}

	timeout := time.Duration(req.PerSiteTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = sourceSpeedDefaultTimeout
	}
	if timeout > sourceSpeedMaxTimeout {
		timeout = sourceSpeedMaxTimeout
	}

	parallelism := sourceSpeedMaxParallelism
	if parallelism > len(sites) {
		parallelism = len(sites)
	}

	results := make([]sourceSpeedResult, len(sites))
	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	for idx, siteKey := range sites {
		idx, siteKey := idx, siteKey
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.measureSiteSpeed(parent, siteKey, keyword, timeout)
		}()
	}
	wg.Wait()
	return sourceSpeedResponse{Keyword: keyword, Results: results}
}

func (s *Service) measureSiteSpeed(parent context.Context, siteKey, keyword string, timeout time.Duration) sourceSpeedResult {
	out := sourceSpeedResult{Site: siteKey}
	if s.Runtime == nil || s.Runtime.Registry == nil {
		out.Error = "runtime is not initialised"
		return out
	}
	resolved := s.Config.ResolveSiteConfig(siteKey)
	client, err := s.Runtime.Registry.Build(siteKey, resolved)
	if err != nil {
		out.Error = err.Error()
		return out
	}

	probe := runSpeedProbe(parent, client, keyword, timeout)
	out.ElapsedMs = probe.Elapsed.Milliseconds()
	out.Samples = probe.Samples
	if probe.Err != nil {
		out.Error = probe.Err.Error()
		out.TimedOut = probe.TimedOut
		return out
	}
	out.OK = true
	out.Count = probe.Count
	return out
}
