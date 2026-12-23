# 项目规范

- `magpie-router-group` 是 CLIProxyAPI v8.1.36 的 Go + CGO 原生插件，不引入 Node.js 构建或运行依赖；管理页固定为 `cmd/plugin/ui.html` 单文件原生 HTML/CSS/JS，经 `go:embed` 嵌入。
- 配置唯一来源是 CPA 的 `plugins.configs.magpie-router-group`；未实现的路由策略、组/成员字段和规则条件必须显式拒绝并给出可定位错误，不静默忽略。
- 路由组管理 UI 与 Magpie 保持一致；所有模型选择入口（成员、规则 use/more、主/备分类器、手动 pick、智能起草）都必须能选择已创建的 `group/<id>`，并排除自身与会形成循环的组；后端校验是最终权威。
- 改动必须保持旧配置和普通模型请求兼容；测试命令：`make test`（`go test -race ./...`）、`go vet ./...`、`make integration CPA_BINARY=/path/to/cli-proxy-api`（真实宿主集成）。
- **默认打包目标为 Linux amd64**：执行 `make package`（等价 `make package-linux-amd64`），通过 zig cc 交叉编译 CGO 动态库，输出：
  - `dist/magpie-router-group_<version>_linux_amd64.zip`，zip 根目录只包含 `magpie-router-group.so`；
  - `dist/magpie-router-group_<version>_linux_amd64.zip.sha256`（`<sha256>  <archive>`）。
  - 交叉编译需要 zig：优先使用环境变量 `ZIG=/path/to/zig`，否则查找 `PATH` 中的 `zig`，再查找同级 `../cpa-plugin/tools/zig/zig`。
  - 其他目标可通过 `PKG_GOOS=... PKG_GOARCH=... make package` 覆盖；`dist/` 不提交。
- 提交前运行 `make test`、`go vet ./...`、`make build`；涉及打包时额外核对 zip 根条目、ELF 架构与 sha256。不要提交 `dist/`、本地工具链或临时产物。
