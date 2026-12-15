# LRC 同步歌词助手

这个工具用于给文件夹里的音乐文件自动下载同名 `.lrc` 同步歌词文件和专辑封面图片。

![Web 界面](screenshot.png)

三平台都提供成品，用户不需要安装 Go 环境：

| 成品 | 平台 | 界面 |
|---|---|---|
| `match_lrc.exe` | Windows amd64 | Web 界面（双击运行，自动打开浏览器） |
| `dist/match_lrc-mac-arm64` | macOS Apple Silicon | Web 界面（终端运行，自动打开浏览器） |
| `dist/match_lrc-mac-amd64` | macOS Intel | Web 界面（同上） |
| `dist/match_lrc-linux-amd64` | Linux amd64 | Web 界面 |
| `dist/match_lrc-linux-arm64` | Linux arm64（如 NAS） | Web 界面 |

三平台界面统一为 Web 界面，由程序内嵌的本地服务提供（仅监听 127.0.0.1，带随机 token），只需系统浏览器，不需要部署任何环境。

## 主要功能

- **联网搜索下载歌词**：优先 QQ 音乐 Web 接口（`u.y.qq.com` 搜索、`c.y.qq.com` 歌词），找不到时自动回退网易云接口（`music.163.com/api/cloudsearch/pc` 搜索、`/api/song/lyric` 歌词）。注意这都是未公开的网页端接口，不是官方开放 API，接口变动时可能失效。
- **联网搜索下载专辑图片**：获取每首歌曲的专辑封面（QQ 音乐 `y.gtimg.cn` CDN / 网易云 `music.126.net`，均为 800×800），保存为同名 `.jpg`，下载后会校验确为 JPEG。
- **本地歌词匹配**：将同一文件夹内已有的歌词文件按文件名相似度全局匹配并重命名，不会跨目录移动歌词。
- **预览确认**：所有操作先预览（界面会显示每首匹配到的歌曲来源），确认后才执行；默认不覆盖已有文件。
- **多线程处理**：搜索与下载 5 线程并发，界面可中途取消，CLI 可用 Ctrl+C 取消。
- **智能文件名解析**：识别 "歌手 - 歌名"、"歌名 - 歌手"、"歌手-歌名"（中文）、带曲目号等命名，支持多位歌手（`范玮琪&张韶涵`、`张三/李四` 等）匹配。
- **错误可区分**：「未找到」与「失败」（网络/接口错误）分开报告，CLI 失败时退出码非 0。
- **原子写入**：歌词与封面先写临时文件再改名，中断不会留下损坏的目标文件。

## 使用说明

### Windows

双击 `match_lrc.exe`，程序自动打开浏览器进入 Web 界面，选择音乐文件夹，勾选选项后点对应按钮；预览列表会显示每首歌的匹配来源，确认无误后点「确认执行」，执行后状态实时刷新为已下载/已处理。

### macOS / Linux

macOS / Linux 成品是无扩展名的二进制文件，不能在访达/文件管理器里双击打开（系统会把它当文稿），需要在终端里运行。程序会在本机启动服务并自动打开浏览器，在页面里选文件夹、点按钮操作，完成后点页面上的「退出」。

```bash
chmod +x match_lrc-mac-arm64   # 首次运行加执行权限（Linux 同理）
./match_lrc-mac-arm64
```

macOS 首次运行下载的未签名程序可能被 Gatekeeper 拦截：到「系统设置 → 隐私与安全性」点「仍要打开」，或执行 `xattr -dr com.apple.quarantine match_lrc-mac-arm64` 去掉隔离标记。

### 命令行模式（三平台通用）

带参数运行即为命令行模式，参数顺序随意，文件夹可以写在 flag 前面或后面：

```bash
# 预览下载歌词（不加 --apply 只预览）
match_lrc /path/to/music --download

# 执行下载歌词 + 封面，递归子文件夹
match_lrc /path/to/music --download --cover --apply --recursive

# 本地歌词重命名匹配（默认动作），阈值 0~1
match_lrc /path/to/music --threshold 0.8
match_lrc /path/to/music --apply

# 启动 Web 界面（可指定端口）
match_lrc --web
match_lrc --web --port 8080
```

Windows 在终端里用 `match_lrc.exe` 加参数运行，输出会打回终端。

| 参数 | 说明 |
|---|---|
| `--download` | 联网搜索并下载歌词 |
| `--cover` | 联网搜索并下载专辑封面 |
| `--apply` | 执行修改；不加时只预览 |
| `--recursive` | 包含子文件夹 |
| `--overwrite` | 允许覆盖已存在的同名文件 |
| `--threshold 0.72` | 本地匹配最低相似度，0~1 |
| `--web` | 启动 Web 界面 |
| `--port 0` | Web 界面端口，0 表示随机空闲端口 |
| `--nogui` | 强制命令行模式 |

不带 `--download` / `--cover` 时默认为本地歌词重命名匹配。

### 源码运行

需要 Go 1.25 或更高版本（macOS 可用 `brew install go` 安装）：

```bash
go run .                # 三平台统一打开 Web 界面
go run . /path/to/music --download --apply
```

## 智能搜索策略

1. **标准搜索**：以歌名为关键词、歌手为过滤条件搜索。
2. **反向搜索**：交换歌名和歌手重新搜索（适配 "歌名 - 歌手" 文件名格式）。
3. **宽松搜索**：仅按歌名搜索，不限制歌手。

只接受歌名规范化后完全相等的结果，且歌词必须带时间轴。QQ 音乐找不到时自动用同样的策略查网易云，预览来源会标明是「QQ音乐」还是「网易云」。

## 编译方法

需要 Go 1.25 或更高版本。一条命令交叉编译全部平台成品到 `dist/`：

```bash
./build.sh        # macOS / Linux
.\build.ps1       # Windows PowerShell
```

单独编译某个平台（在任意系统上交叉编译均可，`CGO_ENABLED=0` 保证成品无动态库依赖）：

```bash
# Windows GUI 版（双击运行，自动打开浏览器）
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H windowsgui" -o match_lrc.exe .

# macOS Apple Silicon
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o match_lrc-mac-arm64 .

# macOS Intel
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -o match_lrc-mac-amd64 .

# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o match_lrc-linux-amd64 .

# Linux arm64（如 NAS）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o match_lrc-linux-arm64 .
```

在 Windows PowerShell 里单独编译时，环境变量写法不同，例如编译 Windows GUI 版：

```powershell
$env:CGO_ENABLED=0; $env:GOOS="windows"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-H windowsgui" -o match_lrc.exe .
```

资源文件（`rsrc.syso`，图标与 manifest）已预置在项目根目录，Windows 构建时自动内嵌；其它平台构建会忽略它。Web 界面页面在 `web/index.html`，编译时嵌入二进制。


## 签名说明

成品未做代码签名：自己编译运行不会被拦截；发给别人下载时，Windows 会弹 SmartScreen（点「仍要运行」），macOS 需在隐私设置里放行（见上）。想免提示需要 Windows 代码签名证书与 Apple 开发者账号公证。

## 支持的音乐格式

`.mp3` `.flac` `.wav` `.m4a` `.aac` `.ogg` `.opus` `.wma` `.ape`
