//go:build !ios

package main

// main 仅用于非 iOS 平台占位，保证 `go build ./...` 在 Linux/Windows 上也能通过。
func main() {}
