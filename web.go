package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var webIndexHTML []byte

// Web 界面：程序在本机启动 HTTP 服务（仅监听 127.0.0.1，带随机 token），
// 界面页面嵌入二进制，用户只需浏览器，不需要 Go 环境。

type webResult struct {
	Status string  `json:"status"`
	Music  string  `json:"music"`
	Source string  `json:"source"`
	Err    string  `json:"err,omitempty"`
	Score  float64 `json:"score,omitempty"`
}

type webJob struct {
	ID      string
	Mode    string // lyrics / cover / local
	Status  string // previewing / previewed / applying / done / error / cancelled
	Logs    []string
	Results []webResult
	Count   int // 可执行项数量
	Err     string

	downloads []Download
	covers    []CoverDownload
	matches   []LocalMatch
	overwrite bool
	cancel    context.CancelFunc
}

type webServer struct {
	token    string
	mu       sync.Mutex
	job      *webJob
	shutdown chan struct{}
	once     sync.Once
}

func newWebServer() *webServer {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return &webServer{
		token:    hex.EncodeToString(buf),
		shutdown: make(chan struct{}),
	}
}

func (s *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/default", s.handleDefault)
	mux.HandleFunc("/api/browse", s.handleBrowse)
	mux.HandleFunc("/api/preview", s.handlePreview)
	mux.HandleFunc("/api/apply", s.handleApply)
	mux.HandleFunc("/api/cancel", s.handleCancel)
	mux.HandleFunc("/api/job", s.handleJob)
	mux.HandleFunc("/api/shutdown", s.handleShutdown)
	return s.guard(mux)
}

// guard 只允许本机 Host 且携带正确 token，防止其它网页跨站调用本地服务。
func (s *webServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "localhost:") && !strings.HasPrefix(host, "[::1]:") {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		token := r.Header.Get("X-Token")
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		if token != s.token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func (s *webServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(webIndexHTML)
}

func (s *webServer) handleDefault(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	writeJSON(w, map[string]string{"home": home, "cwd": cwd})
}

type browseEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// handleBrowse 列出某目录下的子文件夹，供页面里的目录选择器使用。
// 路径由服务端记录，浏览器不需要（也无法）提供本地真实路径。
func (s *webServer) handleBrowse(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		path, _ = os.UserHomeDir()
	}
	// Windows 根目录之上显示盘符列表。
	if runtime.GOOS == "windows" && (path == "/" || path == "\\") {
		var drives []browseEntry
		for c := 'A'; c <= 'Z'; c++ {
			root := string(c) + ":\\"
			if _, err := os.Stat(root); err == nil {
				drives = append(drives, browseEntry{Name: root, Path: root})
			}
		}
		writeJSON(w, map[string]interface{}{"path": "", "parent": "", "dirs": drives})
		return
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var dirs []browseEntry
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, browseEntry{Name: e.Name(), Path: filepath.Join(abs, e.Name())})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	parent := filepath.Dir(abs)
	if parent == abs {
		parent = ""
		if runtime.GOOS == "windows" {
			parent = "/"
		}
	}
	if dirs == nil {
		dirs = []browseEntry{}
	}
	writeJSON(w, map[string]interface{}{"path": abs, "parent": parent, "dirs": dirs})
}

type previewRequest struct {
	Mode      string  `json:"mode"`
	Folder    string  `json:"folder"`
	Recursive bool    `json:"recursive"`
	Overwrite bool    `json:"overwrite"`
	Threshold float64 `json:"threshold"`
}

func (s *webServer) logTo(job *webJob) func(string) {
	return func(msg string) {
		s.mu.Lock()
		job.Logs = append(job.Logs, msg)
		s.mu.Unlock()
	}
}

