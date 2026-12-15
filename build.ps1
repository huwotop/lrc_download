# Windows 下交叉编译全部平台成品到 dist\
$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot
New-Item -ItemType Directory -Force dist | Out-Null
$env:CGO_ENABLED = "0"

$env:GOOS = "windows"; $env:GOARCH = "amd64"
go build -trimpath -ldflags="-H windowsgui" -o dist/match_lrc.exe .
$env:GOOS = "darwin"; $env:GOARCH = "arm64"
go build -trimpath -o dist/match_lrc-mac-arm64 .
$env:GOARCH = "amd64"
go build -trimpath -o dist/match_lrc-mac-amd64 .
$env:GOOS = "linux"
go build -trimpath -o dist/match_lrc-linux-amd64 .
$env:GOARCH = "arm64"
go build -trimpath -o dist/match_lrc-linux-arm64 .

Get-ChildItem dist
