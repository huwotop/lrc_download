//go:build !windows

package main

// attachParentConsole 仅 Windows GUI 子系统程序需要，其它平台无操作。
func attachParentConsole() {}
