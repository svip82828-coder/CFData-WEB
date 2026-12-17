// Package iosbridge 提供 iOS 应用内嵌启动 CFData Web 后端的桥接入口。
//
// 真正的实现只在 GOOS=ios 时编译（ios.go 里用 cgo //export 导出 CFStart /
// CFStop / CFFree），其它平台只保留这个说明文件，避免 `go build ./...` 报错。
package main
