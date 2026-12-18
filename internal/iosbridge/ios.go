//go:build ios

package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
	"unsafe"

	"github.com/PoemMisty/CFData-WEB/internal/auth"
	"github.com/PoemMisty/CFData-WEB/internal/config"
	"github.com/PoemMisty/CFData-WEB/internal/debuglog"
	"github.com/PoemMisty/CFData-WEB/internal/netx"
	"github.com/PoemMisty/CFData-WEB/internal/proxycfg"
	"github.com/PoemMisty/CFData-WEB/internal/remote"
	"github.com/PoemMisty/CFData-WEB/internal/runtimepath"
	"github.com/PoemMisty/CFData-WEB/internal/speed"
	"github.com/PoemMisty/CFData-WEB/internal/task"
	"github.com/PoemMisty/CFData-WEB/internal/transport/ws"
	"github.com/PoemMisty/CFData-WEB/internal/webui"
)

// 内置的官方 IP 段与位置数据（打包进 iOS 后端二进制）：不再依赖启动时
// 从 ip.609909.xyz 下载，设备网络受限时官方扫描也能秒开。
//
//go:embed bundled/ips-v4.txt
var bundledIPsV4 string

//go:embed bundled/ips-v6.txt
var bundledIPsV6 string

//go:embed bundled/locations.json
var bundledLocations []byte

// writeBundledAssets 把内置资产写到运行基准目录（已存在不覆盖：
// 本地/上次下载的优先）。
func writeBundledAssets() {
	files := map[string][]byte{
		"ips-v4.txt":     []byte(bundledIPsV4),
		"ips-v6.txt":     []byte(bundledIPsV6),
		"locations.json": bundledLocations,
	}
	for name, data := range files {
		if len(data) == 0 {
			continue
		}
		if _, err := os.Stat(name); err == nil {
			continue
		}
		if err := os.WriteFile(name, data, 0o644); err != nil {
			log.Printf("写入内置 %s 失败: %v", name, err)
		}
	}
}

// 下面的 Web 启动装配逻辑与 cmd/cfdata/main.go 保持一致（cmd 是 package main
// 不能 import，这里复制一份给 iOS 壳内嵌启动用）。

const (
	shutdownTimeout       = 10 * time.Second
	defaultAddr           = "127.0.0.1:13335"
	defaultSessionMinutes = 720
)

// version 表示当前构建版本号，可通过 -ldflags -X 注入。
var version = "dev"

type cliOptions struct {
	addr           string
	configPath     string
	user           string
	password       string
	sessionMinutes int
}

type dependencies struct {
	configCreated bool
	configStore   *config.Store
	proxy         *proxycfg.Manager
	tasks         *ws.TaskController
	ws            *ws.Server
	auth          *auth.Authenticator
	debugLogPath  string
	debugActive   func() bool
}

func loadConfigWithFallback(path string) (config.File, bool, error) {
	cfg, created, err := config.LoadOrCreate(path)
	if err == nil {
		return cfg, created, nil
	}
	if errors.Is(err, config.ErrCreateFailed) {
		log.Printf("告警: 配置文件缺失且路径不可写，使用内存默认配置，不会持久化: path=%s err=%v", path, err)
		return config.Default(), false, nil
	}
	return config.File{}, false, fmt.Errorf("加载配置失败: %w", err)
}

