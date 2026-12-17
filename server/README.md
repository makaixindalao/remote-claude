# rcweb 开发说明

网页端：Go 服务 + React 前端（`ui/`），前端编进同一个二进制。用法见 [docs/06-web.md](../docs/06-web.md)。

需要 Go 1.24+、Node 22.12+（或 20.19+）、tmux。

```sh
cp .env.example .env          # 改 RCWEB_PASSWORD
../bin/rcweb dev              # 本机跑一份，http://localhost:7681
cd ui && npm ci && npm run dev   # 另开一个终端：前端热更新
```

```sh
go test ./...                 # 后端测试
cd ui && npx tsc --noEmit     # 前端类型检查
../bin/rcweb build            # 只构建，产物在 dist/
../bin/rcweb deploy           # 部署到 VPS
```
