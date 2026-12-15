package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// reorderArgs 把 flag 挪到位置参数之前，使
// "match_lrc D:\Music --download --apply" 这类写法也能正确解析。
// Go 标准 flag 包在第一个非 flag 参数处停止解析，故需预处理。
func reorderArgs(args []string) []string {
	boolFlags := map[string]bool{
		"download": true, "cover": true, "apply": true,
		"recursive": true, "overwrite": true, "nogui": true, "web": true, "no-open": true,
		"h": true, "help": true,
	}
	valueFlags := map[string]bool{"threshold": true, "port": true}

	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			name := strings.TrimLeft(arg, "-")
			if eq := strings.Index(name, "="); eq >= 0 {
				flags = append(flags, arg)
				continue
			}
			if valueFlags[name] && i+1 < len(args) {
				flags = append(flags, arg, args[i+1])
				i++
				continue
			}
			if boolFlags[name] {
				flags = append(flags, arg)
				continue
			}
			// 未知 flag 交给 flag 包报错。
			flags = append(flags, arg)
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

func main() {
	download := flag.Bool("download", false, "从QQ音乐联网搜索并下载歌词")
	cover := flag.Bool("cover", false, "从QQ音乐联网搜索并下载专辑图片")
	apply := flag.Bool("apply", false, "执行修改；不加时只预览")
	recursive := flag.Bool("recursive", false, "包含子文件夹")
	overwrite := flag.Bool("overwrite", false, "允许覆盖已存在的同名文件")
	threshold := flag.Float64("threshold", 0.72, "本地匹配最低相似度，0~1，默认 0.72")
	noGui := flag.Bool("nogui", false, "强制使用命令行模式")
	web := flag.Bool("web", false, "启动 Web 界面（浏览器操作，三平台通用）")
	port := flag.Int("port", 0, "Web 界面端口，0 表示随机空闲端口")
	noOpen := flag.Bool("no-open", false, "Web 界面启动时不自动打开浏览器")

	rawArgs := os.Args[1:]
	os.Args = append([]string{os.Args[0]}, reorderArgs(rawArgs)...)
	flag.Parse()

	if *web {
		StartWebUI(*port, *noOpen)
		return
	}
	// 无任何参数时启动 Web 界面（三平台统一，自动打开浏览器）。
	if len(rawArgs) == 0 && !*noGui {
		StartWebUI(0, false)
		return
	}
	attachParentConsole() // Windows GUI 子系统 exe 从终端运行时恢复控制台输出
	os.Exit(runCLI(*download, *cover, *apply, *recursive, *overwrite, *threshold))
}

func runCLI(download, cover, apply, recursive, overwrite bool, threshold float64) int {
	if threshold < 0 || threshold > 1 {
		fmt.Fprintf(os.Stderr, "threshold 必须在 0~1 之间，当前为 %v\n", threshold)
		return 2
	}
	folder := "."
	if flag.NArg() > 0 {
		folder = flag.Arg(0)
	}
	absFolder, err := filepath.Abs(folder)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if info, err := os.Stat(absFolder); err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "文件夹不存在: %s\n", absFolder)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	exitCode := 0
	logFn := func(msg string) { fmt.Println(msg) }

	if download {
		downloads, err := BuildDownloads(ctx, absFolder, recursive, overwrite, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(downloads) == 0 {
			fmt.Println("没有找到音乐文件。")
		}
		for _, item := range downloads {
			printResult(item.Status, item.Music, item.Source, item.Err)
			if item.Status == "失败" || item.Status == "已取消" {
				exitCode = 1
			}
		}
		if !apply {
			fmt.Println("\n这是预览结果。确认无误后，加上 --apply 执行。")
			fmt.Println("例：match_lrc --download --apply")
		} else if err := ApplyDownloads(ctx, downloads, overwrite, logFn); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exitCode = 1
		}
		if !cover {
			return exitCode
		}
		fmt.Println()
	}

	if cover {
		coverDownloads, err := BuildCoverDownloads(ctx, absFolder, recursive, overwrite, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(coverDownloads) == 0 {
			fmt.Println("没有找到音乐文件。")
		}
		for _, item := range coverDownloads {
			printResult(item.Status, item.Music, item.Source, item.Err)
			if item.Status == "失败" || item.Status == "已取消" {
				exitCode = 1
			}
		}
		if !apply {
			fmt.Println("\n这是预览结果。确认无误后，加上 --apply 执行。")
			fmt.Println("例：match_lrc --cover --apply")
			return exitCode
		}
		if err := ApplyCoverDownloads(ctx, coverDownloads, overwrite, logFn); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exitCode = 1
		}
		return exitCode
	}

	matches, err := BuildLocalMatches(absFolder, recursive, threshold, overwrite)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(matches) == 0 {
		fmt.Println("没有找到音乐文件。")
	}
	for _, item := range matches {
		lyric := "-"
		if item.Lyric != "" {
			lyric = filepath.Base(item.Lyric)
		}
		line := fmt.Sprintf("[%s] %s  <=  %s  相似度: %.0f%%", item.Status, filepath.Base(item.Music), lyric, item.Score*100)
		if item.Err != "" {
			line += "  (" + item.Err + ")"
		}
		fmt.Println(line)
	}
	if !apply {
		fmt.Println("\n这是预览结果。确认无误后，加上 --apply 执行。")
		fmt.Println("例：match_lrc --apply")
		return exitCode
	}
	if err := ApplyLocalMatches(matches, overwrite, logFn); err != nil {
		fmt.Fprintln(os.Stderr, err)
		exitCode = 1
	}
	return exitCode
}

func printResult(status, music, source, errText string) {
	if source == "" {
		source = "-"
	}
	line := fmt.Sprintf("[%s] %s  <=  %s", status, filepath.Base(music), source)
	if errText != "" {
		line += "  (" + errText + ")"
	}
	fmt.Println(line)
}