func buildDependencies(opts cliOptions) (*dependencies, error) {
	cfg, created, err := loadConfigWithFallback(opts.configPath)
	if err != nil {
		return nil, err
	}
	debugManager := debuglog.NewManager("", os.Stderr, log.SetOutput)
	debugManager.Reconfigure(cfg.Runtime.Debug)
	store := config.NewStore(opts.configPath, cfg)
	proxyManager := proxycfg.ResolveInitial(cfg.Network.Proxy, netx.ProxyFromEnv, log.Printf)

	configOptions := ws.ConfigHandlerOptions{
		Logf:                 log.Printf,
		DebugLogPath:         debugManager.Path(),
		OnRuntimeDebugChange: debugManager.Reconfigure,
	}
	registry := ws.NewRegistry()
	if err := ws.RegisterConfigHandlersWithOptions(registry, store, configOptions); err != nil {
		return nil, fmt.Errorf("注册 config 处理器失败: %w", err)
	}
	if err := ws.RegisterProxyHandlers(registry, proxyManager, log.Printf); err != nil {
		return nil, fmt.Errorf("注册 proxy 处理器失败: %w", err)
	}
	speedSelector := ws.NewSpeedSelector(proxyManager.Get, log.Printf, store)
	server := ws.NewServer(ws.Options{
		Registry: registry,
		Logf:     log.Printf,
		OnConnect: func(c *ws.Client) {
			ws.ConfigInitSenderWithOptions(store, configOptions)(c)
			ws.ProxyCountryInitSender(store, version, proxyManager, log.Printf)(c)
			ws.SpeedURLStatusSender(store, speedSelector, log.Printf)(c)
		},
	})
	logHub := ws.NewLogHub(server, nil)
	taskCtrl := ws.NewTaskController(task.NewManager(), server, logHub, log.Printf)
	if err := registerWSHandlers(wsHandlerOptions{
		registry:      registry,
		taskCtrl:      taskCtrl,
		store:         store,
		proxyManager:  proxyManager,
		logHub:        logHub,
		speedSelector: speedSelector,
		debugLogPath:  debugManager.Path(),
		debugActive:   debugManager.Active,
	}); err != nil {
		return nil, err
	}
	return &dependencies{
		configCreated: created,
		configStore:   store,
		proxy:         proxyManager,
		tasks:         taskCtrl,
		ws:            server,
		debugLogPath:  debugManager.Path(),
		debugActive:   debugManager.Active,
		auth: auth.New(auth.Config{
			Username:   opts.user,
			Password:   opts.password,
			SessionTTL: time.Duration(opts.sessionMinutes) * time.Minute,
		}),
	}, nil
}

type wsHandlerOptions struct {
	registry      *ws.Registry
	taskCtrl      *ws.TaskController
	store         *config.Store
	proxyManager  *proxycfg.Manager
	logHub        *ws.LogHub
	speedSelector *speed.Selector
	debugLogPath  string
	debugActive   func() bool
}

func registerWSHandlers(opts wsHandlerOptions) error {
	if err := ws.RegisterTaskHandlers(opts.registry, opts.taskCtrl, log.Printf); err != nil {
		return fmt.Errorf("注册 task 处理器失败: %w", err)
	}
	if err := ws.RegisterOfficialHandlers(opts.registry, opts.taskCtrl, opts.store, opts.proxyManager, opts.logHub, log.Printf); err != nil {
		return fmt.Errorf("注册 official 处理器失败: %w", err)
	}
	if err := ws.RegisterSpeedHandlersWithSelector(opts.registry, opts.taskCtrl, opts.store, opts.logHub, log.Printf, opts.speedSelector); err != nil {
		return fmt.Errorf("注册 speed 处理器失败: %w", err)
	}
	nsbState, err := ws.RegisterNSBHandlers(opts.registry, opts.taskCtrl, opts.store, opts.proxyManager, opts.logHub, log.Printf)
	if err != nil {
		return fmt.Errorf("注册 nsb 处理器失败: %w", err)
	}
	if err := ws.RegisterLastResultHandlers(opts.registry, opts.taskCtrl, opts.store, log.Printf); err != nil {
		return fmt.Errorf("注册 result 处理器失败: %w", err)
	}
	if err := ws.RegisterReallinkHandlers(opts.registry, opts.taskCtrl, opts.store, opts.logHub, log.Printf, nsbState); err != nil {
		return fmt.Errorf("注册 reallink 处理器失败: %w", err)
	}
	if err := ws.RegisterCompactHandlers(opts.registry, opts.taskCtrl, opts.store, opts.proxyManager, opts.logHub, log.Printf); err != nil {
		return fmt.Errorf("注册 compact 处理器失败: %w", err)
	}
	if err := ws.RegisterRemoteHandlers(opts.registry, opts.taskCtrl, opts.store, opts.proxyManager, opts.logHub, log.Printf); err != nil {
		return fmt.Errorf("注册 remote 处理器失败: %w", err)
	}
	if err := ws.RegisterCacheHandlers(opts.registry, opts.taskCtrl, log.Printf); err != nil {
		return fmt.Errorf("注册 cache 处理器失败: %w", err)
	}
	if err := ws.RegisterSystemHandlers(opts.registry, remote.FormatVersion(version), opts.proxyManager, log.Printf, opts.store); err != nil {
		return fmt.Errorf("注册 system 处理器失败: %w", err)
	}
	if err := ws.RegisterLogDownloadHandler(opts.registry, opts.debugLogPath, opts.debugActive, log.Printf); err != nil {
		return fmt.Errorf("注册日志下载处理器失败: %w", err)
	}
	if err := ws.RegisterProxyCountryHandlers(opts.registry, opts.store, version, opts.proxyManager, log.Printf); err != nil {
		return fmt.Errorf("注册地区/代理处理器失败: %w", err)
	}
	return nil
}

