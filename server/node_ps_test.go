package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Windows 的安装脚本和安装命令写的都是打开页面的那个地址
func TestInstallPS(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://hub.example/install.ps1", nil)
	w := httptest.NewRecorder()
	(&Server{}).handleInstallPS(w, r)
	if b := w.Body.String(); !strings.Contains(b, "$Hub = 'http://hub.example'") || strings.Contains(b, "__HUB__") {
		t.Errorf("脚本里的主机地址没换: %.200s", b)
	}
	if got := installCommandPS(r, nodeEntry{Name: "win", Key: "abc"}); got != "& ([scriptblock]::Create((irm http://hub.example/install.ps1))) -Name win -Key abc" {
		t.Error(got)
	}
	if !releaseFileRe.MatchString("windows-amd64") {
		t.Error("windows-amd64 下载不了")
	}
}
