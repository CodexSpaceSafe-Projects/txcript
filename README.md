# txcript

用 Codex CLI 的 ChatGPT 登录凭证读取该账户的 ChatGPT 聊天记录。项目只使用 Go 标准库，可用本机安装的 Go 工具链离线编译。

## 下载与发布

每个版本提供 Linux、macOS 和 Windows 的 amd64、arm64 安装包，以及用于校验下载的 `SHA256SUMS`。解压后可运行 `txcript --version` 确认版本。 [GitHub Releases](https://github.com/CodexSpaceSafe-Projects/txcript/releases)

在要发布的提交上创建并推送 `vX.Y.Z` 标签，GitHub Actions 会测试代码、构建所有平台包，并在全部通过后发布对应的 Release。

```sh
git tag -a v0.15.1 -m "Release v0.15.1"
git push origin v0.15.1
```

如果已有的标签需要补跑，在 Actions 的 Release 工作流中从主分支选择运行，并填写 `release_tag`。补跑会构建该标签指向的提交。

## 本地编译

使用 Go 1.22 或更新版本，在项目目录编译。

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 go build -o txcript .
```

## 登录

在同一台机器运行 `codex login`，在浏览器中使用要读取聊天记录的 ChatGPT 账户登录。读取聊天记录需要此登录产生的账户凭证，OpenAI API Key 无法用于此流程。 [Codex 登录文档](https://learn.chatgpt.com/docs/auth)

`txcript` 从 `$CODEX_HOME/auth.json` 读取凭证，默认路径为 `~/.codex/auth.json`。如果 Codex 使用系统钥匙串，并且你的环境允许将凭证保存在文件中，可在 Codex 的 `config.toml` 中设置 `cli_auth_credentials_store = "file"`，然后重新运行 `codex login`。令牌过期后，用 Codex 刷新登录即可。 [凭证存储说明](https://learn.chatgpt.com/docs/auth#credential-storage)

## 读取聊天记录

```sh
./txcript list
./txcript view 11111111-1111-4111-8111-111111111111
./txcript export > conversations.jsonl
```

- `list` 输出普通及已归档会话的去重摘要，格式为 JSON 数组。
- `view` 使用列表中的会话 UUID 获取完整 JSON，保留消息分支和元数据。
- `export` 逐条输出所有可列出的会话详情，每行一个 JSON 对象。以退出状态判断导出是否完成。

数据写入标准输出，错误写入标准错误。原来的 `list --from chatgpt` 和 `view <UUID> --from chatgpt` 也可以使用。

客户端通过 Go 标准库向固定地址 `https://chatgpt.com` 发起只读 HTTPS 请求，验证服务器证书并拒绝重定向。读取依赖 ChatGPT 的私有网页接口。接口变更、账户权限、服务端对 HTTPS 客户端的限制或限流都可能影响访问。

## 恢复导出

如果上一次的输出保存在 `partial.jsonl`，可指定该文件继续导出。

```sh
./txcript export --resume-from partial.jsonl > conversations.jsonl
```

程序以只读方式打开旧文件，并重新获取会话列表。它先写入旧文件中仍在列表里的完整记录，再获取缺失的会话，每个 UUID 只输出一次。复用的记录沿用上次下载时的内容。若中断时最后一行只写了一部分，程序会略过这条残缺记录并重新获取。请将输出重定向到另一个文件，Shell 会在程序启动前清空输出文件。

## 请求失败时

- 对于临时网络故障、传输中断和 HTTP `408`、`429`、`500`、`502`、`503`、`504`，每次请求最多尝试三次。服务端提供 `Retry-After` 时，按其指定的秒数或 HTTP 日期等待。等待时间超过 30 秒时，程序停止并提示需要等待多久。
- 收到 HTTP `401` 时，程序会重新读取一次本地 Codex 凭证。如果同一账户已获得新令牌，就用它再请求一次。若登录仍被拒绝，运行 `codex login` 后重试。
- HTTP `403`、重定向和服务器证书错误会直接返回。如果分页反复返回同一页，程序会停止，重新运行命令可重新获取列表。
- 批量导出时，单条会话返回 `404` 或 `410`，或详情超过 128 MiB，程序会跳过该条并继续。程序最终报告跳过数量和部分会话 ID，并以非零状态退出。响应 JSON、详情结构或会话 ID 异常可能表示接口发生变化，程序会停止，已写出的完整记录可用于续跑。若私有接口持续失败，可在 ChatGPT 设置中申请官方导出。 [ChatGPT 数据导出说明](https://help.openai.com/en/articles/7260999-exporting-your-chatgpt-history-and-data)

## 测试

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test ./...
```

[Apache-2.0 许可证](LICENSE)