func buildHandler(deps *dependencies) http.Handler {
	authenticator := deps.auth
	if authenticator == nil {
		authenticator = auth.New(auth.Config{})
	}
	webUI := webui.HandlerWithVersion(remote.FormatVersion(version))
	protected := authenticator.Middleware

	mux := http.NewServeMux()
	mux.Handle("/auth/login", authenticator.LoginHandler())
	mux.Handle("/auth/logout", authenticator.LogoutHandler())
	mux.Handle("/favicon.svg", webUI)
	mux.Handle("/favicon.ico", webUI)
	mux.Handle("/apple-touch-icon.png", webUI)
	mux.Handle("/ws", protected(deps.ws.Handler()))
	mux.Handle("/logs/debug", protected(ws.NewLogDownloadHTTPHandler(deps.debugLogPath, deps.debugActive, log.Printf)))
	mux.Handle("/", protected(webUI))
	return mux
}

func newHTTPServer(addr string, deps *dependencies) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           buildHandler(deps),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

type runningServer struct {
	httpServer *http.Server
	deps       *dependencies
}

var (
	runMu   sync.Mutex
	current *runningServer
)

func start(dir, addr string) error {
	runMu.Lock()
	defer runMu.Unlock()
	if current != nil {
		return fmt.Errorf("后端已在运行")
	}
	if dir != "" {
		if err := os.Chdir(dir); err != nil {
			return fmt.Errorf("切换工作目录失败: %w", err)
		}
	}
	// 运行基准目录（cwd）写内置官方 IP 段/位置数据，官方扫描不用先联网下载。
	writeBundledAssets()
	if addr == "" {
		addr = defaultAddr
	}
	opts := cliOptions{
		addr:           addr,
		configPath:     runtimepath.Path(runtimepath.ConfigFilename),
		sessionMinutes: defaultSessionMinutes,
	}
	deps, err := buildDependencies(opts)
	if err != nil {
		return err
	}
	httpServer := newHTTPServer(addr, deps)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		_ = deps.ws.Shutdown(ctx)
		cancel()
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP 服务异常退出: %v", err)
		}
	}()
	log.Printf("CFData iOS 后端已启动 %s，配置: %s", addr, opts.configPath)
	current = &runningServer{httpServer: httpServer, deps: deps}
	return nil
}

func stop() error {
	runMu.Lock()
	defer runMu.Unlock()
	if current == nil {
		return nil
	}
	cur := current
	current = nil
	httpCtx, httpCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer httpCancel()
	err := cur.httpServer.Shutdown(httpCtx)
	wsCtx, wsCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer wsCancel()
	if e := cur.deps.ws.Shutdown(wsCtx); e != nil && err == nil {
		err = e
	}
	return err
}

// CFStart 启动内嵌 Web 后端；dir 是应用可写容器（cwd 切到这里），addr 形如
// 127.0.0.1:13335。返回 "OK" 或 "ERR: ..."（C 字符串，用 CFFree 释放）。
//
//export CFStart
func CFStart(dir *C.char, addr *C.char) *C.char {
	if err := start(C.GoString(dir), C.GoString(addr)); err != nil {
		log.Printf("CFData iOS 启动失败: %v", err)
		return C.CString("ERR: " + err.Error())
	}
	return C.CString("OK")
}

// CFStop 停止内嵌 Web 后端；返回 "OK" 或 "ERR: ..."。
//
//export CFStop
func CFStop() *C.char {
	if err := stop(); err != nil {
		return C.CString("ERR: " + err.Error())
	}
	return C.CString("OK")
}

// CFFree 释放 CFStart/CFStop 返回的 C 字符串。
//
//export CFFree
func CFFree(p *C.char) {
	if p != nil {
		C.free(unsafe.Pointer(p))
	}
}

// main 只是让 -buildmode=c-archive 有一个 main 包入口；实际入口是 CFStart/CFStop。
func main() {}
