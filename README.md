# Magpie 路由组 CPA 插件

这个项目为 CLIProxyAPI v8.1.36 提供基于意图的模型路由。路由组将用户请求交给分类模型，再按分类结果选择成员模型。分类失败时使用组的常规路由顺序，成员出现限流或服务异常时尝试下一个成员。

## 当前实现

- 意图分类模型、后备分类模型、编号分类结果、自定义分类提示词。
- 意图规则指定优先成员及后备成员，支持顺序、轮询、权重、手动模式和嵌套路由组。
- OpenAI Chat、Responses、Anthropic Messages 和 Gemini 格式的用户文字提取。
- 流式和非流式模型转发。流式输出开始后不会切换模型。
- 中文管理页面、CPA 配置热更新、只读 Magpie 路由组市场和分享文本导入。
- 同一调用方和已识别会话中的工具调用复用分类结果，缓存保存在内存中。

当前实现仍在开发中。额度策略、智能创建、模板、审查、实时路由图、部分 Magpie 规则条件及多层意图分类尚未实现。导入会列出不能保留的设置并在确认后使用已支持的部分。为避免静默忽略配置，插件会拒绝未实现的路由策略、组字段和规则条件。

## 构建与安装

需要 Go 1.26.10 或更高版本、CGO 编译器和支持动态插件的 CPA。

- 本地构建：运行 `make build`，生成 `dist/magpie-router-group.dylib`（macOS）或 `dist/magpie-router-group.so`（Linux），将动态库放入 CPA 插件目录，并在 CPA 配置中启用插件。
- **默认打包（Linux amd64）**：运行 `make package`（等价 `make package-linux-amd64`），输出 `dist/magpie-router-group_<version>_linux_amd64.zip`（zip 根目录仅含 `magpie-router-group.so`）与同名 `.sha256` 校验文件。交叉编译需要 zig：设置 `ZIG=/path/to/zig`，或确保 `PATH` 中有 `zig`，或使用同级 `../cpa-plugin/tools/zig/zig`。其他目标可用 `PKG_GOOS=linux PKG_GOARCH=arm64 make package` 覆盖。
- Windows 使用 `go build -buildmode=c-shared -o dist/magpie-router-group.dll ./cmd/plugin`，需要相应的 CGO 工具链。

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    magpie-router-group:
      enabled: true
      groups:
        - id: coding
          name: 编程路由
          routing: order
          classifier: judge-model
          classifierMore: [backup-judge-model]
          members: [cheap-model, strong-model]
          rules:
            - intent: 简单问题和小型修改
              use: cheap-model
            - intent: 复杂编程、架构和调试
              use: strong-model
              more: [cheap-model]
```

`judge-model` 和成员均须是当前 CPA 可调用的模型名或别名。客户端请求 `group/coding`。分类请求会把最近一条用户文字发送给分类模型，使用分类器会产生模型调用和用量。

成员可以用对象明确指定 CPA 供应商、账号和权重。

```yaml
members:
  - model: model-a
    provider: codex
    auth_id: exact-cpa-auth-id
    weight: 2
  - group: fallback
```

配置 CPA 管理密钥后，在同一个 CPA 地址打开 `/v0/resource/plugins/magpie-router-group/ui`。在页面中输入管理密钥，新增、编辑及导入路由组。页面使用 CPA 的配置版本检查避免覆盖并发修改。

## 测试

运行 `make test` 执行单元测试和竞争检测。运行 `make integration CPA_BINARY=/path/to/cli-proxy-api` 使用临时配置及模拟供应商启动真实 CPA，验证模型发现、分类、流式输出和故障切换。

## 许可

本项目使用 MIT 许可证。相关来源见 `THIRD_PARTY_NOTICES`。
