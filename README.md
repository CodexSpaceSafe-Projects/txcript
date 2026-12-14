# txcript

用 Codex CLI 的 ChatGPT 登录凭证读取该账户的普通及已归档会话。可以列出会话、查看单条记录、批量导出为 JSON Lines，或在本地保留历史版本。项目只使用 Go 标准库，可离线编译。

## 下载

按下表中的文件名后缀选择压缩包，解压即可运行。 [下载最新版](https://github.com/CodexSpaceSafe-Projects/txcript/releases/latest)

| 系统 | Intel / AMD 64 位 | ARM 64 位 |
| --- | --- | --- |
| Linux | `linux-amd64.tar.gz` | `linux-arm64.tar.gz` |
| macOS | `darwin-amd64.tar.gz` | `darwin-arm64.tar.gz`（Apple 芯片） |
| Windows | `windows-amd64.zip` | `windows-arm64.zip` |

同时下载同一版本的 `SHA256SUMS`。在下载目录计算压缩包的 SHA-256，并与校验文件中的同名条目比较。

- Linux 可直接运行 `sha256sum --check --ignore-missing SHA256SUMS`。
- macOS 可运行 `shasum -a 256 压缩包文件名`。
- Windows PowerShell 可运行 `Get-FileHash -Algorithm SHA256 压缩包文件名`。

解压后，在解压目录运行 `./txcript --version`。Windows PowerShell 使用 `.\txcript.exe --version`。

## 登录

在同一台机器运行 `codex login`，在浏览器中使用要读取聊天记录的 ChatGPT 账户登录。读取聊天记录需要此登录产生的账户凭证，OpenAI API Key 无法用于此流程。 [Codex 登录文档](https://learn.chatgpt.com/docs/auth)

`txcript` 从 `CODEX_HOME` 目录下的 `auth.json` 读取凭证，默认目录为 `~/.codex`，Windows 上为 `%USERPROFILE%\.codex`。如果 Codex 使用系统钥匙串，并且你的环境允许将凭证保存在文件中，可在 Codex 的 `config.toml` 中设置 `cli_auth_credentials_store = "file"`，然后重新运行 `codex login`。令牌过期后，用 Codex 刷新登录即可。 [凭证存储说明](https://learn.chatgpt.com/docs/auth#credential-storage)

## 读取聊天记录

```sh
./txcript list
./txcript view 11111111-1111-4111-8111-111111111111
./txcript export > conversations.jsonl
```

- `list` 输出普通及已归档会话的去重摘要，格式为 JSON 数组。
- `view` 使用列表中 `id` 或 `conversation_id` 的 UUID 获取完整 JSON，保留消息分支和元数据。运行前把示例 UUID 替换为需要查看的会话。
- `export` 逐条输出所有可列出的会话详情，每行一个 JSON 对象。以退出状态判断导出是否完成。

在 Windows PowerShell 中使用 `.\txcript.exe` 运行命令。导出时用 `cmd.exe` 写文件，以保留 JSONL 的 UTF-8 编码。

```powershell
.\txcript.exe list
cmd.exe /d /c '.\txcript.exe export > conversations.jsonl'
```

数据写入标准输出，错误写入标准错误。原来的 `list --from chatgpt` 和 `view <UUID> --from chatgpt` 也可以使用。

客户端通过 Go 标准库向固定地址 `https://chatgpt.com` 发起只读 HTTPS 请求，验证服务器证书并拒绝重定向。读取依赖 ChatGPT 的私有网页接口。接口变更、账户权限、服务端对 HTTPS 客户端的限制或限流都可能影响访问。

## 恢复导出

如果导出中断，可用已保存的 `conversations.jsonl` 续跑，并把结果写到新文件。

```sh
./txcript export --resume-from conversations.jsonl > conversations-resumed.jsonl
```

```powershell
cmd.exe /d /c '.\txcript.exe export --resume-from conversations.jsonl > conversations-resumed.jsonl'
```

程序以只读方式打开旧文件，并重新获取会话列表。它先写入旧文件中仍在列表里的完整记录，再获取缺失的会话，每个 UUID 只输出一次。复用的记录沿用上次下载时的内容。若中断时最后一行只写了一部分，程序会略过这条残缺记录并重新获取。Shell 会在程序启动前清空重定向的目标文件。

## 本地归档

用 `archive sync` 为已登录的 ChatGPT 账户保存历史版本。第一次运行会初始化归档目录，之后对同一账户和工作区重复运行即可更新。

```sh
./txcript archive sync chat-archive
./txcript archive status chat-archive
```

每个新同步轮次都会重新列出普通及已归档会话，并逐条读取完整详情。即使会话的更新时间相同，也会比较内容。会话越多，完整核对所需的请求和时间越多。归档保留服务器返回的消息树、分支、当前节点、未知字段和附件引用。同一份详情可以在多个观察记录中复用，历史版本会保留。

若同步中断，用同一个目录重新运行 `archive sync`。程序会重新读取两类会话列表。只有上次未完成轮次中已保存、对象完整且摘要提示仍匹配的记录才会复用，其余记录会重新获取。如果服务器编辑了内容却没有更新摘要，下一次新轮次的完整读取会核对该变化。保存的版本以实际读取到的内容为准。

如果会话从两类列表中消失，程序会直接读取该会话复核。一次完整轮次中复核返回 `404` 或 `410` 后，状态记为 `missing`。连续两次独立完成的轮次都得到该证据后，状态记为 `tombstone`，表示此会话持续不可见。历史版本仍会保留。已标记的会话重新出现在列表中且读取成功后，状态恢复为 `present`。缺席证据仅在整个同步轮次完成时记入归档。

### 导入已有导出文件

`archive import` 可离线读取 `txcript export` 生成的 UTF-8 JSONL。请使用单独的目录保存这些账号来源未验证的导入记录。

```sh
./txcript archive import imported-archive conversations.jsonl
./txcript archive status imported-archive
```

重复导入同一记录会跳过，相同会话的不同版本仍会保留。如果某行无效、超过 128 MiB 或在写入中断时只写了一部分，程序会报告行号，已导入的有效记录可以保留。修正源文件后可再次运行原命令。

`archive status` 无需登录，以 JSON 输出归档的未完成轮次和各会话的状态、当前对象哈希、缺席次数及版本摘要。离线记录的状态为 `imported`。会话原文保存在归档目录的 `objects/` 下。每个详情最多 128 MiB。程序保存附件引用，附件文件本身需另行备份。

归档包含明文对话，请将目录放在只有自己可访问的位置。Linux 和 macOS 上，新目录和文件分别使用 `0700` 和 `0600`，已向其他用户开放的目录会被拒绝。Windows 上归档继承父目录的访问权限。实时归档用用户与工作区的范围哈希标识归属，凭证仍由 Codex 管理。

## 请求失败时

- 对于临时网络故障、传输中断和 HTTP `408`、`429`、`500`、`502`、`503`、`504`，每次请求最多尝试三次。服务端提供 `Retry-After` 时，按其指定的秒数或 HTTP 日期等待。等待时间超过 30 秒时，程序停止并提示需要等待多久。
- 收到 HTTP `401` 时，程序会重新读取一次本地 Codex 凭证。如果同一账户已获得新令牌，就用它再请求一次。若登录仍被拒绝，运行 `codex login` 后重试。
- HTTP `403`、重定向和服务器证书错误会直接返回。如果分页反复返回同一页，程序会停止，重新运行命令可重新获取列表。
- 批量导出时，单条会话返回 `404` 或 `410`，或详情超过 128 MiB，程序会跳过该条并继续。程序最终报告跳过数量和部分会话 ID，并以非零状态退出。响应 JSON、详情结构或会话 ID 异常可能表示接口发生变化，程序会停止，已写出的完整记录可用于续跑。若私有接口持续失败，可在 ChatGPT 设置中申请官方导出。 [ChatGPT 数据导出说明](https://help.openai.com/en/articles/7260999-exporting-your-chatgpt-history-and-data)

## 从源码构建

在项目目录使用 Go 1.22 或更新版本。以下命令可在 Linux 和 macOS 上离线构建和测试。

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 go build -o txcript .
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test ./...
```

直接构建的二进制会显示 `txcript dev`。Release 中的二进制显示对应的版本标签。

## 发布新版本

在要发布的提交上创建并推送 `vX.Y.Z` 标签。GitHub Actions 会在 Linux、macOS 和 Windows 上执行回归测试，构建六个平台的压缩包，再校验 SHA-256 并发布到 Releases。 [发布工作流](.github/workflows/release.yml)

```sh
git tag -a v0.16.1 -m "Release v0.16.1"
git push origin v0.16.1
```

如果已有标签需要补跑，在 GitHub Actions 的 **Release** 工作流里选择 `main` 并填写 `release_tag`。工作流会构建该标签指向的提交。

[Apache-2.0 许可证](LICENSE)