func (s *webServer) handlePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req previewRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Mode != "lyrics" && req.Mode != "cover" && req.Mode != "local" {
		http.Error(w, "未知模式: "+req.Mode, http.StatusBadRequest)
		return
	}
	if req.Threshold < 0 || req.Threshold > 1 {
		http.Error(w, "阈值必须在 0~1 之间", http.StatusBadRequest)
		return
	}
	absFolder, err := filepath.Abs(req.Folder)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if info, err := os.Stat(absFolder); err != nil || !info.IsDir() {
		http.Error(w, "文件夹不存在: "+absFolder, http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	if s.job != nil && (s.job.Status == "previewing" || s.job.Status == "applying") {
		s.mu.Unlock()
		http.Error(w, "已有任务运行中", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &webJob{
		ID:        fmt.Sprintf("%d", time.Now().UnixNano()),
		Mode:      req.Mode,
		Status:    "previewing",
		overwrite: req.Overwrite,
		cancel:    cancel,
	}
	s.job = job
	s.mu.Unlock()

	go s.runPreview(ctx, job, absFolder, req)
	writeJSON(w, map[string]string{"jobId": job.ID})
}

// jobResults 从任务保存的明细重建前端结果列表，执行后状态随之刷新。
func jobResults(job *webJob) []webResult {
	var results []webResult
	switch job.Mode {
	case "lyrics":
		for _, d := range job.downloads {
			results = append(results, webResult{Status: d.Status, Music: filepath.Base(d.Music), Source: d.Source, Err: d.Err})
		}
	case "cover":
		for _, d := range job.covers {
			results = append(results, webResult{Status: d.Status, Music: filepath.Base(d.Music), Source: d.Source, Err: d.Err})
		}
	case "local":
		for _, m := range job.matches {
			source := ""
			if m.Lyric != "" {
				source = filepath.Base(m.Lyric)
			}
			results = append(results, webResult{Status: m.Status, Music: filepath.Base(m.Music), Source: source, Err: m.Err, Score: m.Score})
		}
	}
	return results
}

func (s *webServer) runPreview(ctx context.Context, job *webJob, folder string, req previewRequest) {
	logFn := s.logTo(job)
	var results []webResult
	var err error
	switch req.Mode {
	case "lyrics":
		var downloads []Download
		downloads, err = BuildDownloads(ctx, folder, req.Recursive, req.Overwrite, logFn)
		job.downloads = downloads
		for _, d := range downloads {
			results = append(results, webResult{Status: d.Status, Music: filepath.Base(d.Music), Source: d.Source, Err: d.Err})
			if d.Status == "待下载" {
				job.Count++
			}
		}
	case "cover":
		var covers []CoverDownload
		covers, err = BuildCoverDownloads(ctx, folder, req.Recursive, req.Overwrite, logFn)
		job.covers = covers
		for _, d := range covers {
			results = append(results, webResult{Status: d.Status, Music: filepath.Base(d.Music), Source: d.Source, Err: d.Err})
			if d.Status == "待下载" {
				job.Count++
			}
		}
	case "local":
		var matches []LocalMatch
		matches, err = BuildLocalMatches(folder, req.Recursive, req.Threshold, req.Overwrite)
		job.matches = matches
		for _, m := range matches {
			source := ""
			if m.Lyric != "" {
				source = filepath.Base(m.Lyric)
			}
			results = append(results, webResult{Status: m.Status, Music: filepath.Base(m.Music), Source: source, Err: m.Err, Score: m.Score})
			if m.Status == "待处理" {
				job.Count++
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	job.Results = results
	switch {
	case ctx.Err() != nil:
		job.Status = "cancelled"
	case err != nil:
		job.Status = "error"
		job.Err = err.Error()
	default:
		job.Status = "previewed"
	}
}

func (s *webServer) handleApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	job := s.job
	if job == nil || job.Status != "previewed" {
		s.mu.Unlock()
		http.Error(w, "没有可执行的预览结果", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	job.Status = "applying"
	s.mu.Unlock()

	go func() {
		logFn := s.logTo(job)
		var err error
		switch job.Mode {
		case "lyrics":
			err = ApplyDownloads(ctx, job.downloads, job.overwrite, logFn)
		case "cover":
			err = ApplyCoverDownloads(ctx, job.covers, job.overwrite, logFn)
		case "local":
			err = ApplyLocalMatches(job.matches, job.overwrite, logFn)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		job.Results = jobResults(job)
		switch {
		case ctx.Err() != nil:
			job.Status = "cancelled"
		case err != nil:
			job.Status = "error"
			job.Err = err.Error()
		default:
			job.Status = "done"
			job.Logs = append(job.Logs, "处理完成！")
		}
	}()
	writeJSON(w, map[string]string{"jobId": job.ID})
}

func (s *webServer) handleCancel(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	job := s.job
	s.mu.Unlock()
	if job != nil && job.cancel != nil {
		job.cancel()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *webServer) handleJob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.job
	if job == nil || job.ID != r.URL.Query().Get("id") {
		http.Error(w, "任务不存在", http.StatusNotFound)
		return
	}
	logs := job.Logs
	if logs == nil {
		logs = []string{}
	}
	results := job.Results
	if results == nil {
		results = []webResult{}
	}
	writeJSON(w, map[string]interface{}{
		"status":  job.Status,
		"logs":    logs,
		"results": results,
		"count":   job.Count,
		"err":     job.Err,
	})
}

func (s *webServer) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": true})
	s.once.Do(func() { close(s.shutdown) })
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

// StartWebUI 启动 Web 界面服务。port 为 0 时随机选空闲端口。
func StartWebUI(port int, noOpen bool) {
	server := newWebServer()
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动 Web 界面失败:", err)
		os.Exit(1)
	}
	url := fmt.Sprintf("http://%s/?token=%s", listener.Addr().String(), server.token)
	fmt.Println("LRC 歌词同步助手 Web 界面已启动：")
	fmt.Println(url)
	fmt.Println("在浏览器中操作，完成后点页面上的「退出」或按 Ctrl+C 关闭。")
	if !noOpen {
		openBrowser(url)
	}
	httpServer := &http.Server{Handler: server.handler()}
	go func() {
		<-server.shutdown
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		httpServer.Shutdown(ctx)
	}()
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
