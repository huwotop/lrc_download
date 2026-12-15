//go:build windows

package main

import (
	"os"
	"syscall"
)

var kernel32 = syscall.NewLazyDLL("kernel32.dll")

// attachParentConsole 让以 windowsgui 子系统构建的 exe 在从终端启动时
// 也能把 CLI 输出打回终端。已有有效标准输出（如重定向到文件）时不做任何事。
func attachParentConsole() {
	getStdHandle := kernel32.NewProc("GetStdHandle")
	const stdOutputHandle = uintptr(0xFFFFFFF5) // STD_OUTPUT_HANDLE (-11)
	const stdErrorHandle = uintptr(0xFFFFFFF4)  // STD_ERROR_HANDLE (-12)
	const invalidHandle = ^uintptr(0)

	if h, _, _ := getStdHandle.Call(stdOutputHandle); h != 0 && h != invalidHandle {
		return
	}
	attachConsole := kernel32.NewProc("AttachConsole")
	const attachParentProcess = ^uintptr(0) // ATTACH_PARENT_PROCESS (-1)
	if r, _, _ := attachConsole.Call(attachParentProcess); r == 0 {
		return
	}
	if h, _, _ := getStdHandle.Call(stdOutputHandle); h != 0 && h != invalidHandle {
		os.Stdout = os.NewFile(h, "stdout")
	}
	if h, _, _ := getStdHandle.Call(stdErrorHandle); h != 0 && h != invalidHandle {
		os.Stderr = os.NewFile(h, "stderr")
	}
}
