package main

import (
	_ "embed"
	"net/http"
	"strings"
)

// GET /install.sh：节点安装脚本（node_install.sh），里面的主机地址换成页面打开的这个地址。不用登录：
// 脚本里没有秘密，名字和钥匙是跑的时候在命令行上给的；下载程序那一步脚本拿钥匙签名（node_auth.go）

//go:embed node_install.sh
var nodeInstallScript string

// Windows 的那份：GET /install.ps1
//
//go:embed node_install.ps1
var nodeInstallPS string

func (s *Server) handleInstallPS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(strings.ReplaceAll(nodeInstallPS, "__HUB__", hubURL(r))))
}

func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(strings.ReplaceAll(nodeInstallScript, "__HUB__", hubURL(r))))
}

// hubOnlyPaths：只当网页主机（RCWEB_ROLE=hub）时还开着的接口。别的（项目、对话、终端……）都是各台机器自己的，
// 页面经 /n/<机器名>/… 找它们；直接找主机的说清楚
var hubOnlyPaths = []string{
	"/api/login", "/api/logout", "/api/me", "/api/machines", "/api/machines/order", "/api/pins", "/api/quick-commands",
	"/api/translate", "/api/translate/config", "/api/translate/test",
	"/api/notify", "/api/notify/test", "/api/push/subscribe", "/api/push/unsubscribe",
	"/api/nodes", "/ws/node/link", "/ws/node/conn",
}

func hubOnlyAllowed(p string) bool {
	if !strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/ws/") {
		return true
	}
	for _, a := range hubOnlyPaths {
		if p == a {
			return true
		}
	}
	return strings.HasPrefix(p, "/api/nodes/")
}
