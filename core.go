package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const maxWorkers = 5

var musicExts = map[string]bool{
	".mp3": true, ".flac": true, ".wav": true, ".m4a": true, ".aac": true,
	".ogg": true, ".opus": true, ".wma": true, ".ape": true,
}

var qqSearchURL = "https://u.y.qq.com/cgi-bin/musicu.fcg"
var qqLyricURL = "https://c.y.qq.com/lyric/fcgi-bin/fcg_query_lyric_new.fcg"
var neteaseSearchURL = "https://music.163.com/api/cloudsearch/pc"
var neteaseLyricURL = "https://music.163.com/api/song/lyric"

var qqHeaders = map[string]string{
	"Referer":    "https://y.qq.com",
	"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/106.0.0.0 Safari/537.36",
	"Cookie":     "uin=",
}

// 预编译正则，避免每次调用 normalizeName 等函数时重复编译。
var (
	bracketRe      = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)|（[^）]*）`)
	noiseWordRe    = regexp.MustCompile(`(?i)\b(flac|mp3|wav|m4a|aac|ogg|opus|wma|ape|hq|sq|hires|lyrics?)\b`)
	separatorRe    = regexp.MustCompile(`[-_.,，。·•|/\\]+`)
	spaceRe        = regexp.MustCompile(`\s+`)
	dashSplitRe    = regexp.MustCompile(`\s+-\s+|\s+–\s+|\s+—\s+`)
	trackNumberRe  = regexp.MustCompile(`^(?:0\d|\d{2,3}[\.、])[\s\.\-_]*`)
	artistSplitRe  = regexp.MustCompile(`\s*/\s*|\s*,\s*|\s*&\s*`)
	lrcTimestampRe = regexp.MustCompile(`\[\d{1,2}:\d{2}(?:[.:]\d{1,3})?\]`)
)

type Song struct {
	Provider string // QQ音乐 / 网易云
	SongMID  string // QQ 为 songmid，网易云为歌曲 ID
	Title    string
	Artist   string
	AlbumMID string
	Album    string
	CoverURL string // 网易云搜索结果直接带封面地址
}

type Download struct {
	Music  string
	Target string
	Source string
	Lyrics string
	SongID string
	Status string // 已存在 / 待下载 / 未找到 / 失败 / 重复跳过 / 已取消
	Err    string // Status 为失败、未找到等时的原因说明
}

type CoverDownload struct {
	Music    string
	Target   string
	Source   string
	CoverURL string
	Status   string
	Err      string
}

type LocalMatch struct {
	Music  string
	Lyric  string
	Target string
	Score  float64
	Status string // 已存在 / 待处理 / 未匹配 / 重复跳过
	Err    string
}

type qqSearchResult struct {
	Req1 struct {
		Code int `json:"code"`
		Data struct {
			Meta struct {
				Sum int `json:"sum"`
			} `json:"meta"`
			Body struct {
				Song struct {
					List []struct {
						MID    string `json:"mid"`
						Title  string `json:"title"`
						Singer []struct {
							Name string `json:"name"`
						} `json:"singer"`
						Album struct {
							MID   string `json:"mid"`
							Title string `json:"title"`
						} `json:"album"`
					} `json:"list"`
				} `json:"song"`
			} `json:"body"`
		} `json:"data"`
	} `json:"req_1"`
}

func normalizeName(name string) string {
	base := filepath.Base(name)
	// 只去掉已知的音乐/歌词扩展名，避免把 "S.H.E" 这类名字截断。
	if ext := filepath.Ext(base); musicExts[strings.ToLower(ext)] || strings.EqualFold(ext, ".lrc") {
		base = strings.TrimSuffix(base, ext)
	}
	text := strings.ToLower(base)
	text = bracketRe.ReplaceAllString(text, " ")
	text = noiseWordRe.ReplaceAllString(text, " ")
	text = separatorRe.ReplaceAllString(text, " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(text, " "))
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// parseTrackName 从文件名解析歌名和歌手，默认格式为 "歌手 - 歌名"。
func parseTrackName(path string) (title string, artist string) {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	stem = bracketRe.ReplaceAllString(stem, " ")
	stem = strings.TrimSpace(spaceRe.ReplaceAllString(stem, " "))
	stem = trackNumberRe.ReplaceAllString(stem, "")
	parts := dashSplitRe.Split(stem, 2)
	if len(parts) == 2 {
		return strings.TrimSpace(parts[1]), strings.TrimSpace(parts[0])
	}
	// 无空格连字符只在两侧都含汉字时才拆（如 "周杰伦-青花瓷"），
	// 避免把 "Spider-Man" 这类英文标题误拆。
	if idx := strings.Index(stem, "-"); idx > 0 {
		left, right := strings.TrimSpace(stem[:idx]), strings.TrimSpace(stem[idx+1:])
		if containsHan(left) && containsHan(right) {
			return right, left
		}
	}
	return stem, ""
}

func hasLRCTimestamps(text string) bool {
	return lrcTimestampRe.MatchString(text)
}

func listFiles(folder string, recursive bool) ([]string, error) {
	var files []string
	if recursive {
		err := filepath.WalkDir(folder, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if path == folder {
					return err
				}
				// 子目录无权限等情况跳过，不中断整体扫描。
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				files = append(files, path)
			}
			return nil
		})
		sort.Strings(files)
		return files, err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			files = append(files, filepath.Join(folder, entry.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

func musicFilesIn(folder string, recursive bool) ([]string, error) {
	files, err := listFiles(folder, recursive)
	if err != nil {
		return nil, err
	}
	var music []string
	for _, f := range files {
		if musicExts[strings.ToLower(filepath.Ext(f))] {
			music = append(music, f)
		}
	}
	return music, nil
}

// runParallel 以 maxWorkers 并发执行 fn(0..n-1)，ctx 取消后不再启动新任务。
func runParallel(ctx context.Context, n int, fn func(idx int)) {
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			fn(idx)
		}(i)
	}
	wg.Wait()
}

// writeFileAtomic 先写同目录临时文件再改名，避免中断留下损坏的目标文件。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // 改名成功后此路径已不存在，Remove 无副作用
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func setQQHeaders(req *http.Request) {
	for k, v := range qqHeaders {
		req.Header.Set(k, v)
	}
}

// qqMusicGet 带重试的 GET。只对网络错误、429 和 5xx 重试，
// 其余 4xx 直接返回错误；最终错误保留最后一次失败的原因。
func qqMusicGet(ctx context.Context, rawURL string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		text, retryable, err := qqMusicGetOnce(ctx, rawURL)
		if err == nil {
			return text, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			break
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		}
	}
	return "", fmt.Errorf("请求失败（已重试）: %w", lastErr)
}

func qqMusicGetOnce(ctx context.Context, rawURL string) (text string, retryable bool, err error) {
	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", false, err
	}
	setQQHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return "", retry, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", true, err
	}
	return strings.TrimPrefix(string(body), "\ufeff"), false, nil
}

// httpDownloadFile 下载封面并校验确为 JPEG 后原子写入目标路径。
func httpDownloadFile(ctx context.Context, rawURL, destPath string) error {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "local-lrc-downloader/1.0 (personal music library tool)")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return err
	}
	if len(body) < 100 {
		return fmt.Errorf("响应过小: %d 字节", len(body))
	}
	if !isJPEG(body) {
		return fmt.Errorf("响应不是 JPEG 图片（Content-Type: %s）", resp.Header.Get("Content-Type"))
	}
	return writeFileAtomic(destPath, body)
}

func isJPEG(data []byte) bool {
	return len(data) >= 3 && bytes.Equal(data[:3], []byte{0xFF, 0xD8, 0xFF})
}

func sameArtist(found string, expected string) bool {
	if expected == "" {
		return true
	}
	foundParts := artistSplitRe.Split(found, -1)
	expectedParts := artistSplitRe.Split(expected, -1)
	for _, ep := range expectedParts {
		expectedName := normalizeName(ep)
		for _, fp := range foundParts {
			if normalizeName(fp) == expectedName {
				return true
			}
		}
	}
	return normalizeName(found) == normalizeName(expected)
}

// buildQQSearchURL 构造搜索 URL，data 参数经 url.Values 编码，
// 歌名/歌手含 &、#、+ 等字符时不会截断参数。
func buildQQSearchURL(query string) (string, error) {
	payload := map[string]interface{}{
		"comm": map[string]interface{}{
			"ct":          23,
			"cv":          0,
			"g_tk":        5381,
			"uin":         123456,
			"format":      "json",
			"inCharset":   "utf-8",
			"outCharset":  "utf-8",
			"notice":      0,
			"platform":    "h5",
			"needNewCode": 1,
		},
		"req_1": map[string]interface{}{
			"method": "DoSearchForQQMusicDesktop",
			"module": "music.search.SearchCgiService",
			"param": map[string]interface{}{
				"num_per_page": 20,
				"page_num":     1,
				"query":        query,
				"search_type":  0,
			},
		},
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false) // 避免把歌名里的 & 转义成 \u0026
	if err := encoder.Encode(payload); err != nil {
		return "", err
	}
	jsonData := bytes.TrimSpace(buf.Bytes())
	values := url.Values{}
	values.Set("data", string(jsonData))
	return qqSearchURL + "?" + values.Encode(), nil
}

func qqMusicSearch(ctx context.Context, query, filter string, requireAlbumMID bool) (*Song, error) {
	searchURL, err := buildQQSearchURL(query)
	if err != nil {
		return nil, err
	}
	text, err := qqMusicGet(ctx, searchURL)
	if err != nil {
		return nil, err
	}
	var result qqSearchResult
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, fmt.Errorf("解析搜索结果失败: %w", err)
	}
	if result.Req1.Code != 0 {
		return nil, fmt.Errorf("QQ音乐API返回错误码: %d", result.Req1.Code)
	}
	for _, item := range result.Req1.Data.Body.Song.List {
		if normalizeName(item.Title) != normalizeName(query) {
			continue
		}
		artistName := ""
		for i, s := range item.Singer {
			if i > 0 {
				artistName += ", "
			}
			artistName += s.Name
		}
		if filter != "" && !sameArtist(artistName, filter) {
			continue
		}
		if requireAlbumMID && item.Album.MID == "" {
			continue
		}
		return &Song{
			Provider: "QQ音乐",
			SongMID:  item.MID,
			Title:    item.Title,
			Artist:   artistName,
			AlbumMID: item.Album.MID,
			Album:    item.Album.Title,
		}, nil
	}
	return nil, nil
}

// qqSearchBoth 依次尝试：歌名+歌手、交换歌名歌手、仅歌名。
// 全部尝试都因网络等原因失败时返回错误，与「确实没找到」区分。
func qqSearchBoth(ctx context.Context, title, artist string, requireAlbumMID bool) (*Song, error) {
	attempts := [][2]string{{title, artist}}
	if artist != "" {
		attempts = append(attempts, [2]string{artist, title}, [2]string{title, ""})
	}
	var lastErr error
	searched := false
	for _, a := range attempts {
		song, err := qqMusicSearch(ctx, a[0], a[1], requireAlbumMID)
		if err != nil {
			lastErr = err
			continue
		}
		searched = true
		if song != nil {
			return song, nil
		}
	}
	if !searched && lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

type neteaseSearchResult struct {
	Code   int `json:"code"`
	Result struct {
		Songs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
			Al struct {
				Name   string `json:"name"`
				PicURL string `json:"picUrl"`
			} `json:"al"`
		} `json:"songs"`
	} `json:"result"`
}

var neteaseHeaders = map[string]string{
	"Referer":    "https://music.163.com",
	"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
}

// neteaseRequest 带重试的请求，只对网络错误、429、5xx 重试。
func neteaseRequest(ctx context.Context, method, rawURL string, form url.Values) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		client := &http.Client{Timeout: 20 * time.Second}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
		if err != nil {
			return "", err
		}
		for k, v := range neteaseHeaders {
			req.Header.Set(k, v)
		}
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			data, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && readErr == nil {
				return string(data), nil
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				break
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		}
	}
	return "", fmt.Errorf("网易云请求失败（已重试）: %w", lastErr)
}

func neteaseSearch(ctx context.Context, query, filter string, requireAlbum bool) (*Song, error) {
	form := url.Values{}
	form.Set("s", query)
	form.Set("type", "1")
	form.Set("offset", "0")
	form.Set("limit", "20")
	form.Set("total", "true")
	text, err := neteaseRequest(ctx, http.MethodPost, neteaseSearchURL, form)
	if err != nil {
		return nil, err
	}
	var result neteaseSearchResult
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, fmt.Errorf("解析网易云搜索结果失败: %w", err)
	}
	if result.Code != 200 {
		return nil, fmt.Errorf("网易云API返回错误码: %d", result.Code)
	}
	for _, item := range result.Result.Songs {
		if normalizeName(item.Name) != normalizeName(query) {
			continue
		}
		var names []string
		for _, a := range item.Ar {
			names = append(names, a.Name)
		}
		artistName := strings.Join(names, ", ")
		if filter != "" && !sameArtist(artistName, filter) {
			continue
		}
		if requireAlbum && item.Al.PicURL == "" {
			continue
		}
		return &Song{
			Provider: "网易云",
			SongMID:  strconv.FormatInt(item.ID, 10),
			Title:    item.Name,
			Artist:   artistName,
			Album:    item.Al.Name,
			CoverURL: item.Al.PicURL,
		}, nil
	}
	return nil, nil
}

func neteaseSearchBoth(ctx context.Context, title, artist string, requireAlbum bool) (*Song, error) {
	attempts := [][2]string{{title, artist}}
	if artist != "" {
		attempts = append(attempts, [2]string{artist, title}, [2]string{title, ""})
	}
	var lastErr error
	searched := false
	for _, a := range attempts {
		song, err := neteaseSearch(ctx, a[0], a[1], requireAlbum)
		if err != nil {
			lastErr = err
			continue
		}
		searched = true
		if song != nil {
			return song, nil
		}
	}
	if !searched && lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func neteaseGetLyrics(ctx context.Context, songID string) (string, error) {
	values := url.Values{}
	values.Set("id", songID)
	values.Set("lv", "-1")
	values.Set("kv", "-1")
	values.Set("tv", "-1")
	text, err := neteaseRequest(ctx, http.MethodGet, neteaseLyricURL+"?"+values.Encode(), nil)
	if err != nil {
		return "", err
	}
	var res struct {
		Code int `json:"code"`
		Lrc  struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
	}
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return "", fmt.Errorf("解析网易云歌词响应失败: %w", err)
	}
	if res.Code != 200 {
		return "", fmt.Errorf("网易云歌词API返回错误码: %d", res.Code)
	}
	return html.UnescapeString(res.Lrc.Lyric), nil
}

// searchMusicBoth 先查 QQ 音乐，找不到或出错时再查网易云作为备用源。
func searchMusicBoth(ctx context.Context, title, artist string, requireAlbum bool) (*Song, error) {
	song, qqErr := qqSearchBoth(ctx, title, artist, requireAlbum)
	if song != nil {
		return song, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	song, neErr := neteaseSearchBoth(ctx, title, artist, requireAlbum)
	if song != nil {
		return song, nil
	}
	if qqErr != nil && neErr != nil {
		return nil, fmt.Errorf("QQ音乐: %v；网易云: %v", qqErr, neErr)
	}
	if qqErr != nil {
		return nil, qqErr
	}
	if neErr != nil {
		return nil, neErr
	}
	return nil, nil
}

func qqMusicGetLyrics(ctx context.Context, songmid string) (string, error) {
	values := url.Values{}
	values.Set("songmid", songmid)
	values.Set("pcachetime", strconv.FormatInt(time.Now().UnixMilli(), 10))
	values.Set("g_tk", "5381")
	values.Set("loginUin", "0")
	values.Set("hostUin", "0")
	values.Set("inCharset", "utf8")
	values.Set("outCharset", "utf-8")
	values.Set("notice", "0")
	values.Set("platform", "yqq")
	values.Set("needNewCode", "0")
	text, err := qqMusicGet(ctx, qqLyricURL+"?"+values.Encode())
	if err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"callback(", "MusicJsonCallback(", "jsonCallback("} {
		text = strings.TrimPrefix(text, prefix)
	}
	text = strings.TrimSuffix(text, ")")
	var res struct {
		Lyric string `json:"lyric"`
	}
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return "", fmt.Errorf("解析歌词响应失败: %w", err)
	}
	if res.Lyric == "" {
		return "", nil
	}
	decoded, err := base64.StdEncoding.DecodeString(res.Lyric)
	if err != nil {
		return "", fmt.Errorf("歌词 Base64 解码失败: %w", err)
	}
	return html.UnescapeString(string(decoded)), nil
}

func qqMusicCoverURL(albummid string) string {
	if albummid == "" {
		return ""
	}
	return fmt.Sprintf("https://y.gtimg.cn/music/photo_new/T002R800x800M000%s.jpg", url.PathEscape(albummid))
}

// dedupeTargets 标记指向同一目标文件的重复项（如同名 .flac 与 .mp3），
// 返回需要实际处理的下标集合。
func dedupeTargets(targets []string) map[int]string {
	seen := map[string]int{}
	dup := map[int]string{}
	for i, target := range targets {
		if first, ok := seen[target]; ok {
			dup[i] = fmt.Sprintf("与第 %d 首指向同一目标文件 %s", first+1, filepath.Base(target))
		} else {
			seen[target] = i
		}
	}
	return dup
}

func BuildDownloads(ctx context.Context, folder string, recursive bool, overwrite bool, logFn func(string)) ([]Download, error) {
	musicFiles, err := musicFilesIn(folder, recursive)
	if err != nil {
		return nil, err
	}
	results := make([]Download, len(musicFiles))
	targets := make([]string, len(musicFiles))
	for i, music := range musicFiles {
		targets[i] = strings.TrimSuffix(music, filepath.Ext(music)) + ".lrc"
	}
	dup := dedupeTargets(targets)
	runParallel(ctx, len(musicFiles), func(idx int) {
		if reason, isDup := dup[idx]; isDup {
			results[idx] = Download{Music: musicFiles[idx], Target: targets[idx], Status: "重复跳过", Err: reason}
			return
		}
		results[idx] = searchLyricsForFile(ctx, musicFiles[idx], overwrite, logFn)
	})
	for i := range results {
		if results[i].Status == "" {
			results[i] = Download{Music: musicFiles[i], Target: targets[i], Status: "已取消", Err: "任务已取消"}
		}
	}
	return results, nil
}

func searchLyricsForFile(ctx context.Context, music string, overwrite bool, logFn func(string)) Download {
	target := strings.TrimSuffix(music, filepath.Ext(music)) + ".lrc"
	if _, err := os.Stat(target); err == nil && !overwrite {
		return Download{Music: music, Target: target, Status: "已存在"}
	}
	title, artist := parseTrackName(music)
	if logFn != nil {
		logFn(fmt.Sprintf("搜索中：%s - %s", artist, title))
	}
	song, err := searchMusicBoth(ctx, title, artist, false)
	if err != nil {
		return Download{Music: music, Target: target, Status: "失败", Err: "搜索失败: " + err.Error()}
	}
	if song == nil {
		return Download{Music: music, Target: target, Status: "未找到", Err: "QQ音乐与网易云均未匹配到同名歌曲"}
	}
	var lrcText string
	if song.Provider == "网易云" {
		lrcText, err = neteaseGetLyrics(ctx, song.SongMID)
	} else {
		lrcText, err = qqMusicGetLyrics(ctx, song.SongMID)
	}
	if err != nil {
		return Download{Music: music, Target: target, Status: "失败", Err: "获取歌词失败: " + err.Error()}
	}
	if !hasLRCTimestamps(lrcText) {
		return Download{Music: music, Target: target, Status: "未找到", Err: song.Provider + "无带时间轴的同步歌词"}
	}
	return Download{
		Music:  music,
		Target: target,
		Source: fmt.Sprintf("%s - %s - %s", song.Provider, song.Artist, song.Title),
		Lyrics: lrcText,
		SongID: song.SongMID,
		Status: "待下载",
	}
}

// aggregateErrors 把多个并发任务的错误汇总为一个返回。
type errorCollector struct {
	mu       sync.Mutex
	firstErr error
	count    int
}

func (c *errorCollector) add(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count++
	if c.firstErr == nil {
		c.firstErr = err
	}
}

func (c *errorCollector) err() error {
	if c.count == 0 {
		return nil
	}
	if c.count == 1 {
		return c.firstErr
	}
	return fmt.Errorf("%d 个文件处理失败，首个错误: %w", c.count, c.firstErr)
}

func ApplyDownloads(ctx context.Context, downloads []Download, overwrite bool, logFn func(string)) error {
	var collector errorCollector
	runParallel(ctx, len(downloads), func(idx int) {
		item := downloads[idx]
		if item.Status != "待下载" {
			return
		}
		if err := ctx.Err(); err != nil {
			collector.add(err)
			return
		}
		if _, err := os.Stat(item.Target); err == nil && !overwrite {
			downloads[idx].Status = "已存在"
			if logFn != nil {
				logFn(fmt.Sprintf("跳过：%s 已存在", filepath.Base(item.Target)))
			}
			return
		}
		if err := writeFileAtomic(item.Target, []byte(strings.TrimSpace(item.Lyrics)+"\n")); err != nil {
			downloads[idx].Status = "失败"
			downloads[idx].Err = err.Error()
			collector.add(fmt.Errorf("写入 %s 失败: %w", filepath.Base(item.Target), err))
			return
		}
		downloads[idx].Status = "已下载"
		if logFn != nil {
			logFn(fmt.Sprintf("已下载：%s", filepath.Base(item.Target)))
		}
	})
	return collector.err()
}

func BuildCoverDownloads(ctx context.Context, folder string, recursive bool, overwrite bool, logFn func(string)) ([]CoverDownload, error) {
	musicFiles, err := musicFilesIn(folder, recursive)
	if err != nil {
		return nil, err
	}
	results := make([]CoverDownload, len(musicFiles))
	targets := make([]string, len(musicFiles))
	for i, music := range musicFiles {
		targets[i] = strings.TrimSuffix(music, filepath.Ext(music)) + ".jpg"
	}
	dup := dedupeTargets(targets)
	runParallel(ctx, len(musicFiles), func(idx int) {
		if reason, isDup := dup[idx]; isDup {
			results[idx] = CoverDownload{Music: musicFiles[idx], Target: targets[idx], Status: "重复跳过", Err: reason}
			return
		}
		results[idx] = searchCoverForFile(ctx, musicFiles[idx], overwrite, logFn)
	})
	for i := range results {
		if results[i].Status == "" {
			results[i] = CoverDownload{Music: musicFiles[i], Target: targets[i], Status: "已取消", Err: "任务已取消"}
		}
	}
	return results, nil
}

func searchCoverForFile(ctx context.Context, music string, overwrite bool, logFn func(string)) CoverDownload {
	target := strings.TrimSuffix(music, filepath.Ext(music)) + ".jpg"
	if _, err := os.Stat(target); err == nil && !overwrite {
		return CoverDownload{Music: music, Target: target, Status: "已存在"}
	}
	title, artist := parseTrackName(music)
	if logFn != nil {
		logFn(fmt.Sprintf("搜索封面：%s - %s", artist, title))
	}
	song, err := searchMusicBoth(ctx, title, artist, true)
	if err != nil {
		return CoverDownload{Music: music, Target: target, Status: "失败", Err: "搜索失败: " + err.Error()}
	}
	if song == nil {
		return CoverDownload{Music: music, Target: target, Status: "未找到", Err: "QQ音乐与网易云均未匹配到带专辑封面的歌曲"}
	}
	coverURL := qqMusicCoverURL(song.AlbumMID)
	if song.Provider == "网易云" {
		coverURL = strings.Replace(song.CoverURL, "http://", "https://", 1)
		if coverURL != "" && !strings.Contains(coverURL, "?") {
			coverURL += "?param=800y800"
		}
	}
	if coverURL == "" {
		return CoverDownload{Music: music, Target: target, Status: "未找到", Err: "匹配歌曲无专辑封面"}
	}
	return CoverDownload{
		Music:    music,
		Target:   target,
		Source:   fmt.Sprintf("%s - %s - %s", song.Provider, song.Artist, song.Title),
		CoverURL: coverURL,
		Status:   "待下载",
	}
}

func ApplyCoverDownloads(ctx context.Context, downloads []CoverDownload, overwrite bool, logFn func(string)) error {
	var collector errorCollector
	runParallel(ctx, len(downloads), func(idx int) {
		item := downloads[idx]
		if item.Status != "待下载" {
			return
		}
		if _, err := os.Stat(item.Target); err == nil && !overwrite {
			downloads[idx].Status = "已存在"
			if logFn != nil {
				logFn(fmt.Sprintf("跳过：%s 已存在", filepath.Base(item.Target)))
			}
			return
		}
		if err := httpDownloadFile(ctx, item.CoverURL, item.Target); err != nil {
			downloads[idx].Status = "失败"
			downloads[idx].Err = err.Error()
			if logFn != nil {
				logFn(fmt.Sprintf("失败：%s (%v)", filepath.Base(item.Target), err))
			}
			collector.add(fmt.Errorf("下载封面 %s 失败: %w", filepath.Base(item.Target), err))
			return
		}
		downloads[idx].Status = "已下载"
		if logFn != nil {
			logFn(fmt.Sprintf("已下载：%s", filepath.Base(item.Target)))
		}
	})
	return collector.err()
}

// similarity 基于最长公共子序列的 Dice 系数，范围 0~1。
func similarity(a string, b string) float64 {
	aRunes, bRunes := []rune(a), []rune(b)
	if len(aRunes) == 0 || len(bRunes) == 0 {
		return 0
	}
	prev := make([]int, len(bRunes)+1)
	cur := make([]int, len(bRunes)+1)
	for i := 1; i <= len(aRunes); i++ {
		cur[0] = 0
		for j := 1; j <= len(bRunes); j++ {
			if aRunes[i-1] == bRunes[j-1] {
				cur[j] = prev[j-1] + 1
			} else if prev[j] > cur[j-1] {
				cur[j] = prev[j]
			} else {
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	return float64(2*prev[len(bRunes)]) / float64(len(aRunes)+len(bRunes))
}

func BuildLocalMatches(folder string, recursive bool, threshold float64, overwrite bool) ([]LocalMatch, error) {
	files, err := listFiles(folder, recursive)
	if err != nil {
		return nil, err
	}
	var musicFiles, lyricFiles []string
	for _, file := range files {
		ext := strings.ToLower(filepath.Ext(file))
		if musicExts[ext] {
			musicFiles = append(musicFiles, file)
		} else if ext == ".lrc" {
			lyricFiles = append(lyricFiles, file)
		}
	}

	results := make([]LocalMatch, len(musicFiles))
	targets := make([]string, len(musicFiles))
	for i, music := range musicFiles {
		targets[i] = strings.TrimSuffix(music, filepath.Ext(music)) + ".lrc"
	}
	dup := dedupeTargets(targets)

	usedLyric := map[string]bool{}
	type candidate struct {
		musicIdx int
		lyric    string
		score    float64
	}
	var candidates []candidate
	bestScore := make([]float64, len(musicFiles))
	eligible := make([]bool, len(musicFiles))

	for i, music := range musicFiles {
		target := targets[i]
		if reason, isDup := dup[i]; isDup {
			results[i] = LocalMatch{Music: music, Target: target, Status: "重复跳过", Err: reason}
			continue
		}
		if _, err := os.Stat(target); err == nil && !overwrite {
			results[i] = LocalMatch{Music: music, Lyric: target, Target: target, Score: 1, Status: "已存在"}
			usedLyric[target] = true
			continue
		}
		eligible[i] = true
		for _, lyric := range lyricFiles {
			// 只在同一目录内匹配，避免把别的专辑文件夹里的歌词移走；
			// 目标文件自身不作为候选。
			if lyric == target || filepath.Dir(lyric) != filepath.Dir(music) {
				continue
			}
			score := similarity(normalizeName(music), normalizeName(lyric))
			if score > bestScore[i] {
				bestScore[i] = score
			}
			if score >= threshold {
				candidates = append(candidates, candidate{musicIdx: i, lyric: lyric, score: score})
			}
		}
	}

	// 全局按相似度从高到低分配，避免靠前的歌曲抢走更适合后面歌曲的歌词。
	sort.Slice(candidates, func(a, b int) bool { return candidates[a].score > candidates[b].score })
	assigned := map[int]bool{}
	for _, c := range candidates {
		if assigned[c.musicIdx] || usedLyric[c.lyric] {
			continue
		}
		assigned[c.musicIdx] = true
		usedLyric[c.lyric] = true
		music := musicFiles[c.musicIdx]
		results[c.musicIdx] = LocalMatch{
			Music: music, Lyric: c.lyric, Target: targets[c.musicIdx],
			Score: c.score, Status: "待处理",
		}
	}
	for i, music := range musicFiles {
		if !eligible[i] || assigned[i] {
			continue
		}
		if _, err := os.Stat(targets[i]); err == nil {
			// overwrite 模式下没有更好的候选，保留已有歌词。
			results[i] = LocalMatch{Music: music, Lyric: targets[i], Target: targets[i], Score: 1, Status: "已存在"}
		} else {
			results[i] = LocalMatch{Music: music, Target: targets[i], Score: bestScore[i], Status: "未匹配"}
		}
	}
	return results, nil
}

func ApplyLocalMatches(matches []LocalMatch, overwrite bool, logFn func(string)) error {
	var collector errorCollector
	for i, item := range matches {
		if item.Status != "待处理" {
			continue
		}
		if _, err := os.Stat(item.Target); err == nil && !overwrite {
			matches[i].Status = "已存在"
			if logFn != nil {
				logFn(fmt.Sprintf("跳过：%s 已存在", filepath.Base(item.Target)))
			}
			continue
		}
		if err := os.Rename(item.Lyric, item.Target); err != nil {
			matches[i].Status = "失败"
			matches[i].Err = err.Error()
			collector.add(fmt.Errorf("重命名 %s 失败: %w", filepath.Base(item.Lyric), err))
			continue
		}
		matches[i].Status = "已处理"
		if logFn != nil {
			logFn(fmt.Sprintf("已重命名：%s -> %s", filepath.Base(item.Lyric), filepath.Base(item.Target)))
		}
	}
	return collector.err()
}
